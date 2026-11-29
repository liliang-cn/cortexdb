package cortexdb

import (
	"strings"
	"testing"
)

// engineState builds an instance in memory: the engine needs no database.
func engineState(t *testing.T, p WorkflowPolicy, nodes ...WorkflowNode) *wfState {
	t.Helper()
	p, err := normalizeWorkflowPolicy(p)
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	order, err := workflowTopoOrder(nodes)
	if err != nil {
		t.Fatalf("order: %v", err)
	}
	ws := make([]*wfNode, len(nodes))
	for i, idx := range order {
		ws[i] = &wfNode{spec: nodes[idx], ord: i, state: WorkflowPending, passed: -1}
	}
	s := newWFState(&wfInstance{id: "i", policy: p, status: WorkflowInstanceRunning, runID: "run"}, ws)
	s.advance(0)
	return s
}

func states(s *wfState) string {
	parts := make([]string, len(s.nodes))
	for i, n := range s.nodes {
		parts[i] = n.spec.ID + "=" + n.state
	}
	return strings.Join(parts, " ")
}

func pickIDs(s *wfState, want int, now int64) []string {
	nodes, _ := s.pick(want, now)
	ids := make([]string, len(nodes))
	for i, n := range nodes {
		ids[i] = n.spec.ID
		s.lease(n, "w", "tok-"+n.spec.ID, now)
	}
	return ids
}

func done(s *wfState, id string, now int64) {
	s.succeed(s.byID[id], WorkflowReportRequest{}, false, now)
	s.advance(now)
}

func TestEngineSequentialRunsOneAtATime(t *testing.T) {
	s := engineState(t, WorkflowPolicy{Mode: WorkflowSequential},
		WorkflowNode{ID: "a", Kind: WorkflowReasoning}, WorkflowNode{ID: "b", Kind: WorkflowReasoning})
	if got := pickIDs(s, 5, 1); strings.Join(got, ",") != "a" {
		t.Fatalf("sequential first pick: %v", got)
	}
	if got := pickIDs(s, 5, 1); len(got) != 0 {
		t.Fatalf("sequential while a runs: %v", got)
	}
	done(s, "a", 2)
	if got := pickIDs(s, 5, 2); strings.Join(got, ",") != "b" {
		t.Fatalf("after a: %v", got)
	}
}

func TestEngineCapsAndPriority(t *testing.T) {
	s := engineState(t, WorkflowPolicy{Mode: WorkflowParallel, MaxConcurrency: 3, Order: "priority",
		KindConcurrency: map[string]int{WorkflowExecution: 1}},
		WorkflowNode{ID: "e1", Kind: WorkflowExecution, Tools: []string{"t@1"}},
		WorkflowNode{ID: "e2", Kind: WorkflowExecution, Tools: []string{"t@1"}, Priority: 5},
		WorkflowNode{ID: "r1", Kind: WorkflowReasoning},
		WorkflowNode{ID: "r2", Kind: WorkflowReasoning},
		WorkflowNode{ID: "r3", Kind: WorkflowReasoning, Priority: 1})
	got := pickIDs(s, 10, 1)
	// e2 first by priority, then r3; e1 is held by the execution cap; the
	// overall cap of three leaves room for one of r1, r2 in declared order.
	if strings.Join(got, ",") != "e2,r3,r1" {
		t.Fatalf("pick: %v", got)
	}
	_, why := s.pick(10, 1)
	if !strings.Contains(why, "3 running") {
		t.Fatalf("why: %q", why)
	}
}

func TestEngineRetryBackoffAndLeaseExpiry(t *testing.T) {
	s := engineState(t, WorkflowPolicy{Mode: WorkflowParallel, MaxAttempts: 3, BackoffMS: 100, LeaseMS: 50},
		WorkflowNode{ID: "a", Kind: WorkflowReasoning})
	pickIDs(s, 1, 0)
	s.fail(s.byID["a"], "boom", 10)
	if n := s.byID["a"]; n.state != WorkflowReady || n.readyAt != 110 {
		t.Fatalf("after attempt 1: %s ready at %d", n.state, n.readyAt)
	}
	if got := pickIDs(s, 1, 50); len(got) != 0 {
		t.Fatalf("during backoff: %v", got)
	}
	if got := pickIDs(s, 1, 110); len(got) != 1 {
		t.Fatal("after backoff: want a")
	}
	// The worker goes quiet: the lease lapses at 160, a failed attempt.
	s.advance(161)
	if n := s.byID["a"]; n.state != WorkflowReady || n.readyAt != 161+200 {
		t.Fatalf("after the lease lapsed: %s ready at %d (backoff doubles)", n.state, n.readyAt)
	}
	pickIDs(s, 1, 400)
	s.fail(s.byID["a"], "boom", 410)
	if s.byID["a"].state != WorkflowFailed || s.inst.status != WorkflowInstanceFailed {
		t.Fatalf("out of attempts: %s, instance %s", s.byID["a"].state, s.inst.status)
	}
}

