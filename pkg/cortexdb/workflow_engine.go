package cortexdb

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// The engine: how an instance advances under its policy. Everything here is
// a function of the instance's state and the time, with no database and no
// I/O, so each rule is tested on its own (workflow_engine_test.go). The
// instance layer (workflow_instance.go) loads the state in a transaction,
// runs one of these, and writes back what changed with the events it made.

type wfNode struct {
	spec     WorkflowNode
	ord      int
	state    string
	attempts int
	reworks  int
	// base is the attempt the current round of retries started after: a
	// rework starts a new round, and attempt numbers never repeat, so each
	// attempt keeps its own step and its own writes.
	base       int
	waiting    string
	input      map[string]any
	output     map[string]any
	errText    string
	branch     string
	passed     int // -1 no verdict, 0 failed, 1 passed
	lease      string
	worker     string
	leaseUntil int64
	readyAt    int64
	addedIn    int
	started    int64
	ended      int64
	stepID     string
	// rework is why the work came back to this node, from the validation
	// that sent it.
	rework map[string]any

	dirty, fresh bool
}

type wfInstance struct {
	id         string
	defID      string
	defVersion int
	policy     WorkflowPolicy
	status     string
	revision   int
	input      map[string]any
	errText    string
	runID      string
	created    int64
	updated    int64
	dirty      bool
}

type wfEvent struct {
	kind    string
	node    string
	attempt int
	data    map[string]any
}

type wfState struct {
	inst   *wfInstance
	nodes  []*wfNode // in run order
	byID   map[string]*wfNode
	events []wfEvent
	anc    map[string]map[string]bool
}

func newWFState(inst *wfInstance, nodes []*wfNode) *wfState {
	s := &wfState{inst: inst, nodes: nodes}
	s.index()
	return s
}

// index rebuilds the lookups after the node list changes. Cancelled nodes
// are not part of the graph any more: no live node depends on them.
func (s *wfState) index() {
	sort.SliceStable(s.nodes, func(i, j int) bool { return s.nodes[i].ord < s.nodes[j].ord })
	s.byID = make(map[string]*wfNode, len(s.nodes))
	live := []WorkflowNode{}
	for _, n := range s.nodes {
		s.byID[n.spec.ID] = n
		if n.state != WorkflowCancelled {
			live = append(live, n.spec)
		}
	}
	s.anc = workflowAncestors(live)
}

func (s *wfState) emit(kind, node string, attempt int, data map[string]any) {
	s.events = append(s.events, wfEvent{kind: kind, node: node, attempt: attempt, data: data})
}

func (s *wfState) set(n *wfNode, state, waiting string, now int64) {
	if n.state == state && n.waiting == waiting {
		return
	}
	from := n.state
	n.state, n.waiting, n.dirty = state, waiting, true
	if wfTerminal(state) && n.ended == 0 {
		n.ended = now
	}
	if from != state {
		data := map[string]any{"from": from, "to": state}
		if waiting != "" {
			data["why"] = waiting
		}
		s.emit(WorkflowObsTransition, n.spec.ID, n.attempts, data)
	}
}

func wfTerminal(state string) bool {
	switch state {
	case WorkflowDone, WorkflowFailed, WorkflowSkipped, WorkflowCancelled:
		return true
	}
	return false
}

func (s *wfState) maxAttempts(kind string) int {
	if n := s.inst.policy.KindAttempts[kind]; n > 0 {
		return n
	}
	return max(s.inst.policy.MaxAttempts, 1)
}

// --- Advancing -------------------------------------------------------------

// advance expires leases, settles every pending node, and ends the instance
// when nothing is left to run. It returns the nodes that became ready.
func (s *wfState) advance(now int64) []string {
	if s.inst.status != WorkflowInstanceRunning {
		return nil
	}
	s.expireLeases(now)
	var ready []string
	for changed := true; changed && s.inst.status == WorkflowInstanceRunning; {
		changed = false
		for _, n := range s.nodes {
			if n.state != WorkflowPending {
				continue
			}
			state, why := s.settle(n)
			if state == WorkflowPending && why == n.waiting {
				continue
			}
			if state != WorkflowPending {
				changed = true
			}
			s.set(n, state, why, now)
			if state == WorkflowReady {
				ready = append(ready, n.spec.ID)
			}
		}
	}
	s.finishIfDone(now)
	return ready
}

