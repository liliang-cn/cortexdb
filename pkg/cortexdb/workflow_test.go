package cortexdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func forWorkflowBackends(t *testing.T, fn func(t *testing.T, db *DB)) {
	for _, b := range decisionBackends(t) {
		t.Run(b.name, func(t *testing.T) { fn(t, b.open(t)) })
	}
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		r := make([]any, len(required))
		for i, v := range required {
			r[i] = v
		}
		s["required"] = r
	}
	return s
}

func typ(t string) map[string]any { return map[string]any{"type": t} }

func registerWorkflowTestTools(t *testing.T, db *DB) {
	t.Helper()
	ctx := context.Background()
	for _, tool := range []WorkflowTool{
		{Name: "llm.plan", Kind: WorkflowToolModel, InputSchema: obj(map[string]any{"prompt": typ("string")}, "prompt"),
			OutputSchema: obj(map[string]any{"text": typ("string")}, "text")},
		{Name: "http.fetch", Kind: WorkflowToolAPI, InputSchema: obj(map[string]any{"url": typ("string")}, "url"),
			OutputSchema: obj(map[string]any{"status": typ("integer"), "body": typ("string")}, "status")},
		{Name: "memory_save", Kind: WorkflowToolGraphWrite, InputSchema: obj(map[string]any{"content": typ("string")}, "content")},
	} {
		if _, err := db.RegisterWorkflowTool(ctx, tool); err != nil {
			t.Fatalf("register %s: %v", tool.Name, err)
		}
	}
}

// researchWorkflow: plan → fetch → check (validates fetch) → decide →
// publish | drop → wrap (joins the branches); side runs after fetch and
// waits for check like everything below fetch does.
func researchWorkflow(policy string) WorkflowDefinition {
	return WorkflowDefinition{
		ID: "research", Policy: policy,
		InputSchema: obj(map[string]any{"topic": typ("string")}, "topic"),
		Nodes: []WorkflowNode{
			{ID: "plan", Kind: WorkflowReasoning, Tools: []string{"llm.plan"},
				InputSchema:  obj(map[string]any{"topic": typ("string")}, "topic"),
				Bind:         map[string]string{"topic": "input.topic"},
				OutputSchema: obj(map[string]any{"urls": map[string]any{"type": "array", "items": typ("string")}}, "urls")},
			{ID: "fetch", Kind: WorkflowExecution, After: []string{"plan"}, Tools: []string{"http.fetch"},
				InputSchema:  obj(map[string]any{"urls": map[string]any{"type": "array"}}, "urls"),
				Bind:         map[string]string{"urls": "plan.output.urls"},
				OutputSchema: obj(map[string]any{"summary": typ("string")}, "summary"),
				Memory: WorkflowMemory{Writes: []WorkflowMemoryOp{{Op: "memory", Args: map[string]any{
					"content": "fetched for {{input.urls.0}}: {{output.summary}}", "scope": "global"}}}}},
			{ID: "side", Kind: WorkflowExecution, After: []string{"fetch"}, Tools: []string{"http.fetch"}},
			{ID: "check", Kind: WorkflowValidation, After: []string{"fetch"}, Validates: []string{"fetch"}},
			{ID: "decide", Kind: WorkflowDecision, After: []string{"check"},
				Branches: map[string][]string{"publish": {"publish"}, "drop": {"drop"}}},
			{ID: "publish", Kind: WorkflowExecution, After: []string{"decide"}, Tools: []string{"memory_save"}},
			{ID: "drop", Kind: WorkflowExecution, After: []string{"decide"}, Tools: []string{"http.fetch"}},
			{ID: "wrap", Kind: WorkflowReasoning, After: []string{"publish", "drop"}},
		},
	}
}

func claimOne(t *testing.T, db *DB, instance string) WorkflowClaim {
	t.Helper()
	resp, err := db.ClaimWorkflowNodes(context.Background(), WorkflowClaimRequest{InstanceID: instance, Worker: "w1"})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(resp.Claims) != 1 {
		t.Fatalf("claim: got %d claims (%s)", len(resp.Claims), resp.Waiting)
	}
	return resp.Claims[0]
}

