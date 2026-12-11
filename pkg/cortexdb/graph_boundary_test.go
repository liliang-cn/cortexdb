package cortexdb

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func setupBoundaryGraphTestDB(t *testing.T) (*DB, *GraphRAGToolbox) {
	t.Helper()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "boundary.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	nodes := []*graph.GraphNode{
		{ID: "svc:checkout", NodeType: "Service", Content: "checkout-service", Properties: map[string]any{"name": "checkout-service", "env": "prod"}},
		{ID: "svc:user", NodeType: "Service", Content: "user-service", Properties: map[string]any{"name": "user-service", "env": "prod"}},
		{ID: "svc:billing", NodeType: "Service", Content: "billing-service", Properties: map[string]any{"name": "billing-service", "env": "prod"}},
		{ID: "svc:staging-pay", NodeType: "Service", Content: "staging-pay", Properties: map[string]any{"name": "staging-pay", "env": "staging"}},
		{ID: "env:prod", NodeType: "Environment", Content: "prod", Properties: map[string]any{"name": "prod", "env": "prod"}},
		{ID: "lib:stripe", NodeType: "Library", Content: "stripe-python", Properties: map[string]any{"name": "stripe-python", "version": "5.4.0"}},
		{ID: "db:legacy", NodeType: "Database", Content: "legacy-db", Properties: map[string]any{"name": "legacy-db", "env": "prod"}},
	}
	for _, n := range nodes {
		if err := db.Graph().UpsertNode(ctx, n); err != nil {
			t.Fatalf("upsert node %s: %v", n.ID, err)
		}
	}
	edges := []*graph.GraphEdge{
		{ID: "e1", FromNodeID: "svc:checkout", ToNodeID: "svc:user", EdgeType: "DEPENDS_ON", Properties: map[string]any{"since": "2025-03-01"}},
		{ID: "e2", FromNodeID: "svc:checkout", ToNodeID: "env:prod", EdgeType: "DEPLOYED_TO", Properties: map[string]any{"since": "2025-02-01"}},
		{ID: "e3", FromNodeID: "svc:billing", ToNodeID: "env:prod", EdgeType: "DEPLOYED_TO", Properties: map[string]any{"since": "2025-02-01"}},
		{ID: "e4", FromNodeID: "svc:checkout", ToNodeID: "svc:staging-pay", EdgeType: "DEPENDS_ON", Properties: map[string]any{"since": "2025-03-05"}},
		{ID: "e5", FromNodeID: "svc:checkout", ToNodeID: "lib:stripe", EdgeType: "USES_LIBRARY", Properties: map[string]any{"since": "2025-03-10"}},
		{ID: "e6", FromNodeID: "svc:checkout", ToNodeID: "db:legacy", EdgeType: "DEPENDS_ON", Properties: map[string]any{"since": "2023-01-15"}},
		{ID: "e7", FromNodeID: "svc:checkout", ToNodeID: "svc:user", EdgeType: "co_occurs", Properties: map[string]any{"since": "2025-03-02"}},
	}
	for _, e := range edges {
		if err := db.Graph().UpsertEdge(ctx, e); err != nil {
			t.Fatalf("upsert edge %s: %v", e.ID, err)
		}
	}
	return db, db.GraphRAGTools()
}

func nodeIDSet(nodes []*graph.GraphNode) map[string]bool {
	out := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		out[n.ID] = true
	}
	return out
}

func TestGraphBoundaryStopNodeTypesPreventsHubCrossing(t *testing.T) {
	_, tools := setupBoundaryGraphTestDB(t)
	ctx := context.Background()

	// Without boundary, 2 hops from checkout crosses env:prod into svc:billing.
	unbounded, err := tools.ExpandGraph(ctx, ToolExpandGraphRequest{
		NodeIDs: []string{"svc:checkout"},
		MaxHops: 2,
	})
	if err != nil {
		t.Fatalf("unbounded expand: %v", err)
	}
	if !nodeIDSet(unbounded.Nodes)["svc:billing"] {
		t.Fatalf("expected unbounded expand to cross env:prod to svc:billing")
	}

	// With StopNodeTypes: ["Environment"], env:prod is reached as an endpoint,
	// but the walk does not traverse through it to svc:billing.
	bounded, err := tools.ExpandGraph(ctx, ToolExpandGraphRequest{
		NodeIDs: []string{"svc:checkout"},
		MaxHops: 2,
		Boundary: &GraphBoundary{
			StopNodeTypes: []string{"Environment"},
		},
	})
	if err != nil {
		t.Fatalf("bounded expand: %v", err)
	}
	got := nodeIDSet(bounded.Nodes)
	if !got["env:prod"] {
		t.Fatalf("expected stop node env:prod to still be returned as endpoint")
	}
	if got["svc:billing"] {
		t.Fatalf("expected StopNodeTypes to block crossing env:prod to svc:billing")
	}
}

