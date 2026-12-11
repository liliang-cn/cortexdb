package cortexdb

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func TestDualGraphTemplatesInstallAndRun(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "templates.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	list := ListDualGraphTemplates()
	if len(list) != 3 {
		t.Fatalf("expected 3 built-in templates, got %d", len(list))
	}

	// Install all three templates cleanly.
	for _, tmpl := range list {
		resp, err := db.InstallDualGraphTemplate(ctx, DualGraphTemplateInstallRequest{
			Template:         tmpl.Name,
			ActivateOntology: tmpl.Name == "incident_triage",
		})
		if err != nil {
			t.Fatalf("install template %s: %v", tmpl.Name, err)
		}
		if resp.WorkflowID == "" || resp.WorkflowVersion != 1 || len(resp.Tools) == 0 {
			t.Fatalf("unexpected install response for %s: %+v", tmpl.Name, resp)
		}
		if resp.OntologySchemaID == "" || resp.OntologyVersion != 1 {
			t.Fatalf("expected ontology installed for %s: %+v", tmpl.Name, resp)
		}
	}

	// Seed a Service node and verify incident_triage capabilities + end-to-end start & parallel claim.
	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID:         "svc:checkout",
		NodeType:   "Service",
		Content:    "checkout-service",
		Properties: map[string]any{"name": "checkout-service", "env": "prod"},
	}); err != nil {
		t.Fatalf("upsert checkout service: %v", err)
	}
	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID:         "env:prod",
		NodeType:   "Environment",
		Content:    "prod",
		Properties: map[string]any{"name": "prod", "env": "prod"},
	}); err != nil {
		t.Fatalf("upsert prod env: %v", err)
	}
	if err := db.Graph().UpsertEdge(ctx, &graph.GraphEdge{
		ID:         "e:checkout-prod",
		FromNodeID: "svc:checkout",
		ToNodeID:   "env:prod",
		EdgeType:   "DEPLOYED_TO",
	}); err != nil {
		t.Fatalf("upsert edge: %v", err)
	}

	// Capability discovery via vertical graph finds incident_triage Service tools.
	caps, err := db.DiscoverCapabilities(ctx, CapabilityDiscoverRequest{Entity: "checkout-service"})
	if err != nil {
		t.Fatalf("DiscoverCapabilities: %v", err)
	}
	capNames := map[string]bool{}
	for _, c := range caps.Capabilities {
		capNames[c.Name] = true
	}
	for _, want := range []string{"query_metrics", "run_diagnostic", "execute_runbook"} {
		if !capNames[want] {
			t.Fatalf("expected capability %s for Service, got %+v", want, capNames)
		}
	}

	// Start incident-triage workflow and claim parallel root nodes (gather_context & collect_signals).
	inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{
		Workflow: "incident-triage",
		Input: map[string]any{
			"incident_id": "inc-42",
			"service_id":  "svc:checkout",
			"env":         "prod",
		},
	})
	if err != nil {
		t.Fatalf("start incident-triage: %v", err)
	}
	claimed, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{
		InstanceID: inst.ID,
		Worker:     "sre-agent",
		Max:        2,
	})
	if err != nil {
		t.Fatalf("claim incident-triage: %v", err)
	}
	if len(claimed.Claims) != 2 {
		t.Fatalf("expected 2 parallel root claims (gather_context, collect_signals), got %d (%+v)", len(claimed.Claims), claimed)
	}

	// Verify prefix support works without colliding.
	prefixed, err := db.InstallDualGraphTemplate(ctx, DualGraphTemplateInstallRequest{
		Template:     "change_impact",
		Prefix:       "team_a",
		SkipOntology: true,
	})
	if err != nil {
		t.Fatalf("install prefixed template: %v", err)
	}
	if prefixed.WorkflowID != "team_a_change-impact" || prefixed.OntologySchemaID != "" {
		t.Fatalf("unexpected prefixed install: %+v", prefixed)
	}

	// Verify claim/sentence array item schemas are strictly typed for structured LLM outputs.
	wf, err := db.GetWorkflowDefinition(ctx, "incident-triage")
	if err != nil {
		t.Fatalf("get incident-triage: %v", err)
	}
	var diagNode *WorkflowNode
	for i := range wf.Nodes {
		if wf.Nodes[i].ID == "diagnose" {
			diagNode = &wf.Nodes[i]
			break
		}
	}
	if diagNode == nil {
		t.Fatalf("missing diagnose node")
	}
	props, _ := diagNode.OutputSchema["properties"].(map[string]any)
	claimsProp, _ := props["claims"].(map[string]any)
	items, _ := claimsProp["items"].(map[string]any)
	itemProps, _ := items["properties"].(map[string]any)
	for _, field := range []string{"subject", "relation", "object"} {
		if _, ok := itemProps[field]; !ok {
			t.Fatalf("expected claims.items.properties.%s in incident-triage diagnose schema, got %+v", field, claimsProp)
		}
	}
}