func TestEngineSkipDownstream(t *testing.T) {
	s := engineState(t, WorkflowPolicy{Mode: WorkflowParallel, OnFailure: WorkflowSkipDownstream},
		WorkflowNode{ID: "a", Kind: WorkflowReasoning},
		WorkflowNode{ID: "b", Kind: WorkflowReasoning},
		WorkflowNode{ID: "a2", Kind: WorkflowReasoning, After: []string{"a"}},
		WorkflowNode{ID: "a3", Kind: WorkflowReasoning, After: []string{"a2"}})
	pickIDs(s, 5, 1)
	s.fail(s.byID["a"], "boom", 2)
	s.advance(2)
	if got := states(s); got != "a=failed b=running a2=skipped a3=skipped" {
		t.Fatalf("states: %s", got)
	}
	if s.inst.status != WorkflowInstanceRunning {
		t.Fatal("skip_downstream lets b finish")
	}
	done(s, "b", 3)
	if s.inst.status != WorkflowInstanceFailed || !strings.Contains(s.inst.errText, "a") {
		t.Fatalf("with a node failed the instance fails at the end: %s %q", s.inst.status, s.inst.errText)
	}
}

func TestEngineDecisionSkipsCascadeAndJoins(t *testing.T) {
	s := engineState(t, WorkflowPolicy{Mode: WorkflowParallel},
		WorkflowNode{ID: "d", Kind: WorkflowDecision, Branches: map[string][]string{"x": {"x1"}, "y": {"y1"}}},
		WorkflowNode{ID: "x1", Kind: WorkflowReasoning, After: []string{"d"}},
		WorkflowNode{ID: "x2", Kind: WorkflowReasoning, After: []string{"x1"}},
		WorkflowNode{ID: "y1", Kind: WorkflowReasoning, After: []string{"d"}},
		WorkflowNode{ID: "join", Kind: WorkflowReasoning, After: []string{"x2", "y1"}})
	pickIDs(s, 1, 1)
	s.succeed(s.byID["d"], WorkflowReportRequest{Branch: "y"}, false, 2)
	s.advance(2)
	if got := states(s); got != "d=done x1=skipped x2=skipped y1=ready join=pending" {
		t.Fatalf("states: %s", got)
	}
	pickIDs(s, 1, 3)
	done(s, "y1", 4)
	if s.byID["join"].state != WorkflowReady {
		t.Fatalf("join: %s %q", s.byID["join"].state, s.byID["join"].waiting)
	}
}

func TestEngineValidationRework(t *testing.T) {
	s := engineState(t, WorkflowPolicy{Mode: WorkflowSequential, OnValidationFail: WorkflowRework, MaxRework: 1},
		WorkflowNode{ID: "draft", Kind: WorkflowReasoning},
		WorkflowNode{ID: "polish", Kind: WorkflowReasoning, After: []string{"draft"}},
		WorkflowNode{ID: "check", Kind: WorkflowValidation, After: []string{"polish"}, Validates: []string{"polish"}, RedoFrom: "draft"},
		WorkflowNode{ID: "ship", Kind: WorkflowExecution, After: []string{"check"}, Tools: []string{"t@1"}})
	for _, id := range []string{"draft", "polish", "check"} {
		if got := pickIDs(s, 1, 1); got[0] != id {
			t.Fatalf("want %s, got %v", id, got)
		}
		if id != "check" {
			done(s, id, 2)
		}
	}
	s.validationFailed(s.byID["check"], "too long", 3)
	s.advance(3)
	if got := states(s); got != "draft=ready polish=pending check=pending ship=pending" {
		t.Fatalf("after rework: %s", got)
	}
	if fb := s.byID["draft"].rework; fb["reason"] != "too long" || fb["validation"] != "check" {
		t.Fatalf("draft is not told why: %v", fb)
	}
	pickIDs(s, 1, 4)
	if n := s.byID["draft"]; n.attempts != 2 || n.attempts-n.base != 1 {
		t.Fatalf("a reworked node's attempt numbers go on (%d), its retries start again (%d)", n.attempts, n.attempts-n.base)
	}
	done(s, "draft", 5)
	for _, id := range []string{"polish", "check"} {
		pickIDs(s, 1, 4)
		if id != "check" {
			done(s, id, 5)
		}
	}
	s.validationFailed(s.byID["check"], "still too long", 6)
	if s.inst.status != WorkflowInstanceFailed || s.byID["ship"].state != WorkflowCancelled {
		t.Fatalf("after the last rework: instance %s, ship %s", s.inst.status, s.byID["ship"].state)
	}
}

func TestEngineCompletes(t *testing.T) {
	s := engineState(t, WorkflowPolicy{Mode: WorkflowParallel}, WorkflowNode{ID: "a", Kind: WorkflowReasoning})
	pickIDs(s, 1, 1)
	s.succeed(s.byID["a"], WorkflowReportRequest{}, true, 2)
	s.advance(2)
	if s.byID["a"].state != WorkflowCommitting || s.inst.status != WorkflowInstanceRunning {
		t.Fatal("a node with writes to apply is not done yet")
	}
	s.committed(s.byID["a"], 3)
	s.advance(3)
	if s.inst.status != WorkflowInstanceCompleted {
		t.Fatalf("instance %s", s.inst.status)
	}
}
