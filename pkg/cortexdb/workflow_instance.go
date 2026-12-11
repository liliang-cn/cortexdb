package cortexdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Instances: starting one, claiming its ready nodes, reporting them, and
// reading it back. Every change runs in one transaction that takes the
// instance's lock, loads its state, applies one engine step and writes back
// what changed with the observations it made. What has to reach other parts
// of CortexDB (memory reads and writes, the execution-graph mirror) runs
// outside those transactions, so it never holds the instance's lock while it
// waits on the rest of the database.

// ErrWorkflowRefused is what a report or a tool call the store refused wraps:
// a lease that is not the node's, output that does not meet its schema, a
// tool the node may not call. The refusal is recorded either way.
var ErrWorkflowRefused = errors.New("refused")

// WorkflowStartRequest starts an instance of a saved workflow.
type WorkflowStartRequest struct {
	// Workflow is "id" (its latest version) or "id@version".
	Workflow string `json:"workflow"`
	// ID names the instance (default: generated).
	ID    string         `json:"id,omitempty"`
	Input map[string]any `json:"input,omitempty"`
}

// StartWorkflow starts an instance: the definition and its policy are pinned
// at their current versions, the input is checked against the definition's
// schema, and the nodes with nothing before them become ready.
func (db *DB) StartWorkflow(ctx context.Context, req WorkflowStartRequest) (WorkflowInstance, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowInstance{}, err
	}
	def, err := getWorkflowDefinition(ctx, db.queryRow, req.Workflow)
	if err != nil {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: start workflow: %w", err)
	}
	policy, err := getWorkflowPolicy(ctx, db.queryRow, def.Policy)
	if err != nil {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: start workflow %s: %w", def.ID, err)
	}
	if err := validateWorkflowValue(def.InputSchema, req.Input); err != nil && len(def.InputSchema) > 0 {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: start workflow %s: input: %w", def.ID, err)
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = generateID()
	}
	if !workflowNamePattern.MatchString(id) {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: start workflow: %q is not an instance id", id)
	}
	err = db.workflowTx(ctx, func(t *wfTx) error {
		now := t.now.UnixMilli()
		inst := &wfInstance{id: id, defID: def.ID, defVersion: def.Version, policy: policy,
			status: WorkflowInstanceRunning, input: req.Input, runID: "workflow-run:" + id, created: now, updated: now}
		input, err := marshalText(req.Input)
		if err != nil {
			return err
		}
		policyText, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		if _, err := t.exec(ctx, `INSERT INTO workflow_instances (id, definition_id, definition_version, policy, status, input, run_id, created_ms, updated_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, def.ID, def.Version, string(policyText), inst.status, input, inst.runID, now, now); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(err.Error(), "duplicate key") {
				return fmt.Errorf("instance %s already exists", id)
			}
			return err
		}
		nodes := make([]*wfNode, len(def.Nodes))
		for i, spec := range def.Nodes {
			nodes[i] = &wfNode{spec: spec, ord: i, state: WorkflowPending, passed: -1, fresh: true}
		}
		s := newWFState(inst, nodes)
		s.emit(WorkflowObsInstanceStarted, "", 0, map[string]any{
			"workflow": fmt.Sprintf("%s@%d", def.ID, def.Version), "policy": workflowPolicyRef(policy), "input": req.Input})
		s.advance(now)
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: start workflow %s: %w", def.ID, err)
	}
	return db.GetWorkflowInstance(ctx, id)
}

// ClaimWorkflowNodes hands ready nodes to a worker, as many as the request
// and the policy allow. Each comes with its input resolved — bindings, then
// memory reads — and checked against its contract; a node whose reads fail
// or whose input does not meet its contract is not handed out, and the
// attempt counts as failed.
func (db *DB) ClaimWorkflowNodes(ctx context.Context, req WorkflowClaimRequest) (WorkflowClaimResponse, error) {
	worker := strings.TrimSpace(req.Worker)
	if worker == "" {
		return WorkflowClaimResponse{}, fmt.Errorf("cortexdb: claim: worker is required")
	}
	want := req.Max
	if want <= 0 {
		want = 1
	}
	if err := db.applyWorkflowOutbox(ctx, req.InstanceID); err != nil {
		return WorkflowClaimResponse{}, fmt.Errorf("cortexdb: claim: %w", err)
	}

	type leased struct {
		claim WorkflowClaim
		spec  WorkflowNode
	}
	var picked []leased
	resp := WorkflowClaimResponse{Claims: []WorkflowClaim{}}
	err := db.workflowTx(ctx, func(t *wfTx) error {
		s, err := loadWFState(ctx, t, req.InstanceID)
		if err != nil {
			return err
		}
		now := t.now.UnixMilli()
		s.advance(now)
		nodes, why := s.pick(want, now)
		resp.Waiting = why
		for _, n := range nodes {
			token, err := workflowLeaseToken()
			if err != nil {
				return err
			}
			s.lease(n, worker, token, now)
			c := WorkflowClaim{InstanceID: s.inst.id, NodeID: n.spec.ID, Kind: n.spec.Kind, Name: n.spec.Name,
				Attempt: n.attempts, Lease: token, LeaseUntil: msTime(n.leaseUntil), Input: n.input, OutputSchema: n.spec.OutputSchema,
				Validates: n.spec.Validates, Rework: n.rework,
				Replan:       n.spec.Kind == WorkflowReasoning && s.inst.policy.Mode == WorkflowReplanning,
				Thinking:     n.spec.Thinking,
				Model:        n.spec.Model,
				ModelTier:    n.spec.ModelTier,
				Cascade:      n.spec.Cascade,
				MaxToolTurns: n.spec.MaxToolTurns,
				BudgetMS:     n.spec.BudgetMS,
				DeadlineMS:   s.inst.policy.DeadlineMS}
			for b := range n.spec.Branches {
				c.Branches = append(c.Branches, b)
			}
			slices.Sort(c.Branches)
			for _, ref := range n.spec.Tools {
				tool, err := getWorkflowTool(ctx, t.queryRow, ref)
				if err != nil {
					return err
				}
				c.Tools = append(c.Tools, tool)
			}
			picked = append(picked, leased{claim: c, spec: n.spec})
		}
		resp.Status = s.inst.status
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return WorkflowClaimResponse{}, fmt.Errorf("cortexdb: claim: %w", err)
	}
	if len(picked) == 0 {
		db.mirrorWorkflowQuietly(ctx, req.InstanceID)
		return resp, nil
	}

	// Memory reads, outside the lock.
	type resolved struct {
		input map[string]any
		reads []map[string]any
		err   error
	}
	results := make([]resolved, len(picked))
	for i, p := range picked {
		in := p.claim.Input
		if in == nil {
			in = map[string]any{}
		}
		var reads []map[string]any
		for j, op := range p.spec.Memory.Reads {
			out, err := db.runWorkflowRead(ctx, op, in)
			rec := map[string]any{"index": j, "op": op.Op, "as": op.As}
			if err != nil {
				rec["error"] = err.Error()
				reads = append(reads, rec)
				results[i] = resolved{reads: reads, err: fmt.Errorf("memory read %d (%s): %w", j, op.Op, err)}
				break
			}
			in[op.As] = out
			reads = append(reads, rec)
		}
		if results[i].err == nil {
			if err := validateWorkflowValue(p.spec.InputSchema, in); err != nil {
				results[i].err = fmt.Errorf("input does not meet the contract: %w", err)
			}
		}
		if results[i].err == nil && p.spec.Kind == WorkflowValidation && len(p.spec.Checks) > 0 {
			passed, summary, cerr := db.evaluateWorkflowGraphChecks(ctx, p.spec.Checks, in)
			if cerr != nil {
				results[i].err = fmt.Errorf("validation checks: %w", cerr)
			} else {
				in["_checks"] = summary
				in["_checks_passed"] = passed
			}
		}
		results[i].input, results[i].reads = in, reads
	}

	err = db.workflowTx(ctx, func(t *wfTx) error {
		s, err := loadWFState(ctx, t, req.InstanceID)
		if err != nil {
			return err
		}
		now := t.now.UnixMilli()
		for i, p := range picked {
			n := s.byID[p.claim.NodeID]
			if n == nil || n.state != WorkflowRunning || n.lease != p.claim.Lease {
				results[i].err = fmt.Errorf("lost its lease while its input was read")
				continue
			}
			for _, r := range results[i].reads {
				s.emit(WorkflowObsMemoryRead, n.spec.ID, n.attempts, r)
			}
			if results[i].err != nil {
				s.fail(n, results[i].err.Error(), now)
				continue
			}
			n.input, n.dirty = results[i].input, true
			s.emit(WorkflowObsInputResolved, n.spec.ID, n.attempts, map[string]any{"input": n.input})
		}
		s.advance(now)
		resp.Status = s.inst.status
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return WorkflowClaimResponse{}, fmt.Errorf("cortexdb: claim: %w", err)
	}
	autoReported := false
	for i, p := range picked {
		if results[i].err != nil {
			continue
		}
		p.claim.Input = results[i].input
		if p.spec.Kind == WorkflowValidation && p.spec.AutoValidate && len(p.spec.Checks) > 0 {
			passed, _ := results[i].input["_checks_passed"].(bool)
			summary, _ := results[i].input["_checks"].(map[string]any)
			reason := ""
			if !passed {
				reason = strings.Join(stringsFromAny(summary["failures"]), "; ")
			}
			if _, rerr := db.ReportWorkflowNode(ctx, WorkflowReportRequest{
				InstanceID: p.claim.InstanceID,
				NodeID:     p.claim.NodeID,
				Lease:      p.claim.Lease,
				Status:     WorkflowDone,
				Passed:     &passed,
				Reason:     reason,
				Output:     summary,
			}); rerr != nil {
				return WorkflowClaimResponse{}, fmt.Errorf("cortexdb: claim: auto-validate %s: %w", p.claim.NodeID, rerr)
			}
			autoReported = true
			continue
		}
		resp.Claims = append(resp.Claims, p.claim)
	}
	// If auto-validation nodes just resolved themselves and left no manual
	// claims in this batch, immediately claim whatever they unblocked (the
	// downstream node on pass, or the upstream rework node on fail).
	if autoReported && len(resp.Claims) == 0 {
		return db.ClaimWorkflowNodes(ctx, req)
	}
	if len(resp.Claims) == 0 && resp.Waiting == "" {
		resp.Waiting = "the nodes picked failed to resolve their input"
	}
	db.mirrorWorkflowQuietly(ctx, req.InstanceID)
	return resp, nil
}

// ReportWorkflowNode closes an attempt. A report that does not meet the
// node's contract — output against its schema, a decision's branch, a
// validation's verdict, a patch the policy does not allow or the graph
// cannot take — is a failed attempt, recorded, and returned as an error
// wrapping ErrWorkflowRefused.
func (db *DB) ReportWorkflowNode(ctx context.Context, req WorkflowReportRequest) (WorkflowReportResponse, error) {
	status := firstNonEmpty(strings.TrimSpace(req.Status), WorkflowDone)
	if status != WorkflowDone && status != WorkflowFailed {
		return WorkflowReportResponse{}, fmt.Errorf("cortexdb: report: status %q: want done or failed", req.Status)
	}
	var resp WorkflowReportResponse
	var refused error
	err := db.workflowTx(ctx, func(t *wfTx) error {
		s, err := loadWFState(ctx, t, req.InstanceID)
		if err != nil {
			return err
		}
		now := t.now.UnixMilli()
		n := s.byID[req.NodeID]
		if n == nil {
			return fmt.Errorf("node %s is not in instance %s: %w", req.NodeID, req.InstanceID, errWorkflowNotFound)
		}
		if n.state != WorkflowRunning || req.Lease == "" || n.lease != req.Lease {
			why := fmt.Sprintf("%s is %s, and the lease is not one it holds", n.spec.ID, n.state)
			refused = fmt.Errorf("%s: %w", why, ErrWorkflowRefused)
			s.emit(WorkflowObsNodeRefused, n.spec.ID, n.attempts, map[string]any{"why": why})
			return saveWFState(ctx, t, s)
		}
		before := map[string]string{}
		for _, m := range s.nodes {
			before[m.spec.ID] = m.state
		}
		report := map[string]any{"status": status}
		addReportData(report, req)
		if status == WorkflowFailed {
			s.emit(WorkflowObsNodeReported, n.spec.ID, n.attempts, report)
			s.fail(n, firstNonEmpty(req.Error, "the worker reported a failure"), now)
		} else if why := db.checkWorkflowReport(ctx, t, s, n, req); why != "" {
			report["status"], report["refused"] = WorkflowFailed, why
			s.emit(WorkflowObsNodeReported, n.spec.ID, n.attempts, report)
			refused = fmt.Errorf("%s: %s: %w", n.spec.ID, why, ErrWorkflowRefused)
			s.fail(n, "the report did not meet the contract: "+why, now)
		} else {
			s.emit(WorkflowObsNodeReported, n.spec.ID, n.attempts, report)
			if err := db.acceptWorkflowReport(ctx, t, s, n, req, now); err != nil {
				return err
			}
		}
		for _, id := range s.advance(now) {
			resp.Ready = append(resp.Ready, id)
		}
		for _, m := range s.nodes {
			if m.state == WorkflowReady && before[m.spec.ID] != WorkflowReady && !slices.Contains(resp.Ready, m.spec.ID) {
				resp.Ready = append(resp.Ready, m.spec.ID)
			}
		}
		resp.Status, resp.Revision = s.inst.status, s.inst.revision
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return WorkflowReportResponse{}, fmt.Errorf("cortexdb: report: %w", err)
	}
	if err := db.applyWorkflowOutbox(ctx, req.InstanceID); err != nil {
		return resp, fmt.Errorf("cortexdb: report: %w", err)
	}
	if refused == nil {
		// The outbox may have finished the node and freed its children.
		if inst, err := db.GetWorkflowInstance(ctx, req.InstanceID); err == nil {
			resp.Status, resp.Revision = inst.Status, inst.Revision
			for _, ns := range inst.Nodes {
				if ns.State == WorkflowReady && !slices.Contains(resp.Ready, ns.ID) {
					resp.Ready = append(resp.Ready, ns.ID)
				}
			}
		}
	} else {
		db.mirrorWorkflowQuietly(ctx, req.InstanceID)
	}
	if refused != nil {
		return resp, fmt.Errorf("cortexdb: report: %w", refused)
	}
	return resp, nil
}

func addReportData(data map[string]any, req WorkflowReportRequest) {
	if len(req.Output) > 0 {
		data["output"] = req.Output
	}
	if req.Error != "" {
		data["error"] = req.Error
	}
	if req.Branch != "" {
		data["branch"] = req.Branch
	}
	if req.Passed != nil {
		data["passed"] = *req.Passed
	}
	if req.Reason != "" {
		data["reason"] = req.Reason
	}
	if req.Patch != nil {
		data["patch"] = req.Patch
	}
	if req.Tokens > 0 {
		data["tokens"] = req.Tokens
	}
	if req.CostUSD > 0 {
		data["cost_usd"] = req.CostUSD
	}
	if req.Confidence != nil {
		data["confidence"] = *req.Confidence
	}
	if req.ModelID != "" {
		data["model_id"] = req.ModelID
	}
	if req.Escalations > 0 {
		data["escalations"] = req.Escalations
	}
	if req.Governance != nil {
		data["governance"] = req.Governance
	}
}

// checkWorkflowReport says why a done report does not meet the node's
// contract, or "" when it does.
func (db *DB) checkWorkflowReport(ctx context.Context, t *wfTx, s *wfState, n *wfNode, req WorkflowReportRequest) string {
	if err := validateWorkflowValue(n.spec.OutputSchema, req.Output); err != nil && len(n.spec.OutputSchema) > 0 {
		return "the output does not meet the output schema: " + err.Error()
	}
	switch n.spec.Kind {
	case WorkflowDecision:
		if _, ok := n.spec.Branches[req.Branch]; !ok {
			names := make([]string, 0, len(n.spec.Branches))
			for b := range n.spec.Branches {
				names = append(names, b)
			}
			slices.Sort(names)
			return fmt.Sprintf("branch %q is not one of %s", req.Branch, strings.Join(names, ", "))
		}
	case WorkflowValidation:
		if req.Passed == nil {
			return "a validation reports passed true or false"
		}
	default:
		if req.Branch != "" || req.Passed != nil {
			return fmt.Sprintf("a %s node reports neither a branch nor a verdict", n.spec.Kind)
		}
	}
	if req.Patch != nil {
		if n.spec.Kind != WorkflowReasoning {
			return "only a reasoning node may patch the graph"
		}
		if s.inst.policy.Mode != WorkflowReplanning {
			return fmt.Sprintf("policy %s does not replan", workflowPolicyRef(s.inst.policy))
		}
		if why := db.applyWorkflowPatch(ctx, t, s, n, *req.Patch, true); why != "" {
			return "the patch: " + why
		}
	}
	return ""
}

// acceptWorkflowReport applies a report that met the contract.
func (db *DB) acceptWorkflowReport(ctx context.Context, t *wfTx, s *wfState, n *wfNode, req WorkflowReportRequest, now int64) error {
	if req.Patch != nil {
		db.applyWorkflowPatch(ctx, t, s, n, *req.Patch, false)
	}
	if n.spec.Kind == WorkflowValidation && !*req.Passed {
		n.output = req.Output
		s.validationFailed(n, req.Reason, now)
		return nil
	}
	// Every write is rendered before any is queued: a write with a hole in
	// it fails the attempt, and none of its writes may land.
	rendered := make([]string, 0, len(n.spec.Memory.Writes))
	for i, op := range n.spec.Memory.Writes {
		args, err := workflowWriteArgs(op, n.input, req.Output, s.inst.id, n.spec.ID, n.attempts, i)
		if err != nil {
			s.fail(n, fmt.Sprintf("memory write %d (%s): %v", i, op.Op, err), now)
			return nil
		}
		text, err := json.Marshal(map[string]any{"tool": workflowMemoryWrites[op.Op], "op": op.Op, "args": args})
		if err != nil {
			return err
		}
		rendered = append(rendered, string(text))
	}
	for i, text := range rendered {
		if _, err := t.exec(ctx, `INSERT INTO workflow_outbox (instance_id, node_id, attempt, idx, op) VALUES (?, ?, ?, ?, ?)`,
			s.inst.id, n.spec.ID, n.attempts, i, text); err != nil {
			return err
		}
	}
	s.succeed(n, req, len(rendered) > 0, now)
	return nil
}

// applyWorkflowPatch checks a replan's patch against the graph and, unless
// dryRun, applies it as the next revision. It returns why the patch cannot
// be applied, or "".
func (db *DB) applyWorkflowPatch(ctx context.Context, t *wfTx, s *wfState, by *wfNode, patch WorkflowPatch, dryRun bool) string {
	movable := func(id string) (*wfNode, string) {
		n := s.byID[id]
		if n == nil || n.state == WorkflowCancelled {
			return nil, fmt.Sprintf("%s is not in the graph", id)
		}
		if n.state != WorkflowPending && n.state != WorkflowReady {
			return nil, fmt.Sprintf("%s is %s; a patch changes only nodes that have not started", id, n.state)
		}
		return n, ""
	}
	cancel := map[string]bool{}
	for _, id := range patch.Cancel {
		if _, why := movable(id); why != "" {
			return why
		}
		cancel[id] = true
	}
	replace := map[string]WorkflowNode{}
	for _, spec := range patch.Replace {
		if _, why := movable(spec.ID); why != "" {
			return why
		}
		if cancel[spec.ID] {
			return fmt.Sprintf("%s is both replaced and cancelled", spec.ID)
		}
		replace[spec.ID] = spec
	}
	for _, spec := range patch.Add {
		if _, taken := s.byID[spec.ID]; taken {
			return fmt.Sprintf("%s is already a node of this instance (a cancelled one keeps its id)", spec.ID)
		}
	}
	if len(patch.Add)+len(patch.Replace)+len(patch.Cancel) == 0 {
		return "it changes nothing"
	}
	var graphNodes []WorkflowNode
	for _, n := range s.nodes {
		if n.state == WorkflowCancelled || cancel[n.spec.ID] {
			continue
		}
		if r, ok := replace[n.spec.ID]; ok {
			graphNodes = append(graphNodes, r)
			continue
		}
		graphNodes = append(graphNodes, n.spec)
	}
	graphNodes = append(graphNodes, patch.Add...)
	def, err := getWorkflowDefinition(ctx, t.queryRow, fmt.Sprintf("%s@%d", s.inst.defID, s.inst.defVersion))
	if err != nil {
		return err.Error()
	}
	checked, err := checkWorkflowGraph(ctx, t.queryRow, def.InputSchema, graphNodes)
	if err != nil {
		return err.Error()
	}
	if dryRun {
		return ""
	}

	now := t.now.UnixMilli()
	rev := s.inst.revision + 1
	for id := range cancel {
		n := s.byID[id]
		s.set(n, WorkflowCancelled, fmt.Sprintf("cancelled by %s in revision %d", by.spec.ID, rev), now)
	}
	byID := map[string]WorkflowNode{}
	for _, n := range checked {
		byID[n.ID] = n
	}
	for id := range replace {
		n := s.byID[id]
		n.spec, n.dirty = byID[id], true
		s.set(n, WorkflowPending, fmt.Sprintf("replaced by %s in revision %d", by.spec.ID, rev), now)
	}
	for _, spec := range patch.Add {
		n := &wfNode{spec: byID[spec.ID], state: WorkflowPending, passed: -1, addedIn: rev, fresh: true, dirty: true}
		s.nodes = append(s.nodes, n)
		s.byID[spec.ID] = n
	}
	for i, n := range checked {
		if m := s.byID[n.ID]; m.ord != i {
			m.ord, m.dirty = i, true
		}
	}
	tail := len(checked)
	for _, n := range s.nodes {
		if n.state == WorkflowCancelled && n.ord < tail {
			n.ord, n.dirty = tail, true
			tail++
		}
	}
	s.inst.revision, s.inst.dirty = rev, true
	s.index()
	text, _ := json.Marshal(patch)
	if _, err := t.exec(ctx, `INSERT INTO workflow_revisions (instance_id, revision, node_id, patch, created_ms) VALUES (?, ?, ?, ?, ?)`,
		s.inst.id, rev, by.spec.ID, string(text), now); err != nil {
		return err.Error()
	}
	s.emit(WorkflowObsRevision, by.spec.ID, by.attempts, map[string]any{"revision": rev, "patch": patch})
	return ""
}

// CancelWorkflow ends a running instance. Nodes that were running lose their
// leases; their reports are refused.
func (db *DB) CancelWorkflow(ctx context.Context, instanceID, reason string) (WorkflowInstance, error) {
	err := db.workflowTx(ctx, func(t *wfTx) error {
		s, err := loadWFState(ctx, t, instanceID)
		if err != nil {
			return err
		}
		if s.inst.status != WorkflowInstanceRunning {
			return fmt.Errorf("instance %s is already %s", instanceID, s.inst.status)
		}
		s.cancelInstance(firstNonEmpty(strings.TrimSpace(reason), "cancelled"), t.now.UnixMilli())
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: cancel workflow: %w", err)
	}
	return db.GetWorkflowInstance(ctx, instanceID)
}

// --- The outbox ------------------------------------------------------------

type wfOutboxRow struct {
	node    string
	attempt int
	idx     int
	tool    string
	op      string
	args    map[string]any
}

// applyWorkflowOutbox applies the memory writes of reported nodes that have
// not been applied yet, then finishes those nodes. It is safe to run twice at
// once: each write is idempotent, and the bookkeeping is under the lock.
func (db *DB) applyWorkflowOutbox(ctx context.Context, instanceID string) error {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return err
	}
	rows, err := db.query(ctx, `SELECT node_id, attempt, idx, op FROM workflow_outbox WHERE instance_id = ? AND applied = 0 ORDER BY node_id, attempt, idx`, instanceID)
	if err != nil {
		return err
	}
	var pending []wfOutboxRow
	for rows.Next() {
		var r wfOutboxRow
		var text string
		if err := rows.Scan(&r.node, &r.attempt, &r.idx, &text); err != nil {
			_ = rows.Close()
			return err
		}
		var op struct {
			Tool string         `json:"tool"`
			Op   string         `json:"op"`
			Args map[string]any `json:"args"`
		}
		if err := json.Unmarshal([]byte(text), &op); err != nil {
			_ = rows.Close()
			return err
		}
		r.tool, r.op, r.args = op.Tool, op.Op, op.Args
		pending = append(pending, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(pending) == 0 {
		db.mirrorWorkflowQuietly(ctx, instanceID)
		return nil
	}
	type outcome struct {
		row wfOutboxRow
		err error
		res any
	}
	outcomes := make([]outcome, 0, len(pending))
	failedAttempt := map[string]bool{}
	for _, r := range pending {
		key := fmt.Sprintf("%s/%d", r.node, r.attempt)
		if failedAttempt[key] {
			continue
		}
		res, err := db.callWorkflowMemoryTool(ctx, r.tool, r.args)
		outcomes = append(outcomes, outcome{row: r, err: err, res: res})
		if err != nil {
			failedAttempt[key] = true
		}
	}
	err = db.workflowTx(ctx, func(t *wfTx) error {
		s, err := loadWFState(ctx, t, instanceID)
		if err != nil {
			return err
		}
		now := t.now.UnixMilli()
		for _, o := range outcomes {
			n := s.byID[o.row.node]
			var cur int
			if err := t.queryRow(ctx, `SELECT applied FROM workflow_outbox WHERE instance_id = ? AND node_id = ? AND attempt = ? AND idx = ?`,
				instanceID, o.row.node, o.row.attempt, o.row.idx).Scan(&cur); err != nil {
				return err
			}
			if cur != 0 {
				continue // another worker applied it
			}
			data := map[string]any{"index": o.row.idx, "op": o.row.op, "tool": o.row.tool, "args": o.row.args}
			mark := 1
			if o.err != nil {
				data["error"] = o.err.Error()
				mark = 2
			}
			s.emit(WorkflowObsMemoryWrite, o.row.node, o.row.attempt, data)
			if _, err := t.exec(ctx, `UPDATE workflow_outbox SET applied = ? WHERE instance_id = ? AND node_id = ? AND attempt = ? AND idx = ?`,
				mark, instanceID, o.row.node, o.row.attempt, o.row.idx); err != nil {
				return err
			}
			if o.err != nil && n != nil && n.state == WorkflowCommitting && n.attempts == o.row.attempt {
				// The rest of this attempt's writes are abandoned with it.
				if _, err := t.exec(ctx, `UPDATE workflow_outbox SET applied = 2 WHERE instance_id = ? AND node_id = ? AND attempt = ? AND applied = 0`,
					instanceID, o.row.node, o.row.attempt); err != nil {
					return err
				}
				s.fail(n, fmt.Sprintf("memory write %d (%s): %v", o.row.idx, o.row.op, o.err), now)
			}
		}
		for _, n := range s.nodes {
			if n.state != WorkflowCommitting {
				continue
			}
			var left int
			if err := t.queryRow(ctx, `SELECT COUNT(*) FROM workflow_outbox WHERE instance_id = ? AND node_id = ? AND attempt = ? AND applied = 0`,
				instanceID, n.spec.ID, n.attempts).Scan(&left); err != nil {
				return err
			}
			if left == 0 {
				s.committed(n, now)
			}
		}
		s.advance(now)
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return fmt.Errorf("apply memory writes: %w", err)
	}
	db.mirrorWorkflowQuietly(ctx, instanceID)
	return nil
}

// --- Loading and saving ----------------------------------------------------

func loadWFState(ctx context.Context, t *wfTx, id string) (*wfState, error) {
	if err := t.lockInstance(ctx, id); err != nil {
		return nil, err
	}
	inst := &wfInstance{id: id}
	var policy, input string
	if err := t.queryRow(ctx, `SELECT definition_id, definition_version, policy, status, revision, input, error, run_id, created_ms, updated_ms
		FROM workflow_instances WHERE id = ?`, id).Scan(&inst.defID, &inst.defVersion, &policy, &inst.status, &inst.revision,
		&input, &inst.errText, &inst.runID, &inst.created, &inst.updated); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(policy), &inst.policy); err != nil {
		return nil, fmt.Errorf("instance %s: policy: %w", id, err)
	}
	var err error
	if inst.input, err = unmarshalMap(input); err != nil {
		return nil, fmt.Errorf("instance %s: input: %w", id, err)
	}
	nodes, err := scanWFNodes(ctx, t.query, id)
	if err != nil {
		return nil, err
	}
	return newWFState(inst, nodes), nil
}

type rowsQuerier func(ctx context.Context, q string, args ...any) (*sql.Rows, error)

func scanWFNodes(ctx context.Context, query rowsQuerier, id string) ([]*wfNode, error) {
	rows, err := query(ctx, `SELECT node_id, ord, spec, state, attempts, reworks, waiting, input, output, error, branch, passed,
		lease, worker, lease_until_ms, ready_at_ms, added_in, started_ms, ended_ms, step_id, rework, attempt_base
		FROM workflow_nodes WHERE instance_id = ? ORDER BY ord, node_id`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var nodes []*wfNode
	for rows.Next() {
		n := &wfNode{}
		var nodeID, spec, input, output, rework string
		if err := rows.Scan(&nodeID, &n.ord, &spec, &n.state, &n.attempts, &n.reworks, &n.waiting, &input, &output, &n.errText,
			&n.branch, &n.passed, &n.lease, &n.worker, &n.leaseUntil, &n.readyAt, &n.addedIn, &n.started, &n.ended, &n.stepID, &rework, &n.base); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(spec), &n.spec); err != nil {
			return nil, fmt.Errorf("node %s: %w", nodeID, err)
		}
		for _, f := range []struct {
			text string
			dst  *map[string]any
		}{{input, &n.input}, {output, &n.output}, {rework, &n.rework}} {
			m, err := unmarshalMap(f.text)
			if err != nil {
				return nil, fmt.Errorf("node %s: %w", nodeID, err)
			}
			*f.dst = m
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

func saveWFState(ctx context.Context, t *wfTx, s *wfState) error {
	now := t.now.UnixMilli()
	for _, n := range s.nodes {
		if !n.dirty && !n.fresh {
			continue
		}
		if n.state == WorkflowRunning && n.attempts > 0 {
			n.stepID = fmt.Sprintf("%s/%s/%d", s.inst.runID, n.spec.ID, n.attempts)
		}
		spec, err := json.Marshal(n.spec)
		if err != nil {
			return err
		}
		texts := make([]string, 3)
		for i, m := range []map[string]any{n.input, n.output, n.rework} {
			if texts[i], err = marshalText(m); err != nil {
				return fmt.Errorf("node %s: %w", n.spec.ID, err)
			}
		}
		args := []any{n.ord, string(spec), n.state, n.attempts, n.reworks, n.waiting, texts[0], texts[1], n.errText, n.branch, n.passed,
			n.lease, n.worker, n.leaseUntil, n.readyAt, n.addedIn, n.started, n.ended, n.stepID, texts[2], n.base}
		if n.fresh {
			_, err = t.exec(ctx, `INSERT INTO workflow_nodes (ord, spec, state, attempts, reworks, waiting, input, output, error, branch, passed,
				lease, worker, lease_until_ms, ready_at_ms, added_in, started_ms, ended_ms, step_id, rework, attempt_base, instance_id, node_id)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, append(args, s.inst.id, n.spec.ID)...)
		} else {
			_, err = t.exec(ctx, `UPDATE workflow_nodes SET ord = ?, spec = ?, state = ?, attempts = ?, reworks = ?, waiting = ?, input = ?, output = ?,
				error = ?, branch = ?, passed = ?, lease = ?, worker = ?, lease_until_ms = ?, ready_at_ms = ?, added_in = ?, started_ms = ?,
				ended_ms = ?, step_id = ?, rework = ?, attempt_base = ? WHERE instance_id = ? AND node_id = ?`, append(args, s.inst.id, n.spec.ID)...)
		}
		if err != nil {
			return fmt.Errorf("node %s: %w", n.spec.ID, err)
		}
		n.dirty, n.fresh = false, false
	}
	if s.inst.dirty || len(s.events) > 0 {
		if _, err := t.exec(ctx, `UPDATE workflow_instances SET status = ?, revision = ?, error = ?, updated_ms = ? WHERE id = ?`,
			s.inst.status, s.inst.revision, s.inst.errText, now, s.inst.id); err != nil {
			return err
		}
	}
	for _, e := range s.events {
		data := e.data
		if e.kind == WorkflowObsNodeClaimed {
			if n := s.byID[e.node]; n != nil {
				data["step_id"] = n.stepID
				data["kind"] = n.spec.Kind
				data["name"] = firstNonEmpty(n.spec.Name, n.spec.ID)
				var after []string
				for _, p := range n.spec.After {
					if pn := s.byID[p]; pn != nil && pn.stepID != "" && pn.state == WorkflowDone {
						after = append(after, pn.stepID)
					}
				}
				data["after_steps"] = after
			}
		}
		if err := t.observe(ctx, s.inst.id, e.kind, e.node, e.attempt, data); err != nil {
			return err
		}
	}
	s.events = nil
	return nil
}

func workflowLeaseToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// --- Reading ---------------------------------------------------------------

// GetWorkflowInstance reads an instance whole: its pinned policy and the
// state of every node, cancelled ones included.
func (db *DB) GetWorkflowInstance(ctx context.Context, id string) (WorkflowInstance, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowInstance{}, err
	}
	var inst WorkflowInstance
	var policy, input string
	var created, updated int64
	err := db.queryRow(ctx, `SELECT id, definition_id, definition_version, policy, status, revision, input, error, run_id, created_ms, updated_ms
		FROM workflow_instances WHERE id = ?`, id).Scan(&inst.ID, &inst.DefinitionID, &inst.DefinitionVersion, &policy, &inst.Status,
		&inst.Revision, &input, &inst.Error, &inst.RunID, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowInstance{}, fmt.Errorf("cortexdb: workflow instance %s: %w", id, errWorkflowNotFound)
	}
	if err != nil {
		return WorkflowInstance{}, err
	}
	if err := json.Unmarshal([]byte(policy), &inst.Policy); err != nil {
		return WorkflowInstance{}, err
	}
	if inst.Input, err = unmarshalMap(input); err != nil {
		return WorkflowInstance{}, err
	}
	inst.CreatedAt, inst.UpdatedAt = msTime(created), msTime(updated)
	nodes, err := scanWFNodes(ctx, db.query, id)
	if err != nil {
		return WorkflowInstance{}, err
	}
	inst.Nodes = make([]WorkflowNodeState, 0, len(nodes))
	for _, n := range nodes {
		ns := WorkflowNodeState{WorkflowNode: n.spec, State: n.state, Attempts: n.attempts, Waiting: n.waiting, Output: n.output,
			Error: n.errText, Branch: n.branch, Worker: n.worker, LeaseUntil: msTime(n.leaseUntil), ReadyAt: msTime(n.readyAt),
			AddedIn: n.addedIn, StartedAt: msTime(n.started), EndedAt: msTime(n.ended), StepID: n.stepID, Reworks: n.reworks, Rework: n.rework}
		if n.passed >= 0 {
			ok := n.passed == 1
			ns.Passed = &ok
		}
		inst.Nodes = append(inst.Nodes, ns)
	}
	return inst, nil
}