func report(t *testing.T, db *DB, c WorkflowClaim, req WorkflowReportRequest) WorkflowReportResponse {
	t.Helper()
	req.InstanceID, req.NodeID, req.Lease = c.InstanceID, c.NodeID, c.Lease
	resp, err := db.ReportWorkflowNode(context.Background(), req)
	if err != nil {
		t.Fatalf("report %s: %v", c.NodeID, err)
	}
	return resp
}

func nodeState(t *testing.T, db *DB, instance, node string) WorkflowNodeState {
	t.Helper()
	inst, err := db.GetWorkflowInstance(context.Background(), instance)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	for _, n := range inst.Nodes {
		if n.ID == node {
			return n
		}
	}
	t.Fatalf("node %s not in instance", node)
	return WorkflowNodeState{}
}

func TestWorkflowEndToEnd(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		registerWorkflowTestTools(t, db)
		def, err := db.SaveWorkflowDefinition(ctx, researchWorkflow(WorkflowSequential))
		if err != nil {
			t.Fatalf("save: %v", err)
		}
		if def.Version != 1 || def.Nodes[0].Tools[0] != "llm.plan@1" {
			t.Fatalf("saved %d %v", def.Version, def.Nodes[0].Tools)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "research", ID: "bad", Input: map[string]any{"topic": 7}}); err == nil {
			t.Fatal("input against its schema: want refused")
		}
		inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "research", ID: "r1", Input: map[string]any{"topic": "graphs"}})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if inst.Nodes[0].State != WorkflowReady || inst.Nodes[1].State != WorkflowPending {
			t.Fatalf("start states: %s %s", inst.Nodes[0].State, inst.Nodes[1].State)
		}

		// plan: input bound from the instance; its tool call goes through
		// the registry.
		c := claimOne(t, db, "r1")
		if c.NodeID != "plan" || c.Input["topic"] != "graphs" || len(c.Tools) != 1 || c.Tools[0].Kind != WorkflowToolModel {
			t.Fatalf("plan claim: %+v", c)
		}
		if _, err := db.StartWorkflowToolCall(ctx, WorkflowToolCallStart{InstanceID: "r1", NodeID: "plan", Lease: c.Lease, Tool: "http.fetch", Args: map[string]any{"url": "x"}}); !errors.Is(err, ErrWorkflowRefused) {
			t.Fatalf("a tool the node does not name: %v", err)
		}
		if _, err := db.StartWorkflowToolCall(ctx, WorkflowToolCallStart{InstanceID: "r1", NodeID: "plan", Lease: c.Lease, Tool: "llm.plan", Args: map[string]any{}}); !errors.Is(err, ErrWorkflowRefused) {
			t.Fatalf("arguments against the schema: %v", err)
		}
		call, err := db.StartWorkflowToolCall(ctx, WorkflowToolCallStart{InstanceID: "r1", NodeID: "plan", Lease: c.Lease, Tool: "llm.plan", Args: map[string]any{"prompt": "plan graphs"}})
		if err != nil {
			t.Fatalf("tool start: %v", err)
		}
		if err := db.EndWorkflowToolCall(ctx, WorkflowToolCallEnd{InstanceID: "r1", NodeID: "plan", Lease: c.Lease, CallID: call.CallID, Result: map[string]any{"text": "ok"}, Tokens: 42}); err != nil {
			t.Fatalf("tool end: %v", err)
		}
		// Sequential: nothing else while plan runs.
		if resp, _ := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: "r1", Worker: "w2"}); len(resp.Claims) != 0 {
			t.Fatalf("sequential handed out %s", resp.Claims[0].NodeID)
		}
		// Output against the schema: refused, and the attempt is spent.
		if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{InstanceID: "r1", NodeID: "plan", Lease: c.Lease, Output: map[string]any{"urls": "nope"}}); !errors.Is(err, ErrWorkflowRefused) {
			t.Fatalf("bad output: %v", err)
		}
		got, _ := db.GetWorkflowInstance(ctx, "r1")
		if got.Status != WorkflowInstanceFailed {
			t.Fatalf("one attempt, bad output: instance %s", got.Status)
		}
	})
}