// settle says what a pending node should be now, and why.
func (s *wfState) settle(n *wfNode) (string, string) {
	var waitingOn []string
	done := 0
	for _, p := range n.spec.After {
		pn := s.byID[p]
		switch pn.state {
		case WorkflowDone:
			done++
			if pn.spec.Kind == WorkflowDecision {
				for branch, starts := range pn.spec.Branches {
					if branch != pn.branch && slices.Contains(starts, n.spec.ID) {
						return WorkflowSkipped, fmt.Sprintf("decision %s took %s, not %s", p, pn.branch, branch)
					}
				}
			}
		case WorkflowSkipped, WorkflowCancelled:
		case WorkflowFailed:
			return WorkflowSkipped, fmt.Sprintf("%s, which it depends on, failed", p)
		default:
			waitingOn = append(waitingOn, p)
		}
	}
	if len(waitingOn) > 0 {
		return WorkflowPending, "after " + strings.Join(waitingOn, ", ")
	}
	if len(n.spec.After) > 0 && done == 0 {
		return WorkflowSkipped, "every node before it was skipped"
	}
	if gate := s.gate(n); gate != "" {
		return WorkflowPending, "until validation " + gate + " passes"
	}
	return WorkflowReady, ""
}

// gate names a validation the node must wait for: one that checks a node
// this one depends on, and that does not itself wait for this one.
func (s *wfState) gate(n *wfNode) string {
	mine := s.anc[n.spec.ID]
	for _, v := range s.nodes {
		if v.spec.Kind != WorkflowValidation || v == n || s.anc[v.spec.ID][n.spec.ID] {
			continue
		}
		if v.state == WorkflowSkipped || v.state == WorkflowCancelled || (v.state == WorkflowDone && (v.passed == 1 || s.inst.policy.OnReworkExhausted == WorkflowContinuePartial)) {
			continue
		}
		for _, checked := range v.spec.Validates {
			if mine[checked] {
				return v.spec.ID
			}
		}
	}
	return ""
}

// expireLeases takes back the nodes whose workers went quiet. A lease that
// lapses is an attempt that failed.
func (s *wfState) expireLeases(now int64) {
	for _, n := range s.nodes {
		if n.state == WorkflowRunning && n.leaseUntil > 0 && n.leaseUntil < now {
			s.emit(WorkflowObsLeaseExpired, n.spec.ID, n.attempts, map[string]any{"worker": n.worker})
			s.fail(n, fmt.Sprintf("the lease held by %s lapsed", n.worker), now)
		}
	}
}

// fail closes a failed attempt: back to ready after the backoff while
// attempts are left, failed for good after that, with what the policy says
// a failure does to the rest.
func (s *wfState) fail(n *wfNode, reason string, now int64) {
	n.errText, n.lease, n.worker, n.leaseUntil, n.dirty = reason, "", "", 0, true
	if round := n.attempts - n.base; round < s.maxAttempts(n.spec.Kind) {
		backoff := s.inst.policy.BackoffMS << max(round-1, 0)
		n.readyAt = now + backoff
		why := fmt.Sprintf("attempt %d failed: %s", n.attempts, reason)
		s.set(n, WorkflowReady, why, now)
		return
	}
	s.set(n, WorkflowFailed, reason, now)
	if s.inst.policy.OnFailure != WorkflowSkipDownstream {
		s.failInstance(fmt.Sprintf("%s failed: %s", n.spec.ID, reason), now)
	}
}

// failInstance ends the instance and cancels what had not finished.
func (s *wfState) failInstance(reason string, now int64) {
	if s.inst.status != WorkflowInstanceRunning {
		return
	}
	s.inst.status, s.inst.errText, s.inst.dirty = WorkflowInstanceFailed, reason, true
	for _, n := range s.nodes {
		if !wfTerminal(n.state) {
			n.lease, n.worker, n.leaseUntil = "", "", 0
			s.set(n, WorkflowCancelled, "the instance failed", now)
		}
	}
	s.emit(WorkflowObsInstanceFinished, "", 0, map[string]any{"status": WorkflowInstanceFailed, "error": reason})
}

// cancelInstance ends the instance on request.
func (s *wfState) cancelInstance(reason string, now int64) {
	if s.inst.status != WorkflowInstanceRunning {
		return
	}
	s.inst.status, s.inst.errText, s.inst.dirty = WorkflowInstanceCancelled, reason, true
	for _, n := range s.nodes {
		if !wfTerminal(n.state) {
			n.lease, n.worker, n.leaseUntil = "", "", 0
			s.set(n, WorkflowCancelled, "the instance was cancelled", now)
		}
	}
	s.emit(WorkflowObsInstanceFinished, "", 0, map[string]any{"status": WorkflowInstanceCancelled, "error": reason})
}