func TestGraphBoundaryExcludeNodeAndEdgeTypes(t *testing.T) {
	_, tools := setupBoundaryGraphTestDB(t)
	ctx := context.Background()

	res, err := tools.ExpandGraph(ctx, ToolExpandGraphRequest{
		NodeIDs: []string{"svc:checkout"},
		MaxHops: 2,
		Boundary: &GraphBoundary{
			ExcludeNodeTypes: []string{"Environment"},
			ExcludeEdgeTypes: []string{"co_occurs"},
		},
	})
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	got := nodeIDSet(res.Nodes)
	if got["env:prod"] || got["svc:billing"] {
		t.Fatalf("expected Environment and nodes only reachable via it to be excluded, got %v", got)
	}
	for _, e := range res.Edges {
		if e.EdgeType == "co_occurs" {
			t.Fatalf("expected co_occurs edge to be filtered from subgraph edges")
		}
	}
}

func TestGraphBoundaryPropertyEqualsAndRequireProperties(t *testing.T) {
	_, tools := setupBoundaryGraphTestDB(t)
	ctx := context.Background()

	// Default RequireProperties=false: blocks env=staging, keeps untagged lib:stripe.
	res, err := tools.ExpandGraph(ctx, ToolExpandGraphRequest{
		NodeIDs: []string{"svc:checkout"},
		MaxHops: 1,
		Boundary: &GraphBoundary{
			PropertyEquals: map[string]string{"env": "prod"},
		},
	})
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	got := nodeIDSet(res.Nodes)
	if got["svc:staging-pay"] {
		t.Fatalf("expected staging node to be blocked by env=prod boundary")
	}
	if !got["svc:user"] || !got["lib:stripe"] {
		t.Fatalf("expected prod svc:user and untagged lib:stripe to be kept, got %v", got)
	}

	// RequireProperties=true: also excludes untagged lib:stripe.
	strict, err := tools.ExpandGraph(ctx, ToolExpandGraphRequest{
		NodeIDs: []string{"svc:checkout"},
		MaxHops: 1,
		Boundary: &GraphBoundary{
			PropertyEquals:    map[string]string{"env": "prod"},
			RequireProperties: true,
		},
	})
	if err != nil {
		t.Fatalf("strict expand: %v", err)
	}
	strictGot := nodeIDSet(strict.Nodes)
	if strictGot["lib:stripe"] {
		t.Fatalf("expected untagged lib:stripe to be excluded when require_properties=true")
	}
	if !strictGot["svc:user"] {
		t.Fatalf("expected tagged prod svc:user to remain")
	}
}

func TestGraphBoundaryTimeWindow(t *testing.T) {
	_, tools := setupBoundaryGraphTestDB(t)
	ctx := context.Background()

	res, err := tools.ExpandGraph(ctx, ToolExpandGraphRequest{
		NodeIDs: []string{"svc:checkout"},
		MaxHops: 1,
		Boundary: &GraphBoundary{
			Since: "2025-03-01",
			Until: "2025-03-05",
		},
	})
	if err != nil {
		t.Fatalf("time window expand: %v", err)
	}
	got := nodeIDSet(res.Nodes)
	if got["db:legacy"] {
		t.Fatalf("expected 2023 db:legacy to be outside [2025-03-01, 2025-03-05]")
	}
	if got["lib:stripe"] {
		t.Fatalf("expected 2025-03-10 lib:stripe to be outside [2025-03-01, 2025-03-05]")
	}
	if !got["svc:user"] {
		t.Fatalf("expected 2025-03-01 svc:user to be inside window, got %v", got)
	}
}

func TestGraphBoundaryInsideWorkflowExpandRead(t *testing.T) {
	db, _ := setupBoundaryGraphTestDB(t)
	ctx := context.Background()

	_, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{
		ID: "bounded-triage",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"service_id": map[string]any{"type": "string"},
			},
			"required": []any{"service_id"},
		},
		Nodes: []WorkflowNode{
			{
				ID:   "gather",
				Kind: WorkflowReasoning,
				Bind: map[string]string{"service_id": "input.service_id"},
				Memory: WorkflowMemory{
					Reads: []WorkflowMemoryOp{
						{
							As: "deps",
							Op: "expand",
							Args: map[string]any{
								"node_ids": []any{"{{input.service_id}}"},
								"max_hops": 2,
								"boundary": map[string]any{
									"stop_node_types":    []any{"Environment"},
									"exclude_edge_types": []any{"co_occurs"},
									"property_equals":    map[string]any{"env": "prod"},
								},
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("save workflow: %v", err)
	}
	inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{
		Workflow: "bounded-triage",
		Input:    map[string]any{"service_id": "svc:checkout"},
	})
	if err != nil {
		t.Fatalf("start workflow: %v", err)
	}
	claimed, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{
		InstanceID: inst.ID,
		Worker:     "agent-1",
	})
	if err != nil || len(claimed.Claims) != 1 {
		t.Fatalf("claim: %v (%+v)", err, claimed)
	}
	deps, _ := claimed.Claims[0].Input["deps"].(map[string]any)
	rawNodes, _ := deps["nodes"].([]any)
	found := map[string]bool{}
	for _, item := range rawNodes {
		if m, ok := item.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				found[id] = true
			}
		}
	}
	if !found["svc:user"] || !found["env:prod"] {
		t.Fatalf("expected svc:user and env:prod in workflow bounded expand, got %v", found)
	}
	if found["svc:billing"] || found["svc:staging-pay"] {
		t.Fatalf("expected boundary in workflow expand to block svc:billing and svc:staging-pay, got %v", found)
	}
}
