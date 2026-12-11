package cortexdb

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func TestCapabilityProjectionAndDiscovery(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "capabilities.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Seed a Service entity in the vertical graph.
	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID:         "svc:checkout",
		NodeType:   "Service",
		Content:    "checkout-service",
		Properties: map[string]any{"name": "checkout-service", "env": "prod"},
	}); err != nil {
		t.Fatalf("upsert service: %v", err)
	}

	// Register three workflow tools with capability metadata.
	for _, tool := range []WorkflowTool{
		{
			Name:             "query_metrics",
			Kind:             WorkflowToolAPI,
			Effect:           WorkflowEffectRead,
			Description:      "Query latency and error-rate metrics",
			OperatesOn:       []string{"Service", "Database"},
			RequiresApproval: false,
			InputSchema:      map[string]any{"type": "object", "properties": map[string]any{"service": map[string]any{"type": "string"}}},
		},
		{
			Name:             "restart_service",
			Kind:             WorkflowToolAPI,
			Effect:           WorkflowEffectExternal,
			Description:      "Rolling restart of a service",
			OperatesOn:       []string{"Service"},
			RequiresApproval: true,
			InputSchema:      map[string]any{"type": "object", "properties": map[string]any{"service": map[string]any{"type": "string"}}},
		},
		{
			Name:             "vacuum_db",
			Kind:             WorkflowToolAPI,
			Effect:           WorkflowEffectExternal,
			Description:      "Run maintenance vacuum on a database",
			OperatesOn:       []string{"Database"},
			RequiresApproval: true,
			InputSchema:      map[string]any{"type": "object"},
		},
	} {
		if _, err := db.RegisterWorkflowTool(ctx, tool); err != nil {
			t.Fatalf("register tool %s: %v", tool.Name, err)
		}
	}

	// Verify vertical graph projection directly via Cypher.
	tools := db.GraphRAGTools()
	cypherResp, err := tools.GraphCypherQuery(ctx, CypherQueryRequest{
		Query: `MATCH (c:Capability)-[:OPERATES_ON]->(t:ObjectType) RETURN c.name, t.name`,
	})
	if err != nil {
		t.Fatalf("cypher query: %v", err)
	}
	if len(cypherResp.Rows) != 4 {
		t.Fatalf("expected 4 OPERATES_ON rows in vertical graph, got %d (%+v)", len(cypherResp.Rows), cypherResp.Rows)
	}

	// Discover by entity name ("checkout-service" -> Service).
	disc, err := db.DiscoverCapabilities(ctx, CapabilityDiscoverRequest{
		Entity:         "checkout-service",
		IncludeSchemas: true,
	})
	if err != nil {
		t.Fatalf("DiscoverCapabilities: %v", err)
	}
	if disc.ResolvedEntityID != "svc:checkout" || disc.ResolvedObjectType != "Service" {
		t.Fatalf("unexpected resolved entity: %+v", disc)
	}
	if len(disc.Capabilities) != 2 {
		t.Fatalf("expected 2 Service capabilities, got %d: %+v", len(disc.Capabilities), disc.Capabilities)
	}
	if disc.Capabilities[0].Name != "query_metrics" || disc.Capabilities[1].Name != "restart_service" {
		t.Fatalf("unexpected capability order/names: %+v", disc.Capabilities)
	}
	if !disc.Capabilities[1].RequiresApproval || disc.Capabilities[0].RequiresApproval {
		t.Fatalf("unexpected approval flags: %+v", disc.Capabilities)
	}
	if len(disc.Capabilities[0].InputSchema) == 0 {
		t.Fatalf("expected input_schema when include_schemas=true")
	}

	// Filter out approval-required tools.
	safeOnly, err := db.DiscoverCapabilities(ctx, CapabilityDiscoverRequest{
		Entity:                  "checkout-service",
		ExcludeApprovalRequired: true,
	})
	if err != nil {
		t.Fatalf("safe DiscoverCapabilities: %v", err)
	}
	if len(safeOnly.Capabilities) != 1 || safeOnly.Capabilities[0].Name != "query_metrics" {
		t.Fatalf("expected only query_metrics without approval, got %+v", safeOnly.Capabilities)
	}

	// Re-registering query_metrics with narrowed operates_on removes stale Database edge.
	if _, err := db.RegisterWorkflowTool(ctx, WorkflowTool{
		Name:        "query_metrics",
		Kind:        WorkflowToolAPI,
		Effect:      WorkflowEffectRead,
		OperatesOn:  []string{"Service"},
		InputSchema: map[string]any{"type": "object"},
	}); err != nil {
		t.Fatalf("re-register query_metrics: %v", err)
	}
	dbCaps, err := db.DiscoverCapabilities(ctx, CapabilityDiscoverRequest{ObjectType: "Database"})
	if err != nil {
		t.Fatalf("discover Database: %v", err)
	}
	if len(dbCaps.Capabilities) != 1 || dbCaps.Capabilities[0].Name != "vacuum_db" {
		t.Fatalf("expected stale OPERATES_ON edge to Database to be removed, got %+v", dbCaps.Capabilities)
	}
}

func TestCapabilityDiscoveryViaWorkflowMemoryRead(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "cap_wf.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID:         "svc:payments",
		NodeType:   "Service",
		Content:    "payments-service",
		Properties: map[string]any{"name": "payments-service"},
	}); err != nil {
		t.Fatalf("upsert node: %v", err)
	}
	if _, err := db.RegisterWorkflowTool(ctx, WorkflowTool{
		Name:        "fetch_logs",
		Kind:        WorkflowToolAPI,
		Effect:      WorkflowEffectRead,
		OperatesOn:  []string{"Service"},
		InputSchema: map[string]any{"type": "object"},
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}

	if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{
		ID: "cap-aware-plan",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"target": map[string]any{"type": "string"}},
			"required":   []any{"target"},
		},
		Nodes: []WorkflowNode{
			{
				ID:   "plan",
				Kind: WorkflowReasoning,
				Bind: map[string]string{"target": "input.target"},
				Memory: WorkflowMemory{
					Reads: []WorkflowMemoryOp{
						{
							As:   "available_capabilities",
							Op:   "capabilities",
							Args: map[string]any{"entity": "{{input.target}}"},
						},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("save workflow: %v", err)
	}

	inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{
		Workflow: "cap-aware-plan",
		Input:    map[string]any{"target": "payments-service"},
	})
	if err != nil {
		t.Fatalf("start workflow: %v", err)
	}
	claimed, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "planner"})
	if err != nil || len(claimed.Claims) != 1 {
		t.Fatalf("claim: %v (%+v)", err, claimed)
	}
	capsObj, _ := claimed.Claims[0].Input["available_capabilities"].(map[string]any)
	capsList, _ := capsObj["capabilities"].([]any)
	if len(capsList) != 1 {
		t.Fatalf("expected 1 capability in workflow read, got %+v", capsObj)
	}
}