func TestWorkflowHappyPathWithGatesBranchesAndWrites(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		registerWorkflowTestTools(t, db)
		if _, err := db.SaveWorkflowPolicy(ctx, WorkflowPolicy{Name: "wide", Mode: WorkflowParallel, MaxAttempts: 2}); err != nil {
			t.Fatalf("policy: %v", err)
		}
		if _, err := db.SaveWorkflowDefinition(ctx, researchWorkflow("wide")); err != nil {
			t.Fatalf("save: %v", err)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "research", ID: "r2", Input: map[string]any{"topic": "graphs"}}); err != nil {
			t.Fatalf("start: %v", err)
		}
		c := claimOne(t, db, "r2")
		report(t, db, c, WorkflowReportRequest{Output: map[string]any{"urls": []any{"https://a.example"}}})

		c = claimOne(t, db, "r2")
		if c.NodeID != "fetch" {
			t.Fatalf("want fetch, got %s", c.NodeID)
		}
		if urls, _ := c.Input["urls"].([]any); len(urls) != 1 {
			t.Fatalf("fetch input not bound from plan: %v", c.Input)
		}
		report(t, db, c, WorkflowReportRequest{Output: map[string]any{"summary": "two graphs"}})

		// The write landed, with a stable id and its provenance.
		var content, meta string
		if err := db.queryRow(ctx, `SELECT content, metadata FROM messages WHERE id = ?`, "wf:r2:fetch:1:0").Scan(&content, &meta); err != nil {
			t.Fatalf("memory write: %v", err)
		}
		var metaFields map[string]any
		_ = json.Unmarshal([]byte(meta), &metaFields)
		if content != "fetched for https://a.example: two graphs" || metaFields["workflow_node"] != "fetch" || metaFields["workflow_instance"] != "r2" {
			t.Fatalf("memory: %q %s", content, meta)
		}
		if nodeState(t, db, "r2", "fetch").State != WorkflowDone {
			t.Fatal("fetch should be done once its write is applied")
		}
		// side waits on the validation of fetch, though only fetch is before it.
		if s := nodeState(t, db, "r2", "side"); s.State != WorkflowPending || !strings.Contains(s.Waiting, "validation check") {
			t.Fatalf("side: %s %q", s.State, s.Waiting)
		}
		c = claimOne(t, db, "r2")
		if c.NodeID != "check" {
			t.Fatalf("want check, got %s", c.NodeID)
		}
		if v, _ := c.Input["validated"].(map[string]any); v["fetch"] == nil {
			t.Fatalf("check does not see fetch's output: %v", c.Input)
		}
		if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{InstanceID: "r2", NodeID: "check", Lease: c.Lease}); !errors.Is(err, ErrWorkflowRefused) {
			t.Fatalf("validation without a verdict: %v", err)
		}
		c = claimOne(t, db, "r2") // check again: the policy allows two attempts
		pass := true
		report(t, db, c, WorkflowReportRequest{Passed: &pass})

		resp, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: "r2", Worker: "w1", Max: 5})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		ids := []string{}
		for _, cl := range resp.Claims {
			ids = append(ids, cl.NodeID)
		}
		if strings.Join(ids, ",") != "side,decide" {
			t.Fatalf("parallel claim after the gate: %v", ids)
		}
		for _, cl := range resp.Claims {
			if cl.NodeID == "side" {
				report(t, db, cl, WorkflowReportRequest{})
				continue
			}
			if strings.Join(cl.Branches, ",") != "drop,publish" {
				t.Fatalf("decision branches: %v", cl.Branches)
			}
			if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{InstanceID: "r2", NodeID: "decide", Lease: cl.Lease, Branch: "maybe"}); !errors.Is(err, ErrWorkflowRefused) {
				t.Fatalf("an undeclared branch: %v", err)
			}
		}
		c = claimOne(t, db, "r2")
		report(t, db, c, WorkflowReportRequest{Branch: "publish"})
		if s := nodeState(t, db, "r2", "drop"); s.State != WorkflowSkipped {
			t.Fatalf("drop: %s", s.State)
		}
		c = claimOne(t, db, "r2")
		if c.NodeID != "publish" {
			t.Fatalf("want publish, got %s", c.NodeID)
		}
		if _, err := db.InvokeWorkflowTool(ctx, WorkflowToolCallStart{InstanceID: "r2", NodeID: "publish", Lease: c.Lease, Tool: "memory_save",
			Args: map[string]any{"content": "published graphs", "scope": "global"}}); err != nil {
			t.Fatalf("invoke: %v", err)
		}
		var invoked int
		if err := db.queryRow(ctx, `SELECT COUNT(*) FROM messages WHERE id LIKE 'wf:r2:publish:1:call-%' AND content = 'published graphs'`).Scan(&invoked); err != nil || invoked != 1 {
			t.Fatalf("the store's own write gets a stable id: %d %v", invoked, err)
		}
		report(t, db, c, WorkflowReportRequest{})
		c = claimOne(t, db, "r2")
		if c.NodeID != "wrap" {
			t.Fatalf("the join after a branch not taken: got %s", c.NodeID)
		}
		report(t, db, c, WorkflowReportRequest{})
		inst, _ := db.GetWorkflowInstance(ctx, "r2")
		if inst.Status != WorkflowInstanceCompleted {
			t.Fatalf("instance %s (%s)", inst.Status, inst.Error)
		}

		// The record, and the mirror of it in the execution graph.
		obs, err := db.ListWorkflowObservations(ctx, WorkflowObservationsRequest{InstanceID: "r2", Limit: 1000})
		if err != nil {
			t.Fatalf("observations: %v", err)
		}
		kinds := map[string]int{}
		for _, o := range obs.Observations {
			kinds[o.Kind]++
		}
		for _, k := range []string{WorkflowObsInstanceStarted, WorkflowObsNodeClaimed, WorkflowObsNodeReported, WorkflowObsToolStarted,
			WorkflowObsToolEnded, WorkflowObsMemoryWrite, WorkflowObsInstanceFinished} {
			if kinds[k] == 0 {
				t.Errorf("no %s in the record (%v)", k, kinds)
			}
		}
		if err := db.MirrorWorkflow(ctx, "r2"); err != nil {
			t.Fatalf("mirror: %v", err)
		}
		run, err := db.GetRun(ctx, inst.RunID)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if run.Status != ExecutionDone {
			t.Fatalf("run status %s", run.Status)
		}
		step, err := db.GetStep(ctx, inst.RunID+"/decide/2")
		if err != nil || step.Kind != StepKindDecisionPoint || step.Status != ExecutionDone {
			t.Fatalf("decide step: %+v %v", step, err)
		}
	})
}

