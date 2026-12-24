package cortexdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestOpenAIEmbedderAdaptiveAndRetryCoverage(t *testing.T) {
	ctx := context.Background()
	var singleCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		// Force adaptive half-split whenever batch > 1, and transient failure on 1st single call.
		if len(body.Input) > 1 {
			http.Error(w, "batch too large", http.StatusBadRequest)
			return
		}
		if body.Input[0] == "flaky" && singleCalls.Add(1) == 1 {
			http.Error(w, "temporary error", http.StatusServiceUnavailable)
			return
		}
		data := make([]map[string]any, len(body.Input))
		for i := range body.Input {
			data[i] = map[string]any{
				"index":     i,
				"embedding": []float32{0.5, 0.5, 0, 0},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	emb := NewOpenAIEmbedder(OpenAIEmbedderConfig{
		BaseURL: srv.URL,
		APIKey:  "test-key",
		Model:   "test-embed",
		Dim:     4,
		Batch:   3,
	})
	if emb.Dim() != 4 {
		t.Fatalf("unexpected Dim: %d", emb.Dim())
	}

	// Single Embed() + adaptive batch split across > batch size + transient single retry.
	v, err := emb.Embed(ctx, "hello")
	if err != nil || len(v) != 4 {
		t.Fatalf("Embed: len=%d err=%v", len(v), err)
	}
	vecs, err := emb.EmbedBatch(ctx, []string{"one", "two", "flaky", "four"})
	if err != nil || len(vecs) != 4 {
		t.Fatalf("EmbedBatch adaptive: len=%d err=%v", len(vecs), err)
	}
}

func TestWorkflowToolboxGovernanceAndOntologyMCPCoverage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "wf_gov.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 1. Workflow policy + tool registry + full Toolbox.Call dispatch sweep.
	pol, err := db.SaveWorkflowPolicy(ctx, WorkflowPolicy{
		Name:           "fast-policy",
		Mode:           "parallel",
		MaxConcurrency: 2,
		Order:          "priority",
	})
	if err != nil || pol.Name != "fast-policy" {
		t.Fatalf("SaveWorkflowPolicy: pol=%+v err=%v", pol, err)
	}
	gotPol, err := db.GetWorkflowPolicy(ctx, "fast-policy")
	if err != nil || gotPol.Name != "fast-policy" {
		t.Fatalf("GetWorkflowPolicy: pol=%+v err=%v", gotPol, err)
	}
	pols, err := db.ListWorkflowPolicies(ctx)
	if err != nil || len(pols) == 0 {
		t.Fatalf("ListWorkflowPolicies: len=%d err=%v", len(pols), err)
	}

	if _, err := db.RegisterWorkflowTool(ctx, WorkflowTool{
		Name:        "check_health",
		Description: "Check service health",
		Kind:        "api",
		InputSchema: map[string]any{"type": "object"},
	}); err != nil {
		t.Fatalf("RegisterWorkflowTool: %v", err)
	}
	if _, err := db.GetWorkflowTool(ctx, "check_health"); err != nil {
		t.Fatalf("GetWorkflowTool: %v", err)
	}
	if tools, err := db.ListWorkflowTools(ctx); err != nil || len(tools) == 0 {
		t.Fatalf("ListWorkflowTools: len=%d err=%v", len(tools), err)
	}

	tb := db.GraphRAGTools()
	wfCalls := []struct {
		name string
		body any
	}{
		{"workflow_policy_save", map[string]any{"name": "tb-policy", "max_concurrency": 2}},
		{"workflow_policies_list", map[string]any{}},
		{"workflow_tool_register", map[string]any{"name": "tb_tool", "description": "test tool", "kind": "api", "input_schema": map[string]any{"type": "object"}}},
		{"workflow_tools_list", map[string]any{}},
		{"workflow_save", map[string]any{
			"id": "wf-cov", "description": "Coverage workflow", "policy": "tb-policy",
			"nodes": []map[string]any{{"id": "step1", "kind": "reasoning", "name": "Step 1", "tools": []string{"tb_tool"}}},
		}},
		{"workflow_definition_get", map[string]any{"workflow": "wf-cov"}},
		{"workflow_start", map[string]any{"workflow": "wf-cov", "id": "inst-cov-1"}},
		{"workflow_get", map[string]any{"instance_id": "inst-cov-1"}},
		{"workflow_list", map[string]any{"workflow": "wf-cov"}},
		{"workflow_claim", map[string]any{"instance_id": "inst-cov-1", "worker": "w1"}},
		{"workflow_observations", map[string]any{"instance_id": "inst-cov-1"}},
		{"workflow_cancel", map[string]any{"instance_id": "inst-cov-1", "reason": "done testing"}},
		{"capability_discover", map[string]any{"query": "health"}},
		{"dual_graph_template_list", map[string]any{}},
		{"dual_graph_template_install", map[string]any{"template": "missing"}},
		{"side_graph_write", map[string]any{"name": "sg-cov", "nodes": []map[string]any{{"id": "s1", "node_type": "note", "content": "hi"}}}},
		{"side_graph_list", map[string]any{}},
		{"side_graph_read", map[string]any{"name": "sg-cov"}},
		{"side_graph_drop", map[string]any{"name": "sg-cov"}},
		{"workflow_report", map[string]any{"instance_id": "inst-cov-1", "node_id": "step1", "lease": "bad"}},
		{"workflow_tool_call_start", map[string]any{"instance_id": "inst-cov-1", "node_id": "step1", "tool": "tb_tool"}},
		{"workflow_tool_call_end", map[string]any{"call_id": "missing", "status": "ok"}},
		{"workflow_tool_invoke", map[string]any{"instance_id": "inst-cov-1", "node_id": "step1", "tool": "tb_tool"}},
	}
	for _, tc := range wfCalls {
		raw, _ := json.Marshal(tc.body)
		_, _ = tb.Call(ctx, tc.name, raw)
		// Also exercise malformed JSON decode branch.
		_, _ = tb.Call(ctx, tc.name, json.RawMessage(`{bad`))
	}

	// 2. Governance policy, sanitization, pseudonymization, erasure, and retention.
	policy := &SubgraphPolicy{
		AllowNodeTypes:     []string{"person", "service"},
		DenyNodeTypes:      []string{"secret"},
		AllowEdgeTypes:     []string{"owns"},
		DenyEdgeTypes:      []string{"leaks"},
		DenyReadProperties: map[string][]string{"*": {"email", "ssn"}},
	}
	polCtx := WithSubgraphPolicy(ctx, policy)
	if got := SubgraphPolicyFromContext(polCtx); got == nil || len(got.AllowNodeTypes) != 2 {
		t.Fatalf("SubgraphPolicyFromContext failed")
	}
	//lint:ignore SA1012 a nil context is the case under test
	if SubgraphPolicyFromContext(nil) != nil || WithSubgraphPolicy(ctx, nil) != ctx {
		t.Errorf("unexpected nil SubgraphPolicy handling")
	}
	if !policy.AllowsNode("person") || policy.AllowsNode("secret") || policy.AllowsNode("other") {
		t.Errorf("unexpected AllowsNode behavior")
	}
	if !policy.AllowsEdge("owns") || policy.AllowsEdge("leaks") || policy.AllowsEdge("other") {
		t.Errorf("unexpected AllowsEdge behavior")
	}
	n := &graph.GraphNode{
		ID: "n-gov", NodeType: "person", Content: "Alice",
		Properties: map[string]any{"email": "a@example.com", "team": "core"},
	}
	sanitized := policy.SanitizeNode(n)
	if sanitized == nil || sanitized.Properties["email"] != nil {
		t.Errorf("expected email to be stripped: %+v", sanitized)
	}
	if policy.SanitizeNode(nil) != nil || policy.SanitizeNode(&graph.GraphNode{ID: "x", NodeType: "secret"}) != nil {
		t.Errorf("expected nil for nil/denied node")
	}
	kept := SanitizeGraphNodes(polCtx, []*graph.GraphNode{n, {ID: "n-sec", NodeType: "secret"}})
	if len(kept) != 1 {
		t.Errorf("expected 1 node after SanitizeGraphNodes, got %d", len(kept))
	}

	// Seed nodes & memories for pseudonymize/erase/retention/audit.
	_, _ = tb.UpsertEntities(ctx, ToolUpsertEntitiesRequest{
		Entities: []ToolEntityInput{
			{ID: "entity:subject-a", Name: "SubjectA", Type: "person", Metadata: map[string]string{"subject_id": "subj-1"}},
		},
	})
	_, _ = db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-subj-1", UserID: "subj-1", Content: "SubjectA prefers Go.",
	})
	_, _ = db.PseudonymizeSubject(ctx, PseudonymizeRequest{SubjectKey: "subj-1", PII: map[string]any{"email": "a@example.com"}})
	_, _ = db.EraseSubject(ctx, EraseSubjectRequest{SubjectKey: "subj-1", Mode: "soft"})
	_, _ = db.EraseSubject(ctx, EraseSubjectRequest{SubjectKey: "subj-1", Mode: "hard"})
	_, _ = db.ApplyGraphRetention(ctx, GraphRetentionRequest{DryRun: true})
	_, _ = db.AuditExecutionGovernance(ctx, ExecutionAuditRequest{Limit: 10})
	_, _ = db.AuditExecutionGovernance(ctx, ExecutionAuditRequest{Since: "not-a-time"})
	_, _ = db.AuditExecutionGovernance(ctx, ExecutionAuditRequest{Until: "not-a-time"})

	// 3. Ontology & Inference MCP valid flows over in-memory transport.
	server := db.NewMCPServer(MCPServerOptions{})
	serverT, clientT := mcp.NewInMemoryTransports()
	errCh := make(chan error, 1)
	go func() { errCh <- server.Run(ctx, serverT) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "ont-test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	ontCalls := []struct {
		name string
		args map[string]any
	}{
		{"ontology_save", map[string]any{
			"schema": map[string]any{
				"name": "infra",
				"entity_types": []map[string]any{
					{"name": "Service"},
					{"name": "Database"},
				},
				"relation_types": []map[string]any{
					{"name": "depends_on", "from_types": []string{"Service"}, "to_types": []string{"Database"}},
				},
			},
			"activate": true,
		}},
		{"ontology_get", map[string]any{"name": "infra"}},
		{"ontology_list", map[string]any{}},
		{"ontology_history", map[string]any{"name": "infra"}},
		{"ontology_diff", map[string]any{"name": "infra", "from_version": 1, "to_version": 1}},
		{"ontology_draft", map[string]any{"name": "draft-1"}},
		{"ontology_action_list", map[string]any{"ontology": "infra"}},
		{"ontology_action_apply", map[string]any{"ontology": "infra", "action": "missing"}},
		{"object_set_resolve", map[string]any{"object_set": map[string]any{"kind": "type", "type": "Service"}}},
		{"apply_inference", map[string]any{"dry_run": true}},
		{"ontology_delete", map[string]any{"name": "infra"}},
	}
	for _, oc := range ontCalls {
		_, _ = session.CallTool(ctx, &mcp.CallToolParams{Name: oc.name, Arguments: oc.args})
	}

	cancel()
	<-errCh
}
