package cortexdb

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Tool calls through the registry, and the mirror of the record into the
// execution graph.
//
// A node calls a tool in two steps around the side effect: StartWorkflowTool
// Call checks the call (the node holds its lease, names the tool, and the
// arguments meet the tool's input schema) and records it before anything
// happens; EndWorkflowToolCall checks the result against the output schema
// and records it with its timing and cost. A refused call is recorded too.
// InvokeWorkflowTool does both around a graph_write tool the store runs
// itself.
//
// The record is the source of truth. The execution graph (execution.go) is
// built from it: the instance is a run, each attempt of a node a step
// (reasoning an LLMCall, execution a ToolCall, decision a DecisionPoint,
// validation a Validation), each tool call and memory operation a step under
// it. The mirror reads the record from where it last stopped, so a crash or
// a failed graph write only delays it.

// StartWorkflowToolCall checks a node's tool call and records it.
func (db *DB) StartWorkflowToolCall(ctx context.Context, req WorkflowToolCallStart) (WorkflowToolCall, error) {
	// Evaluate optional pre-action SHACL gate outside workflowTx to avoid nested SQLite locks.
	var preActionErr string
	if toolSpec, err := db.GetWorkflowTool(ctx, req.Tool); err == nil && len(toolSpec.PreActionShapes) > 0 {
		resp, serr := db.ValidateKnowledgeGraphSHACL(ctx, KnowledgeGraphSHACLValidateRequest{Shapes: toolSpec.PreActionShapes})
		if serr != nil {
			preActionErr = "pre-action SHACL check failed: " + serr.Error()
		} else if resp != nil && !resp.Report.Conforms {
			preActionErr = fmt.Sprintf("pre-action SHACL gate violated (%d violations)", len(resp.Report.Results))
		}
	}
	var out WorkflowToolCall
	var refused error
	err := db.workflowTx(ctx, func(t *wfTx) error {
		s, err := loadWFState(ctx, t, req.InstanceID)
		if err != nil {
			return err
		}
		n, why := s.leased(req.NodeID, req.Lease)
		var tool WorkflowTool
		if why == "" {
			tool, why = nodeTool(ctx, t, n, req.Tool)
		}
		if why == "" {
			if err := validateWorkflowValue(tool.InputSchema, req.Args); err != nil {
				why = "the arguments do not meet the input schema: " + err.Error()
			}
		}
		if why == "" && preActionErr != "" {
			why = preActionErr
		}
		attempt := 0
		if n != nil {
			attempt = n.attempts
		}
		if why != "" {
			refused = fmt.Errorf("tool %s: %s: %w", req.Tool, why, ErrWorkflowRefused)
			s.emit(WorkflowObsToolRefused, req.NodeID, attempt, map[string]any{"tool": req.Tool, "args": req.Args, "why": why})
			return saveWFState(ctx, t, s)
		}
		callID, err := workflowLeaseToken()
		if err != nil {
			return err
		}
		out = WorkflowToolCall{CallID: callID[:12], Tool: tool, Attempt: attempt}
		s.emit(WorkflowObsToolStarted, n.spec.ID, attempt, map[string]any{
			"call_id": out.CallID, "tool": fmt.Sprintf("%s@%d", tool.Name, tool.Version), "kind": tool.Kind, "effect": tool.Effect,
			"args": req.Args, "started_ms": t.now.UnixMilli()})
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return WorkflowToolCall{}, fmt.Errorf("cortexdb: tool call: %w", err)
	}
	db.mirrorWorkflowQuietly(ctx, req.InstanceID)
	if refused != nil {
		return WorkflowToolCall{}, fmt.Errorf("cortexdb: tool call: %w", refused)
	}
	return out, nil
}

// EndWorkflowToolCall records a call's result, checked against the tool's
// output schema unless the call failed.
func (db *DB) EndWorkflowToolCall(ctx context.Context, req WorkflowToolCallEnd) error {
	var (
		refused          error
		recordedToolName string
		recordedSuccess  bool
		recordedDuration int64
	)
	err := db.workflowTx(ctx, func(t *wfTx) error {
		s, err := loadWFState(ctx, t, req.InstanceID)
		if err != nil {
			return err
		}
		n, why := s.leased(req.NodeID, req.Lease)
		if why != "" {
			refused = fmt.Errorf("%s: %w", why, ErrWorkflowRefused)
			s.emit(WorkflowObsToolRefused, req.NodeID, 0, map[string]any{"call_id": req.CallID, "why": why})
			return saveWFState(ctx, t, s)
		}
		started, ended, err := findToolCall(ctx, t, s.inst.id, n.spec.ID, n.attempts, req.CallID)
		if err != nil {
			return err
		}
		if started == nil {
			return fmt.Errorf("call %s was not started by this attempt of %s: %w", req.CallID, n.spec.ID, errWorkflowNotFound)
		}
		if ended {
			return fmt.Errorf("call %s has already ended: %w", req.CallID, ErrWorkflowRefused)
		}
		ref, _ := started["tool"].(string)
		tool, err := getWorkflowTool(ctx, t.queryRow, ref)
		if err != nil {
			return err
		}
		data := map[string]any{"call_id": req.CallID, "tool": ref}
		duration := req.DurationMS
		if startedMS, ok := started["started_ms"].(float64); ok && duration <= 0 {
			duration = t.now.UnixMilli() - int64(startedMS)
		}
		data["duration_ms"] = duration
		if req.Tokens > 0 {
			data["tokens"] = req.Tokens
		}
		if req.CostUSD > 0 {
			data["cost_usd"] = req.CostUSD
		}
		if req.Error != "" {
			data["error"] = req.Error
		} else {
			data["result"] = req.Result
			if err := validateWorkflowValue(tool.OutputSchema, req.Result); err != nil && len(tool.OutputSchema) > 0 {
				why := "the result does not meet the output schema: " + err.Error()
				data["error"] = why
				refused = fmt.Errorf("tool %s: %s: %w", ref, why, ErrWorkflowRefused)
			}
		}
		s.emit(WorkflowObsToolEnded, n.spec.ID, n.attempts, data)
		recordedToolName = tool.Name
		recordedSuccess = data["error"] == nil
		recordedDuration = duration
		return saveWFState(ctx, t, s)
	})
	if err != nil {
		return fmt.Errorf("cortexdb: tool call: %w", err)
	}
	db.mirrorWorkflowQuietly(ctx, req.InstanceID)
	if recordedToolName != "" {
		db.recordCapabilityExecutionQuietly(ctx, req.InstanceID, recordedToolName, recordedSuccess, recordedDuration)
	}
	if refused != nil {
		return fmt.Errorf("cortexdb: tool call: %w", refused)
	}
	return nil
}

// workflowStoreTools are the graph_write tools the store can run itself: a
// registered graph_write tool of one of these names is CortexDB's own.
var workflowStoreTools = []string{"memory_save", "knowledge_save", "upsert_entities", "upsert_relations", "decision_record"}

// workflowStoreToolOps maps the store's write tools to the memory-write op
// whose id and provenance rules they follow.
var workflowStoreToolOps = map[string]string{"memory_save": "memory", "knowledge_save": "knowledge",
	"upsert_entities": "entities", "upsert_relations": "relations"}

// plainWorkflowArgs copies arguments as plain JSON, so stamping them changes
// nothing the caller holds.
func plainWorkflowArgs(args map[string]any) (map[string]any, error) {
	out := map[string]any{}
	if len(args) == 0 {
		return out, nil
	}
	b, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return out, json.Unmarshal(b, &out)
}

// InvokeWorkflowTool runs a graph_write tool the store holds (memory_save,
// knowledge_save, upsert_entities, upsert_relations, decision_record) for a
// node: checked, run, and recorded as one call.
func (db *DB) InvokeWorkflowTool(ctx context.Context, req WorkflowToolCallStart) (any, error) {
	name, _, err := splitWorkflowRef(req.Tool)
	if err != nil {
		return nil, fmt.Errorf("cortexdb: invoke tool: %w", err)
	}
	if !slices.Contains(workflowStoreTools, name) {
		return nil, fmt.Errorf("cortexdb: invoke tool: %s is not a tool the store runs (%s); call it yourself between StartWorkflowToolCall and EndWorkflowToolCall",
			name, strings.Join(workflowStoreTools, ", "))
	}
	call, err := db.StartWorkflowToolCall(ctx, req)
	if err != nil {
		return nil, err
	}
	if call.Tool.Kind != WorkflowToolGraphWrite {
		_ = db.EndWorkflowToolCall(ctx, WorkflowToolCallEnd{InstanceID: req.InstanceID, NodeID: req.NodeID, Lease: req.Lease, CallID: call.CallID,
			Error: "registered as " + call.Tool.Kind + ", not graph_write"})
		return nil, fmt.Errorf("cortexdb: invoke tool: %s is registered as %s; the store runs only graph_write tools", req.Tool, call.Tool.Kind)
	}
	// The write carries the node's provenance, and an id stable for this
	// call when it names none.
	args, err := plainWorkflowArgs(req.Args)
	if err != nil {
		return nil, fmt.Errorf("cortexdb: invoke tool %s: %w", name, err)
	}
	if op := workflowStoreToolOps[name]; op != "" {
		if err := stampWorkflowWrite(op, args, req.InstanceID, req.NodeID, call.Attempt,
			fmt.Sprintf("wf:%s:%s:%d:call-%s", req.InstanceID, req.NodeID, call.Attempt, call.CallID)); err != nil {
			_ = db.EndWorkflowToolCall(ctx, WorkflowToolCallEnd{InstanceID: req.InstanceID, NodeID: req.NodeID, Lease: req.Lease, CallID: call.CallID, Error: err.Error()})
			return nil, fmt.Errorf("cortexdb: invoke tool %s: %w", name, err)
		}
	}
	started := time.Now()
	result, callErr := db.callWorkflowMemoryTool(ctx, name, args)
	end := WorkflowToolCallEnd{InstanceID: req.InstanceID, NodeID: req.NodeID, Lease: req.Lease, CallID: call.CallID,
		Result: result, DurationMS: max(time.Since(started).Milliseconds(), 1)}
	if callErr != nil {
		end.Result, end.Error = nil, callErr.Error()
	}
	if err := db.EndWorkflowToolCall(ctx, end); err != nil {
		return nil, err
	}
	if callErr != nil {
		return nil, fmt.Errorf("cortexdb: invoke tool %s: %w", name, callErr)
	}
	return result, nil
}

// leased finds a node a caller holds the lease of.
func (s *wfState) leased(nodeID, lease string) (*wfNode, string) {
	n := s.byID[nodeID]
	if n == nil {
		return nil, fmt.Sprintf("%s is not a node of instance %s", nodeID, s.inst.id)
	}
	if n.state != WorkflowRunning || lease == "" || n.lease != lease {
		return n, fmt.Sprintf("%s is %s, and the lease is not one it holds", nodeID, n.state)
	}
	return n, ""
}

// nodeTool finds the tool a node may call by its name, at the version the
// node pinned.
func nodeTool(ctx context.Context, t *wfTx, n *wfNode, ref string) (WorkflowTool, string) {
	name, version, err := splitWorkflowRef(ref)
	if err != nil {
		return WorkflowTool{}, err.Error()
	}
	for _, pinned := range n.spec.Tools {
		pn, pv, _ := splitWorkflowRef(pinned)
		if pn != name || (version != 0 && version != pv) {
			continue
		}
		tool, err := getWorkflowTool(ctx, t.queryRow, pinned)
		if err != nil {
			return WorkflowTool{}, err.Error()
		}
		return tool, ""
	}
	return WorkflowTool{}, fmt.Sprintf("%s may call %s, not %s", n.spec.ID, strings.Join(n.spec.Tools, ", "), ref)
}

// findToolCall reads a call's start, and whether it has ended, from the
// record.
func findToolCall(ctx context.Context, t *wfTx, instanceID, nodeID string, attempt int, callID string) (map[string]any, bool, error) {
	rows, err := t.query(ctx, `SELECT kind, data FROM workflow_observations WHERE instance_id = ? AND node_id = ? AND attempt = ? AND kind IN (?, ?) ORDER BY seq`,
		instanceID, nodeID, attempt, WorkflowObsToolStarted, WorkflowObsToolEnded)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var started map[string]any
	ended := false
	for rows.Next() {
		var kind, text string
		if err := rows.Scan(&kind, &text); err != nil {
			return nil, false, err
		}
		data, err := unmarshalMap(text)
		if err != nil {
			return nil, false, err
		}
		if id, _ := data["call_id"].(string); id != callID {
			continue
		}
		if kind == WorkflowObsToolStarted {
			started = data
		} else {
			ended = true
		}
	}
	return started, ended, rows.Err()
}

// --- The execution-graph mirror -------------------------------------------

func workflowStepKind(kind string) string {
	switch kind {
	case WorkflowReasoning:
		return StepKindLLMCall
	case WorkflowExecution:
		return StepKindToolCall
	case WorkflowDecision:
		return StepKindDecisionPoint
	case WorkflowValidation:
		return StepKindValidation
	}
	return StepKindStep
}

// mirrorWorkflowQuietly brings the execution graph up to the record. A
// failure leaves the mirror where it stopped, for the next call to resume;
// MirrorWorkflow, called on its own, reports it.
func (db *DB) mirrorWorkflowQuietly(ctx context.Context, instanceID string) {
	_ = db.MirrorWorkflow(ctx, instanceID)
}

// MirrorWorkflow brings an instance's run in the execution graph up to its
// record, and reports why it cannot when it cannot.
func (db *DB) MirrorWorkflow(ctx context.Context, instanceID string) error {
	if err := db.ensureWorkflowSchema(ctx); err != nil {
		return err
	}
	db.workflow.mirror.Lock()
	defer db.workflow.mirror.Unlock()
	var runID, defID string
	var from int64
	if err := db.queryRow(ctx, `SELECT run_id, definition_id, mirrored_seq FROM workflow_instances WHERE id = ?`, instanceID).Scan(&runID, &defID, &from); err != nil {
		return fmt.Errorf("cortexdb: mirror workflow %s: %w", instanceID, err)
	}
	for {
		page, err := db.ListWorkflowObservations(ctx, WorkflowObservationsRequest{InstanceID: instanceID, After: from, Limit: 500})
		if err != nil {
			return err
		}
		for _, o := range page.Observations {
			if err := db.mirrorObservation(ctx, runID, defID, instanceID, o); err != nil {
				_, _ = db.exec(ctx, `UPDATE workflow_instances SET mirrored_seq = ? WHERE id = ? AND mirrored_seq < ?`, from, instanceID, from)
				return fmt.Errorf("cortexdb: mirror workflow %s at seq %d (%s): %w", instanceID, o.Seq, o.Kind, err)
			}
			from = o.Seq
		}
		if _, err := db.exec(ctx, `UPDATE workflow_instances SET mirrored_seq = ? WHERE id = ? AND mirrored_seq < ?`, from, instanceID, from); err != nil {
			return err
		}
		if page.Next == 0 {
			return nil
		}
	}
}

func (db *DB) mirrorObservation(ctx context.Context, runID, defID, instanceID string, o WorkflowObservation) error {
	nodeStep := fmt.Sprintf("%s/%s/%d", runID, o.NodeID, o.Attempt)
	jsonText := func(v any) string {
		if v == nil {
			return ""
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	switch o.Kind {
	case WorkflowObsInstanceStarted:
		if db.graphNodeExists(ctx, runID) {
			return nil
		}
		policy, _ := o.Data["policy"].(string)
		workflow, _ := o.Data["workflow"].(string)
		_, err := db.StartRun(ctx, RunStart{ID: runID, Task: "workflow " + workflow, Agent: "cortexdb-workflow",
			Attributes: map[string]any{"workflow_instance": instanceID, "workflow": workflow, "workflow_policy": policy}})
		return err
	case WorkflowObsNodeClaimed:
		if db.graphNodeExists(ctx, nodeStep) {
			return nil
		}
		kind, _ := o.Data["kind"].(string)
		name, _ := o.Data["name"].(string)
		var parents []string
		if after, ok := o.Data["after_steps"].([]any); ok {
			for _, p := range after {
				if s, ok := p.(string); ok && db.graphNodeExists(ctx, s) {
					parents = append(parents, s)
				}
			}
		}
		_, err := db.BeginStep(ctx, StepStart{RunID: runID, ID: nodeStep, Kind: workflowStepKind(kind), Name: firstNonEmpty(name, o.NodeID),
			Parents: parents, Attributes: map[string]any{"workflow_instance": instanceID, "workflow_node": o.NodeID,
				"workflow_attempt": o.Attempt, "workflow_node_kind": kind}})
		return err
	case WorkflowObsInputResolved:
		if in, ok := o.Data["input"]; ok && db.stepRunning(ctx, nodeStep) {
			node, err := db.graph.GetNode(ctx, nodeStep)
			if err != nil {
				return err
			}
			node.Properties[execPropInput] = jsonText(in)
			node.ValidFrom = time.Time{}
			return db.graph.UpsertNode(ctx, node)
		}
		return nil
	case WorkflowObsNodeReported, WorkflowObsLeaseExpired:
		if !db.stepRunning(ctx, nodeStep) {
			return nil
		}
		end := StepEnd{Status: ExecutionDone}
		if o.Kind == WorkflowObsLeaseExpired {
			end.Status, end.Error = ExecutionFailed, "the lease lapsed"
		} else {
			if st, _ := o.Data["status"].(string); st == WorkflowFailed {
				end.Status = ExecutionFailed
			}
			end.Output = jsonText(o.Data["output"])
			end.Error = firstNonEmpty(stringOf(o.Data["refused"]), stringOf(o.Data["error"]))
			if v, ok := o.Data["tokens"].(float64); ok {
				end.Tokens = int64(v)
			}
			if v, ok := o.Data["cost_usd"].(float64); ok {
				end.CostUSD = v
			}
			if v, ok := o.Data["confidence"].(float64); ok {
				end.Confidence = &v
			}
			if m := stringOf(o.Data["model_id"]); m != "" {
				end.ModelID = m
			}
			if v, ok := o.Data["escalations"].(float64); ok {
				end.Escalations = int(v)
			}
			if rawGov, ok := o.Data["governance"].(map[string]any); ok {
				gov := &StepGovernance{
					AccessRole:      stringOf(rawGov["access_role"]),
					DataSources:     propStringSlice(rawGov, "data_sources"),
					RetentionPolicy: stringOf(rawGov["retention_policy"]),
				}
				gov.PIIAccessed, _ = rawGov["pii_accessed"].(bool)
				gov.HumanReviewRequired, _ = rawGov["human_review_required"].(bool)
				end.Governance = gov
			}
			attrs := map[string]any{}
			if b := stringOf(o.Data["branch"]); b != "" {
				attrs["workflow_branch"] = b
			}
			if p, ok := o.Data["passed"].(bool); ok {
				attrs["workflow_passed"] = p
			}
			if len(attrs) > 0 {
				end.Attributes = attrs
			}
		}
		_, err := db.EndStep(ctx, nodeStep, end)
		return err
	case WorkflowObsToolStarted:
		callStep := nodeStep + "/call-" + stringOf(o.Data["call_id"])
		if db.graphNodeExists(ctx, callStep) || !db.graphNodeExists(ctx, nodeStep) {
			return nil
		}
		kind := StepKindToolCall
		if stringOf(o.Data["kind"]) == WorkflowToolModel {
			kind = StepKindLLMCall
		}
		_, err := db.BeginStep(ctx, StepStart{RunID: runID, ID: callStep, Kind: kind, Name: stringOf(o.Data["tool"]), Parents: []string{nodeStep},
			Input: jsonText(o.Data["args"]), Attributes: map[string]any{"workflow_instance": instanceID, "workflow_node": o.NodeID,
				"workflow_tool_effect": stringOf(o.Data["effect"])}})
		return err
	case WorkflowObsToolEnded:
		callStep := nodeStep + "/call-" + stringOf(o.Data["call_id"])
		if !db.stepRunning(ctx, callStep) {
			return nil
		}
		end := StepEnd{Status: ExecutionDone, Output: jsonText(o.Data["result"]), Error: stringOf(o.Data["error"])}
		if end.Error != "" {
			end.Status = ExecutionFailed
		}
		if v, ok := o.Data["duration_ms"].(float64); ok {
			end.LatencyMS = int64(v)
		}
		if v, ok := o.Data["tokens"].(float64); ok {
			end.Tokens = int64(v)
		}
		if v, ok := o.Data["cost_usd"].(float64); ok {
			end.CostUSD = v
		}
		_, err := db.EndStep(ctx, callStep, end)
		return err
	case WorkflowObsMemoryRead, WorkflowObsMemoryWrite:
		parent := nodeStep
		if !db.graphNodeExists(ctx, parent) || !db.runRunning(ctx, runID) {
			return nil
		}
		kind, verb := StepKindRetrieval, "read"
		if o.Kind == WorkflowObsMemoryWrite {
			kind, verb = StepKindToolCall, "write"
		}
		id := fmt.Sprintf("%s/memory-%s-%d-%d", nodeStep, verb, o.Seq, int(numberOf(o.Data["index"])))
		if db.graphNodeExists(ctx, id) {
			return nil
		}
		end := StepEnd{Status: ExecutionDone, Error: stringOf(o.Data["error"])}
		if end.Error != "" {
			end.Status = ExecutionFailed
		}
		_, err := db.RecordStep(ctx, StepStart{RunID: runID, ID: id, Kind: kind, Name: "memory " + verb + " " + stringOf(o.Data["op"]),
			Parents: []string{parent}, Input: jsonText(o.Data["args"]), Attributes: map[string]any{"workflow_instance": instanceID, "workflow_node": o.NodeID}}, end)
		return err
	case WorkflowObsInstanceFinished:
		if !db.runRunning(ctx, runID) {
			return nil
		}
		status := ExecutionDone
		switch stringOf(o.Data["status"]) {
		case WorkflowInstanceFailed:
			status = ExecutionFailed
		case WorkflowInstanceCancelled:
			status = "cancelled"
		}
		_, err := db.FinishRun(ctx, runID, RunEnd{Status: status, Outcome: stringOf(o.Data["error"])})
		return err
	}
	return nil
}

func (db *DB) graphNodeExists(ctx context.Context, id string) bool {
	_, err := db.graph.GetNode(ctx, id)
	return err == nil
}

func (db *DB) stepRunning(ctx context.Context, id string) bool {
	node, err := db.graph.GetNode(ctx, id)
	if err != nil {
		return false
	}
	s, _ := node.Properties[execPropStatus].(string)
	return s == ExecutionRunning
}

func (db *DB) runRunning(ctx context.Context, id string) bool { return db.stepRunning(ctx, id) }

func stringOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func numberOf(v any) float64 {
	f, _ := v.(float64)
	return f
}