func TestWorkflowRecordIsAppendOnly(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		registerWorkflowTestTools(t, db)
		if _, err := db.SaveWorkflowDefinition(ctx, researchWorkflow("")); err != nil {
			t.Fatalf("save: %v", err)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "research", ID: "r3", Input: map[string]any{"topic": "x"}}); err != nil {
			t.Fatalf("start: %v", err)
		}
		if _, err := db.exec(ctx, `UPDATE workflow_observations SET kind = 'forged' WHERE instance_id = ?`, "r3"); err == nil {
			t.Fatal("update of the record: want refused")
		}
		if _, err := db.exec(ctx, `DELETE FROM workflow_observations WHERE instance_id = ?`, "r3"); err == nil {
			t.Fatal("delete from the record: want refused")
		}
	})
}

func TestWorkflowDefinitionChecks(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		registerWorkflowTestTools(t, db)
		out := obj(map[string]any{"n": typ("integer")}, "n")
		cases := []struct {
			name  string
			nodes []WorkflowNode
			want  string
		}{
			{"cycle", []WorkflowNode{{ID: "a", Kind: WorkflowReasoning, After: []string{"b"}}, {ID: "b", Kind: WorkflowReasoning, After: []string{"a"}}}, "cycle"},
			{"unknown parent", []WorkflowNode{{ID: "a", Kind: WorkflowReasoning, After: []string{"zz"}}}, "not in the graph"},
			{"unregistered tool", []WorkflowNode{{ID: "a", Kind: WorkflowExecution, Tools: []string{"nope"}}}, "not registered"},
			{"execution without tools", []WorkflowNode{{ID: "a", Kind: WorkflowExecution}}, "names the tools"},
			{"required input unbound", []WorkflowNode{{ID: "a", Kind: WorkflowReasoning, InputSchema: obj(map[string]any{"q": typ("string")}, "q")}}, "requires q"},
			{"type mismatch on an edge", []WorkflowNode{
				{ID: "a", Kind: WorkflowReasoning, OutputSchema: out},
				{ID: "b", Kind: WorkflowReasoning, After: []string{"a"}, InputSchema: obj(map[string]any{"q": typ("string")}), Bind: map[string]string{"q": "a.output.n"}},
			}, "wants string"},
			{"bind a path the parent does not declare", []WorkflowNode{
				{ID: "a", Kind: WorkflowReasoning, OutputSchema: out},
				{ID: "b", Kind: WorkflowReasoning, After: []string{"a"}, Bind: map[string]string{"q": "a.output.m"}},
			}, "has no m"},
			{"bind from a node not before it", []WorkflowNode{
				{ID: "a", Kind: WorkflowReasoning, OutputSchema: out},
				{ID: "b", Kind: WorkflowReasoning, Bind: map[string]string{"q": "a.output.n"}},
			}, "does not come before"},
			{"branch child not after the decision", []WorkflowNode{
				{ID: "d", Kind: WorkflowDecision, Branches: map[string][]string{"x": {"a"}, "y": {"b"}}},
				{ID: "a", Kind: WorkflowReasoning}, {ID: "b", Kind: WorkflowReasoning, After: []string{"d"}},
			}, "does not come after d"},
			{"validation of a later node", []WorkflowNode{
				{ID: "v", Kind: WorkflowValidation, Validates: []string{"a"}}, {ID: "a", Kind: WorkflowReasoning, After: []string{"v"}},
			}, "does not come before"},
			{"bad memory op", []WorkflowNode{{ID: "a", Kind: WorkflowReasoning, Memory: WorkflowMemory{Reads: []WorkflowMemoryOp{{Op: "sql", As: "x"}}}}}, "want recall"},
			{"template outside input", []WorkflowNode{{ID: "a", Kind: WorkflowReasoning, Memory: WorkflowMemory{Reads: []WorkflowMemoryOp{{Op: "recall", As: "x", Args: map[string]any{"query": "{{secrets.key}}"}}}}}}, "want {{input"},
		}
		for _, tc := range cases {
			_, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{ID: "bad", Nodes: tc.nodes})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: got %v, want an error with %q", tc.name, err, tc.want)
			}
		}
	})
}

