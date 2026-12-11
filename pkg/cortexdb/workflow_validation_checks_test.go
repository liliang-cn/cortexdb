package cortexdb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkflowValidationAutoChecksVerifyClaimsAndReworks(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "wf_checks.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Seed the vertical knowledge graph: checkout-service deploys_with Kustomize (single-valued).
	saveSingleValuedDeployOntology(t, db)
	tools := db.GraphRAGTools()
	if _, err := tools.UpsertEntities(ctx, ToolUpsertEntitiesRequest{
		Entities: []ToolEntityInput{
			{Name: "checkout-service", Type: "Service"},
			{Name: "Kustomize", Type: "Tool"},
			{Name: "Helm", Type: "Tool"},
		},
	}); err != nil {
		t.Fatalf("UpsertEntities: %v", err)
	}
	if _, err := tools.UpsertRelations(ctx, ToolUpsertRelationsRequest{
		Relations: []ToolRelationInput{
			{From: "checkout-service", To: "Kustomize", Type: "deploys_with"},
		},
	}); err != nil {
		t.Fatalf("UpsertRelations: %v", err)
	}

	// Register a rework policy and a dummy execution tool.
	if _, err := db.SaveWorkflowPolicy(ctx, WorkflowPolicy{
		Name:             "rework-check",
		Mode:             WorkflowSequential,
		OnValidationFail: WorkflowRework,
		MaxRework:        2,
	}); err != nil {
		t.Fatalf("SaveWorkflowPolicy: %v", err)
	}
	if _, err := db.RegisterWorkflowTool(ctx, WorkflowTool{
		Name:        "publish_report",
		Kind:        WorkflowToolAPI,
		Effect:      WorkflowEffectExternal,
		InputSchema: map[string]any{"type": "object"},
	}); err != nil {
		t.Fatalf("RegisterWorkflowTool: %v", err)
	}

	// Define a dual-graph workflow:
	//   diagnose (reasoning) -> verify (validation, auto_validate with verify_claims) -> publish (execution)
	if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{
		ID:     "verified-deploy-check",
		Policy: "rework-check",
		Nodes: []WorkflowNode{
			{
				ID:   "diagnose",
				Kind: WorkflowReasoning,
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []any{"claims"},
					"properties": map[string]any{
						"claims": map[string]any{"type": "array"},
					},
				},
			},
			{
				ID:           "verify",
				Kind:         WorkflowValidation,
				After:        []string{"diagnose"},
				Validates:    []string{"diagnose"},
				RedoFrom:     "diagnose",
				AutoValidate: true,
				Bind:         map[string]string{"claims": "diagnose.output.claims"},
				Checks: []WorkflowGraphCheck{
					{
						Kind: WorkflowCheckVerifyClaims,
						Args: map[string]any{
							"claims": "{{input.claims}}",
						},
					},
				},
			},
			{
				ID:    "publish",
				Kind:  WorkflowExecution,
				After: []string{"verify"},
				Tools: []string{"publish_report"},
			},
		},
	}); err != nil {
		t.Fatalf("SaveWorkflowDefinition: %v", err)
	}

	inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "verified-deploy-check"})
	if err != nil {
		t.Fatalf("StartWorkflow: %v", err)
	}

	// Attempt 1: reasoning node claims checkout-service deploys_with Helm (CONTRADICTED by vertical graph!).
	c1, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w1"})
	if err != nil || len(c1.Claims) != 1 || c1.Claims[0].NodeID != "diagnose" {
		t.Fatalf("claim 1 = %+v, err=%v", c1, err)
	}
	if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{
		InstanceID: inst.ID,
		NodeID:     "diagnose",
		Lease:      c1.Claims[0].Lease,
		Output: map[string]any{
			"claims": []any{
				map[string]any{"subject": "checkout-service", "relation": "deploys_with", "object": "Helm"},
			},
		},
	}); err != nil {
		t.Fatalf("report diagnose 1: %v", err)
	}

	// Next ClaimWorkflowNodes auto-runs verify -> fails deterministically -> triggers rework back to diagnose!
	c2, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w1"})
	if err != nil {
		t.Fatalf("claim 2: %v", err)
	}
	if len(c2.Claims) != 1 || c2.Claims[0].NodeID != "diagnose" {
		t.Fatalf("expected rework back to diagnose after contradicted claim, got %+v", c2)
	}
	if c2.Claims[0].Rework == nil {
		t.Fatalf("expected rework feedback on second diagnose claim, got nil")
	}

	// Attempt 2: reasoning node corrects its claim to Kustomize (SUPPORTED by vertical graph).
	if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{
		InstanceID: inst.ID,
		NodeID:     "diagnose",
		Lease:      c2.Claims[0].Lease,
		Output: map[string]any{
			"claims": []any{
				map[string]any{"subject": "checkout-service", "relation": "deploys_with", "object": "Kustomize"},
			},
		},
	}); err != nil {
		t.Fatalf("report diagnose 2: %v", err)
	}

	// Next ClaimWorkflowNodes auto-runs verify -> passes -> immediately unblocks publish!
	c3, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w1"})
	if err != nil {
		t.Fatalf("claim 3: %v", err)
	}
	if len(c3.Claims) != 1 || c3.Claims[0].NodeID != "publish" {
		t.Fatalf("expected publish after verify passed, got %+v", c3)
	}
}