// WorkflowInstanceSummary is an instance in a listing.
type WorkflowInstanceSummary struct {
	ID                string    `json:"id"`
	DefinitionID      string    `json:"definition_id"`
	DefinitionVersion int       `json:"definition_version"`
	Status            string    `json:"status"`
	Revision          int       `json:"revision"`
	Error             string    `json:"error,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// WorkflowInstancesRequest lists instances, newest first.
type WorkflowInstancesRequest struct {
	// Workflow narrows to one definition id; Status to one status.
	Workflow string `json:"workflow,omitempty"`
	Status   string `json:"status,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Cursor   string `json:"cursor,omitempty"`
}

// WorkflowInstancesResponse is a page of instances.
type WorkflowInstancesResponse struct {
	Instances  []WorkflowInstanceSummary `json:"instances"`
	NextCursor string                    `json:"next_cursor,omitempty"`
}

// ListWorkflowInstances lists instances, newest first.
func (db *DB) ListWorkflowInstances(ctx context.Context, req WorkflowInstancesRequest) (WorkflowInstancesResponse, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowInstancesResponse{}, err
	}
	limit := req.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	q := `SELECT id, definition_id, definition_version, status, revision, error, created_ms, updated_ms FROM workflow_instances WHERE 1 = 1`
	var args []any
	if req.Workflow != "" {
		q += ` AND definition_id = ?`
		args = append(args, req.Workflow)
	}
	if req.Status != "" {
		q += ` AND status = ?`
		args = append(args, req.Status)
	}
	if req.Cursor != "" {
		ts, id, err := decodeListingCursor(listingCursorKindWorkflowInstances, req.Cursor)
		if err != nil {
			return WorkflowInstancesResponse{}, fmt.Errorf("cortexdb: list workflow instances: %w", err)
		}
		ms := ts.UnixMilli()
		q += ` AND (created_ms < ? OR (created_ms = ? AND id < ?))`
		args = append(args, ms, ms, id)
	}
	q += ` ORDER BY created_ms DESC, id DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := db.query(ctx, q, args...)
	if err != nil {
		return WorkflowInstancesResponse{}, err
	}
	defer func() { _ = rows.Close() }()
	out := WorkflowInstancesResponse{Instances: []WorkflowInstanceSummary{}}
	var lastCreated int64
	for rows.Next() {
		var s WorkflowInstanceSummary
		var created, updated int64
		if err := rows.Scan(&s.ID, &s.DefinitionID, &s.DefinitionVersion, &s.Status, &s.Revision, &s.Error, &created, &updated); err != nil {
			return WorkflowInstancesResponse{}, err
		}
		if len(out.Instances) == limit {
			out.NextCursor = encodeListingCursor(listingCursorKindWorkflowInstances, msTime(lastCreated), out.Instances[limit-1].ID)
			break
		}
		s.CreatedAt, s.UpdatedAt = msTime(created), msTime(updated)
		lastCreated = created
		out.Instances = append(out.Instances, s)
	}
	return out, rows.Err()
}

// WorkflowObservationsRequest reads an instance's record, oldest first.
type WorkflowObservationsRequest struct {
	InstanceID string `json:"instance_id"`
	// NodeID narrows to one node; Kind to one kind of entry.
	NodeID string `json:"node_id,omitempty"`
	Kind   string `json:"kind,omitempty"`
	// After is the seq to read after (0: from the start).
	After int64 `json:"after,omitempty"`
	Limit int   `json:"limit,omitempty"`
}

// WorkflowObservationsResponse is a page of the record. Next is the seq to
// pass as After for the page after it (0: this was the last).
type WorkflowObservationsResponse struct {
	Observations []WorkflowObservation `json:"observations"`
	Next         int64                 `json:"next,omitempty"`
}

// ListWorkflowObservations reads an instance's append-only record.
func (db *DB) ListWorkflowObservations(ctx context.Context, req WorkflowObservationsRequest) (WorkflowObservationsResponse, error) {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return WorkflowObservationsResponse{}, err
	}
	limit := req.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := `SELECT seq, at_ms, kind, node_id, attempt, data FROM workflow_observations WHERE instance_id = ? AND seq > ?`
	args := []any{req.InstanceID, req.After}
	if req.NodeID != "" {
		q += ` AND node_id = ?`
		args = append(args, req.NodeID)
	}
	if req.Kind != "" {
		q += ` AND kind = ?`
		args = append(args, req.Kind)
	}
	q += ` ORDER BY seq LIMIT ?`
	args = append(args, limit+1)
	rows, err := db.query(ctx, q, args...)
	if err != nil {
		return WorkflowObservationsResponse{}, err
	}
	defer func() { _ = rows.Close() }()
	out := WorkflowObservationsResponse{Observations: []WorkflowObservation{}}
	for rows.Next() {
		o := WorkflowObservation{InstanceID: req.InstanceID}
		var at int64
		var data string
		if err := rows.Scan(&o.Seq, &at, &o.Kind, &o.NodeID, &o.Attempt, &data); err != nil {
			return WorkflowObservationsResponse{}, err
		}
		if len(out.Observations) == limit {
			out.Next = out.Observations[limit-1].Seq
			break
		}
		o.At = msTime(at)
		if o.Data, err = unmarshalMap(data); err != nil {
			return WorkflowObservationsResponse{}, err
		}
		out.Observations = append(out.Observations, o)
	}
	return out, rows.Err()
}