func TestWorkflowReplanning(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		registerWorkflowTestTools(t, db)
		def := WorkflowDefinition{ID: "adaptive", Policy: WorkflowReplanning, Nodes: []WorkflowNode{
			{ID: "think", Kind: WorkflowReasoning},
			{ID: "act", Kind: WorkflowExecution, After: []string{"think"}, Tools: []string{"http.fetch"}},
			{ID: "old", Kind: WorkflowReasoning, After: []string{"act"}},
		}}
		if _, err := db.SaveWorkflowDefinition(ctx, def); err != nil {
			t.Fatalf("save: %v", err)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "adaptive", ID: "p1"}); err != nil {
			t.Fatalf("start: %v", err)
		}
		c := claimOne(t, db, "p1")
		if !c.Replan {
			t.Fatal("a reasoning node under replanning should be told it may patch")
		}
		// A patch the graph cannot take is refused whole.
		bad := &WorkflowPatch{Add: []WorkflowNode{{ID: "x", Kind: WorkflowReasoning, After: []string{"ghost"}}}}
		if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{InstanceID: "p1", NodeID: "think", Lease: c.Lease, Patch: bad}); !errors.Is(err, ErrWorkflowRefused) {
			t.Fatalf("bad patch: %v", err)
		}
		if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{ID: "adaptive", Policy: "adapt", Nodes: def.Nodes}); err == nil {
			t.Fatal("an unsaved policy: want refused")
		}
		if _, err := db.SaveWorkflowPolicy(ctx, WorkflowPolicy{Name: "adapt", Mode: WorkflowReplanning, MaxAttempts: 3}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{ID: "adaptive", Policy: "adapt", Nodes: def.Nodes}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "adaptive", ID: "p2"}); err != nil {
			t.Fatalf("start: %v", err)
		}
		c = claimOne(t, db, "p2")
		patch := &WorkflowPatch{
			Cancel:  []string{"old"},
			Replace: []WorkflowNode{{ID: "act", Kind: WorkflowExecution, After: []string{"think"}, Tools: []string{"http.fetch"}, Priority: 2}},
			Add:     []WorkflowNode{{ID: "verify", Kind: WorkflowValidation, After: []string{"act"}, Validates: []string{"act"}}},
			Reason:  "verify instead of summarising",
		}
		resp := report(t, db, c, WorkflowReportRequest{Patch: patch})
		if resp.Revision != 1 {
			t.Fatalf("revision %d", resp.Revision)
		}
		inst, _ := db.GetWorkflowInstance(ctx, "p2")
		states := map[string]string{}
		for _, n := range inst.Nodes {
			states[n.ID] = n.State
		}
		if states["old"] != WorkflowCancelled || states["act"] != WorkflowReady || states["verify"] != WorkflowPending {
			t.Fatalf("after the patch: %v", states)
		}
		if nodeState(t, db, "p2", "verify").AddedIn != 1 {
			t.Fatal("verify should be marked as added in revision 1")
		}
		c = claimOne(t, db, "p2")
		report(t, db, c, WorkflowReportRequest{})
		c = claimOne(t, db, "p2")
		pass := true
		report(t, db, c, WorkflowReportRequest{Passed: &pass})
		inst, _ = db.GetWorkflowInstance(ctx, "p2")
		if inst.Status != WorkflowInstanceCompleted {
			t.Fatalf("instance %s %s", inst.Status, inst.Error)
		}
	})
}