func TestWorkflowValidationAutoChecksAgainstSources(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "wf_sources.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: "doc-sla",
		Title:       "SLA Spec",
		Content:     "Checkout service latency SLO is 250ms at p99.",
	}); err != nil {
		t.Fatalf("SaveKnowledge: %v", err)
	}

	if _, err := db.SaveWorkflowPolicy(ctx, WorkflowPolicy{
		Name:             "rework-src",
		Mode:             WorkflowSequential,
		OnValidationFail: WorkflowRework,
		MaxRework:        2,
	}); err != nil {
		t.Fatalf("SaveWorkflowPolicy: %v", err)
	}

	if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{
		ID:     "sourced-answer",
		Policy: "rework-src",
		Nodes: []WorkflowNode{
			{
				ID:   "draft",
				Kind: WorkflowReasoning,
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []any{"sentences"},
					"properties": map[string]any{
						"sentences": map[string]any{"type": "array"},
					},
				},
			},
			{
				ID:           "check_src",
				Kind:         WorkflowValidation,
				After:        []string{"draft"},
				Validates:    []string{"draft"},
				AutoValidate: true,
				Bind:         map[string]string{"sentences": "draft.output.sentences"},
				Checks: []WorkflowGraphCheck{
					{
						Kind: WorkflowCheckSources,
						Args: map[string]any{"sentences": "{{input.sentences}}"},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("SaveWorkflowDefinition: %v", err)
	}

	inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "sourced-answer"})
	if err != nil {
		t.Fatalf("StartWorkflow: %v", err)
	}

	// Wrong number (999ms) -> auto-validation fails -> rework!
	c1, _ := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w1"})
	_, _ = db.ReportWorkflowNode(ctx, WorkflowReportRequest{
		InstanceID: inst.ID, NodeID: "draft", Lease: c1.Claims[0].Lease,
		Output: map[string]any{
			"sentences": []any{
				map[string]any{"text": "Latency SLO is 999ms.", "sources": []any{"doc-sla"}},
			},
		},
	})
	c2, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w1"})
	if err != nil || len(c2.Claims) != 1 || c2.Claims[0].NodeID != "draft" || c2.Claims[0].Rework == nil {
		t.Fatalf("expected rework on unsupported number 999ms, got %+v err=%v", c2, err)
	}

	// Correct number (250ms) -> auto-validation passes -> instance completes!
	_, _ = db.ReportWorkflowNode(ctx, WorkflowReportRequest{
		InstanceID: inst.ID, NodeID: "draft", Lease: c2.Claims[0].Lease,
		Output: map[string]any{
			"sentences": []any{
				map[string]any{"text": "Latency SLO is 250ms.", "sources": []any{"doc-sla"}},
			},
		},
	})
	c3, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w1"})
	if err != nil {
		t.Fatalf("claim 3: %v", err)
	}
	if c3.Status != WorkflowInstanceCompleted {
		t.Fatalf("expected completed instance after check_sources passed, got status=%q (%+v)", c3.Status, c3)
	}

	// Confirm check_sources rejection message was recorded in rework reason.
	if reason, _ := c2.Claims[0].Rework["reason"].(string); !strings.Contains(reason, "999") {
		t.Errorf("expected failure reason mentioning 999 in rework payload, got %+v", c2.Claims[0].Rework)
	}
}
