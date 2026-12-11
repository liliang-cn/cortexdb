package liveview

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func TestWorkflowToolsAreAllReadOnly(t *testing.T) {
	defs := map[string]cortexdb.ToolDefinition{}
	for _, d := range cortexdb.ToolDefinitions() {
		defs[d.Name] = d
	}
	for _, name := range WorkflowTools {
		d, ok := defs[name]
		if !ok {
			t.Errorf("%s is on WorkflowTools but no tool has that name", name)
			continue
		}
		if d.Mutates {
			t.Errorf("%s is on WorkflowTools but Mutates=true", name)
		}
	}
}

func TestWorkflowsEndpointsAndVerticalRefs(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "wf_liveview.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.InstallDualGraphTemplate(ctx, cortexdb.DualGraphTemplateInstallRequest{
		Template: "incident_triage",
	}); err != nil {
		t.Fatalf("install template: %v", err)
	}
	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID:         "svc:checkout",
		NodeType:   "Service",
		Content:    "checkout-service",
		Properties: map[string]any{"name": "checkout-service", "env": "prod"},
	}); err != nil {
		t.Fatalf("upsert service: %v", err)
	}

	inst, err := db.StartWorkflow(ctx, cortexdb.WorkflowStartRequest{
		Workflow: "incident-triage",
		Input: map[string]any{
			"incident_id": "inc-99",
			"service_id":  "svc:checkout",
			"env":         "prod",
		},
	})
	if err != nil {
		t.Fatalf("start workflow: %v", err)
	}
	if _, err := db.ClaimWorkflowNodes(ctx, cortexdb.WorkflowClaimRequest{
		InstanceID: inst.ID,
		Worker:     "agent-1",
		Max:        2,
	}); err != nil {
		t.Fatalf("claim workflow: %v", err)
	}

	src := &Source{
		Describe: "workflows <test>",
		Read:     func(ctx context.Context) ([]Node, []Edge, error) { return LoadLocal(ctx, db.SQL()) },
		Call:     localCaller(db),
	}
	sv, err := New(ctx, src, 0, false)
	if err != nil {
		t.Fatalf("new liveview server: %v", err)
	}
	t.Cleanup(func() { _ = sv.Close() })
	h := sv.Handler()

	var overview WorkflowOverview
	if code := get(t, h, "/api/workflows", &overview); code != http.StatusOK {
		t.Fatalf("GET /api/workflows: status %d", code)
	}
	if len(overview.Instances) != 1 || overview.Instances[0].ID != inst.ID {
		t.Fatalf("expected 1 instance %s, got %+v", inst.ID, overview.Instances)
	}
	if len(overview.Capabilities) < 4 {
		t.Fatalf("expected projected capabilities, got %+v", overview.Capabilities)
	}
	if len(overview.Templates) != 3 {
		t.Fatalf("expected 3 starter templates, got %d", len(overview.Templates))
	}

	var detail WorkflowDetail
	if code := get(t, h, "/api/workflows/get?id="+inst.ID, &detail); code != http.StatusOK {
		t.Fatalf("GET /api/workflows/get: status %d", code)
	}
	if detail.Instance.ID != inst.ID || len(detail.Instance.Nodes) != 7 {
		t.Fatalf("unexpected detail: %+v", detail.Instance)
	}
	if !slices.Contains(detail.VerticalRefs["collect_signals"], "capability:query_metrics") {
		t.Fatalf("expected capability:query_metrics in vertical_refs for collect_signals, got %+v", detail.VerticalRefs)
	}

	// Missing id -> 400.
	if code := get(t, h, "/api/workflows/get", nil); code != http.StatusBadRequest {
		t.Fatalf("expected 400 on missing id, got %d", code)
	}

	// WithoutPages(PageWorkflows) hides /workflows and /api/workflows.
	hiddenSrv, err := New(ctx, src, 0, false, WithoutPages(PageWorkflows))
	if err != nil {
		t.Fatalf("new hidden server: %v", err)
	}
	t.Cleanup(func() { _ = hiddenSrv.Close() })
	if code := get(t, hiddenSrv.Handler(), "/api/workflows", nil); code != http.StatusNotFound {
		t.Fatalf("expected 404 when PageWorkflows is hidden, got %d", code)
	}
}