func TestWorkflowOutboxReplay(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{ID: "w", Nodes: []WorkflowNode{
			{ID: "a", Kind: WorkflowReasoning, OutputSchema: obj(map[string]any{"fact": typ("string")}, "fact"),
				Memory: WorkflowMemory{Writes: []WorkflowMemoryOp{{Op: "memory", Args: map[string]any{"content": "{{output.fact}}", "scope": "global"}}}}},
			{ID: "b", Kind: WorkflowReasoning, After: []string{"a"}},
		}}); err != nil {
			t.Fatalf("save: %v", err)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "w", ID: "o1"}); err != nil {
			t.Fatal(err)
		}
		c := claimOne(t, db, "o1")
		report(t, db, c, WorkflowReportRequest{Output: map[string]any{"fact": "the sky is blue"}})
		// A crash between the report and the apply: the node is committing
		// and its write unapplied. The next claim applies it again, onto
		// the same record.
		if _, err := db.exec(ctx, `UPDATE workflow_outbox SET applied = 0 WHERE instance_id = ?`, "o1"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.exec(ctx, `UPDATE workflow_nodes SET state = ? WHERE instance_id = ? AND node_id = ?`, WorkflowCommitting, "o1", "a"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.exec(ctx, `UPDATE workflow_nodes SET state = ? WHERE instance_id = ? AND node_id = ?`, WorkflowPending, "o1", "b"); err != nil {
			t.Fatal(err)
		}
		c = claimOne(t, db, "o1")
		if c.NodeID != "b" {
			t.Fatalf("got %s", c.NodeID)
		}
		var n int
		if err := db.queryRow(ctx, `SELECT COUNT(*) FROM messages WHERE id = ?`, "wf:o1:a:1:0").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("the replayed write made %d records", n)
		}
	})
}