// finishIfDone ends an instance with nothing left to run: completed when no
// node failed, failed when one did (the skip_downstream policy only lets the
// rest finish first).
func (s *wfState) finishIfDone(now int64) {
	if s.inst.status != WorkflowInstanceRunning {
		return
	}
	var failed []string
	for _, n := range s.nodes {
		if !wfTerminal(n.state) {
			return
		}
		if n.state == WorkflowFailed {
			failed = append(failed, n.spec.ID)
		}
	}
	s.inst.dirty = true
	if len(failed) > 0 {
		s.inst.status = WorkflowInstanceFailed
		s.inst.errText = "failed: " + strings.Join(failed, ", ")
	} else {
		s.inst.status = WorkflowInstanceCompleted
	}
	data := map[string]any{"status": s.inst.status}
	if s.inst.errText != "" {
		data["error"] = s.inst.errText
	}
	s.emit(WorkflowObsInstanceFinished, "", 0, data)
}

// --- Claiming --------------------------------------------------------------

// pick chooses the ready nodes to hand out now, at most want, under the
// policy's mode, order and caps. The second result says why there are not
// more.
func (s *wfState) pick(want int, now int64) ([]*wfNode, string) {
	if s.inst.status != WorkflowInstanceRunning {
		return nil, "the instance is " + s.inst.status
	}
	p := s.inst.policy
	limit := p.MaxConcurrency
	if p.Mode == WorkflowSequential {
		limit = 1
	}
	running := 0
	byKind := map[string]int{}
	var candidates []*wfNode
	var backoff *wfNode
	for _, n := range s.nodes {
		switch n.state {
		case WorkflowRunning, WorkflowCommitting:
			running++
			byKind[n.spec.Kind]++
		case WorkflowReady:
			if n.readyAt > now {
				if backoff == nil || n.readyAt < backoff.readyAt {
					backoff = n
				}
				continue
			}
			candidates = append(candidates, n)
		}
	}
	if p.Order == "priority" {
		sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].spec.Priority > candidates[j].spec.Priority })
	}
	var out []*wfNode
	why := ""
	for _, n := range candidates {
		if len(out) >= want {
			why = "the claim asked for no more"
			break
		}
		if limit > 0 && running >= limit {
			why = fmt.Sprintf("%d running, the most the policy allows", running)
			break
		}
		if c, capped := p.KindConcurrency[n.spec.Kind]; capped && c > 0 && byKind[n.spec.Kind] >= c {
			why = fmt.Sprintf("%d %s nodes running, the most the policy allows", byKind[n.spec.Kind], n.spec.Kind)
			continue
		}
		out = append(out, n)
		running++
		byKind[n.spec.Kind]++
	}
	if len(out) == 0 && why == "" {
		switch {
		case backoff != nil:
			why = fmt.Sprintf("%s is ready again in %d ms", backoff.spec.ID, backoff.readyAt-now)
		case running > 0:
			why = fmt.Sprintf("%d running, nothing else ready", running)
		default:
			why = s.pendingWords()
		}
	}
	return out, why
}

func (s *wfState) pendingWords() string {
	var parts []string
	for _, n := range s.nodes {
		if n.state == WorkflowPending {
			parts = append(parts, n.spec.ID+" waits "+n.waiting)
		}
	}
	if len(parts) == 0 {
		return "nothing is ready"
	}
	return strings.Join(parts, "; ")
}

// lease hands a node to a worker, with its input bound from upstream.
func (s *wfState) lease(n *wfNode, worker, token string, now int64) {
	n.attempts++
	n.lease, n.worker = token, worker
	n.leaseUntil = now + s.inst.policy.LeaseMS
	n.started, n.ended, n.readyAt = now, 0, 0
	n.output, n.branch, n.passed = nil, "", -1
	n.input = s.bindInput(n)
	n.dirty = true
	s.set(n, WorkflowRunning, "", now)
	s.emit(WorkflowObsNodeClaimed, n.spec.ID, n.attempts, map[string]any{"worker": worker, "lease_until_ms": n.leaseUntil})
}