// The same run through the toolbox's JSON surface, which MCP and gRPC serve.
func TestWorkflowThroughTheToolbox(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		box := db.GraphRAGTools()
		call := func(name, args string) map[string]any {
			t.Helper()
			resp, err := box.Call(ctx, name, json.RawMessage(args))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			b, _ := json.Marshal(resp)
			out := map[string]any{}
			if err := json.Unmarshal(b, &out); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return out
		}
		call("workflow_save", `{"id":"one","nodes":[{"id":"a","kind":"reasoning","output_schema":{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"]}}]}`)
		call("workflow_start", `{"workflow":"one","id":"t1"}`)
		claims := call("workflow_claim", `{"instance_id":"t1","worker":"mcp"}`)["claims"].([]any)
		c := claims[0].(map[string]any)
		if c["output_schema"] == nil {
			t.Fatal("the claim should carry the schema the report must meet")
		}
		call("workflow_report", `{"instance_id":"t1","node_id":"a","lease":"`+c["lease"].(string)+`","output":{"x":3}}`)
		inst := call("workflow_get", `{"instance_id":"t1"}`)
		if inst["status"] != WorkflowInstanceCompleted {
			t.Fatalf("status %v", inst["status"])
		}
		node := inst["nodes"].([]any)[0].(map[string]any)
		if node["output_schema"] == nil || node["output"].(map[string]any)["x"] != float64(3) {
			t.Fatalf("node read back: %v", node)
		}
		list := call("workflow_list", `{"status":"completed"}`)["instances"].([]any)
		if len(list) != 1 {
			t.Fatalf("list: %v", list)
		}
	})
}

// Workers claiming and reporting at once: each node is handed out once, and
// the instance completes. The instance lock is what holds this on both
// databases.
func TestWorkflowConcurrentWorkers(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		nodes := []WorkflowNode{{ID: "root", Kind: WorkflowReasoning}}
		for i := range 12 {
			nodes = append(nodes, WorkflowNode{ID: fmt.Sprintf("n%02d", i), Kind: WorkflowReasoning, After: []string{"root"}})
		}
		nodes = append(nodes, WorkflowNode{ID: "join", Kind: WorkflowReasoning, After: func() []string {
			var ids []string
			for _, n := range nodes[1:] {
				ids = append(ids, n.ID)
			}
			return ids
		}()})
		if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{ID: "fan", Policy: WorkflowParallel, Nodes: nodes}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "fan", ID: "f1"}); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		ran := map[string]int{}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for w := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 200 {
					resp, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: "f1", Worker: fmt.Sprintf("w%d", w), Max: 2})
					if err != nil {
						errs <- err
						return
					}
					if resp.Status != WorkflowInstanceRunning {
						return
					}
					for _, c := range resp.Claims {
						mu.Lock()
						ran[c.NodeID]++
						mu.Unlock()
						if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{InstanceID: "f1", NodeID: c.NodeID, Lease: c.Lease}); err != nil {
							errs <- err
							return
						}
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("worker: %v", err)
		}
		inst, err := db.GetWorkflowInstance(ctx, "f1")
		if err != nil || inst.Status != WorkflowInstanceCompleted {
			t.Fatalf("instance %s %v", inst.Status, err)
		}
		for _, n := range nodes {
			if ran[n.ID] != 1 {
				t.Errorf("%s ran %d times", n.ID, ran[n.ID])
			}
		}
	})
}

// A write that cannot be rendered fails the attempt, and the writes before
// it do not land either.
func TestWorkflowWriteWithAHoleWritesNothing(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		out := obj(map[string]any{"a": typ("string"), "b": typ("string")}, "a")
		if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{ID: "holes", Nodes: []WorkflowNode{
			{ID: "n", Kind: WorkflowReasoning, OutputSchema: out, Memory: WorkflowMemory{Writes: []WorkflowMemoryOp{
				{Op: "memory", Args: map[string]any{"content": "{{output.a}}", "scope": "global"}},
				{Op: "memory", Args: map[string]any{"content": "{{output.b}}", "scope": "global"}},
			}}},
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "holes", ID: "h1"}); err != nil {
			t.Fatal(err)
		}
		c := claimOne(t, db, "h1")
		report(t, db, c, WorkflowReportRequest{Output: map[string]any{"a": "only a"}})
		var n int
		if err := db.queryRow(ctx, `SELECT COUNT(*) FROM messages WHERE id LIKE 'wf:h1:%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		inst, _ := db.GetWorkflowInstance(ctx, "h1")
		if n != 0 || inst.Status != WorkflowInstanceFailed || !strings.Contains(inst.Error, "memory write 1") {
			t.Fatalf("%d records written, instance %s %q", n, inst.Status, inst.Error)
		}
	})
}

// A rework runs a node again as a new attempt: its own number, its own
// writes, its own step in the execution graph.
func TestWorkflowReworkKeepsEachAttempt(t *testing.T) {
	forWorkflowBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		if _, err := db.SaveWorkflowPolicy(ctx, WorkflowPolicy{Name: "redo", Mode: WorkflowSequential, OnValidationFail: WorkflowRework, MaxRework: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{ID: "draft", Policy: "redo", Nodes: []WorkflowNode{
			{ID: "write", Kind: WorkflowReasoning, OutputSchema: obj(map[string]any{"text": typ("string")}, "text"),
				Memory: WorkflowMemory{Writes: []WorkflowMemoryOp{{Op: "memory", Args: map[string]any{"content": "{{output.text}}", "scope": "global"}}}}},
			{ID: "check", Kind: WorkflowValidation, After: []string{"write"}, Validates: []string{"write"}},
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "draft", ID: "d1"}); err != nil {
			t.Fatal(err)
		}
		fail, pass := false, true
		for i, verdict := range []*bool{&fail, &pass} {
			c := claimOne(t, db, "d1")
			if c.NodeID != "write" || c.Attempt != i+1 {
				t.Fatalf("round %d: %s attempt %d", i, c.NodeID, c.Attempt)
			}
			report(t, db, c, WorkflowReportRequest{Output: map[string]any{"text": fmt.Sprintf("draft %d", i+1)}})
			c = claimOne(t, db, "d1")
			report(t, db, c, WorkflowReportRequest{Passed: verdict, Reason: "too short"})
		}
		inst, _ := db.GetWorkflowInstance(ctx, "d1")
		if inst.Status != WorkflowInstanceCompleted {
			t.Fatalf("instance %s %s", inst.Status, inst.Error)
		}
		var n int
		if err := db.queryRow(ctx, `SELECT COUNT(*) FROM messages WHERE id IN ('wf:d1:write:1:0', 'wf:d1:write:2:0')`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("each attempt's write: %d %v", n, err)
		}
		if err := db.MirrorWorkflow(ctx, "d1"); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"/write/1", "/write/2", "/check/1", "/check/2"} {
			if s, err := db.GetStep(ctx, inst.RunID+id); err != nil || s.Status != ExecutionDone {
				t.Errorf("step %s: %+v %v", id, s, err)
			}
		}
	})
}