// bindInput fills a node's input from its bindings and constants. A binding
// whose source did not run (a branch not taken) is left out: the input
// contract says whether that is allowed.
func (s *wfState) bindInput(n *wfNode) map[string]any {
	in := map[string]any{}
	for k, v := range n.spec.Const {
		in[k] = v
	}
	for prop, src := range n.spec.Bind {
		if v, ok := s.bindingValue(src); ok {
			in[prop] = v
		}
	}
	if n.spec.Kind == WorkflowValidation {
		validated := map[string]any{}
		for _, v := range n.spec.Validates {
			if vn := s.byID[v]; vn != nil && vn.state == WorkflowDone {
				validated[v] = vn.output
			}
		}
		in["validated"] = validated
	}
	return in
}

func (s *wfState) bindingValue(src string) (any, bool) {
	parts := strings.Split(src, ".")
	var root map[string]any
	var rest []string
	if parts[0] == "input" {
		root, rest = s.inst.input, parts[1:]
	} else {
		from := s.byID[parts[0]]
		if from == nil || from.state != WorkflowDone {
			return nil, false
		}
		root, rest = from.output, parts[2:]
	}
	if len(rest) == 0 {
		if root == nil {
			return nil, false
		}
		return root, true
	}
	v, err := lookupWorkflowPath(root, strings.Join(rest, "."))
	return v, err == nil
}

// --- Reporting -------------------------------------------------------------

// succeed closes an attempt that met its contract. With memory writes still
// to apply the node is committing; downstream waits for done.
func (s *wfState) succeed(n *wfNode, req WorkflowReportRequest, writes bool, now int64) {
	n.output, n.errText = req.Output, ""
	n.lease, n.worker, n.leaseUntil, n.dirty = "", "", 0, true
	if n.spec.Kind == WorkflowDecision {
		n.branch = req.Branch
	}
	if req.Passed != nil {
		n.passed = 0
		if *req.Passed {
			n.passed = 1
		}
	}
	if writes {
		s.set(n, WorkflowCommitting, "", now)
		return
	}
	s.set(n, WorkflowDone, "", now)
}

// committed closes a node whose writes have all been applied.
func (s *wfState) committed(n *wfNode, now int64) {
	if n.state == WorkflowCommitting {
		s.set(n, WorkflowDone, "", now)
	}
}

// validationFailed applies the policy to a validation that did not pass:
// rework sends the work back to redo_from while reworks are left, and every
// other case ends the instance.
func (s *wfState) validationFailed(v *wfNode, reason string, now int64) {
	p := s.inst.policy
	if p.OnValidationFail != WorkflowRework || v.reworks >= p.MaxRework {
		why := "validation did not pass"
		if reason != "" {
			why += ": " + reason
		}
		if p.OnValidationFail == WorkflowRework {
			why += fmt.Sprintf(" (after %d reworks)", v.reworks)
		}
		if p.OnReworkExhausted == WorkflowContinuePartial {
			v.passed = 0
			v.errText = why
			v.lease, v.worker, v.leaseUntil = "", "", 0
			v.ended = now
			s.emit(WorkflowObsTransition, v.spec.ID, v.attempts, map[string]any{"rework_exhausted": WorkflowContinuePartial, "reason": why})
			s.set(v, WorkflowDone, why, now)
			return
		}
		v.errText = why
		s.set(v, WorkflowFailed, why, now)
		s.failInstance(fmt.Sprintf("%s: %s", v.spec.ID, why), now)
		return
	}
	from := firstNonEmpty(v.spec.RedoFrom, v.spec.Validates[0])
	v.reworks++
	reset := map[string]bool{from: true}
	for _, n := range s.nodes {
		if n.spec.ID != from && s.anc[n.spec.ID][from] && n.state != WorkflowCancelled {
			reset[n.spec.ID] = true
		}
	}
	feedback := map[string]any{"validation": v.spec.ID, "rework": v.reworks}
	if reason != "" {
		feedback["reason"] = reason
	}
	s.emit(WorkflowObsTransition, v.spec.ID, v.attempts, map[string]any{"rework_from": from, "rework": v.reworks, "reason": reason})
	for _, n := range s.nodes {
		if !reset[n.spec.ID] {
			continue
		}
		n.base, n.output, n.branch, n.passed, n.errText = n.attempts, nil, "", -1, ""
		n.lease, n.worker, n.leaseUntil, n.readyAt, n.ended, n.dirty = "", "", 0, 0, 0, true
		why := fmt.Sprintf("reworked after %s did not pass", v.spec.ID)
		s.set(n, WorkflowPending, why, now)
	}
	// The node the work goes back to hears why.
	s.byID[from].rework = feedback
}
