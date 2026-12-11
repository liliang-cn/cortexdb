package cortexdb

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func TestFlowPathScoringHubPruningAndPromptTailOrder(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "flow_paths.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Build two paths from A to B:
	// 1. Clean direct 2-hop path: A -> CleanMid -> B (CleanMid has degree 2)
	// 2. Noisy hub 2-hop path:    A -> Hub -> B, where Hub has 20 distractor edges.
	nodes := []*graph.GraphNode{
		{ID: "entity:a", NodeType: "Service", Content: "svc-a", Properties: map[string]any{"name": "svc-a"}},
		{ID: "entity:b", NodeType: "Service", Content: "svc-b", Properties: map[string]any{"name": "svc-b"}},
		{ID: "entity:clean", NodeType: "Library", Content: "clean-mid", Properties: map[string]any{"name": "clean-mid"}},
		{ID: "entity:hub", NodeType: "Library", Content: "noisy-hub", Properties: map[string]any{"name": "noisy-hub"}},
	}
	edges := []*graph.GraphEdge{
		{ID: "e1", FromNodeID: "entity:a", ToNodeID: "entity:clean", EdgeType: "DEPENDS_ON", Weight: 1},
		{ID: "e2", FromNodeID: "entity:clean", ToNodeID: "entity:b", EdgeType: "DEPENDS_ON", Weight: 1},
		{ID: "e3", FromNodeID: "entity:a", ToNodeID: "entity:hub", EdgeType: "DEPENDS_ON", Weight: 1},
		{ID: "e4", FromNodeID: "entity:hub", ToNodeID: "entity:b", EdgeType: "DEPENDS_ON", Weight: 1},
	}
	for i := 0; i < 20; i++ {
		id := "entity:noise_" + string(rune('a'+i))
		nodes = append(nodes, &graph.GraphNode{ID: id, NodeType: "Service", Content: id, Properties: map[string]any{"name": id}})
		edges = append(edges, &graph.GraphEdge{ID: "en_" + string(rune('a'+i)), FromNodeID: "entity:hub", ToNodeID: id, EdgeType: "DEPENDS_ON", Weight: 1})
	}
	for _, n := range nodes {
		if err := db.Graph().UpsertNode(ctx, n); err != nil {
			t.Fatalf("upsert node %s: %v", n.ID, err)
		}
	}
	for _, e := range edges {
		if err := db.Graph().UpsertEdge(ctx, e); err != nil {
			t.Fatalf("upsert edge %s: %v", e.ID, err)
		}
	}

	// Flow scoring with score_desc should rank the clean path above the noisy hub path.
	descResp, err := db.SearchPaths(ctx, ToolSearchPathsRequest{
		NodeIDs:       []string{"entity:a", "entity:b"},
		MaxDepth:      3,
		ScoringMode:   graph.PathScoringFlow,
		Alpha:         0.8,
		FlowThreshold: 0.01,
		Order:         graph.PathOrderScoreDesc,
	})
	if err != nil {
		t.Fatalf("search paths flow desc: %v", err)
	}
	if len(descResp.Paths) != 2 {
		t.Fatalf("expected 2 paths, got %d", len(descResp.Paths))
	}
	if descResp.Paths[0].Edges[0].To != "entity:clean" {
		t.Fatalf("expected clean path ranked first under flow scoring, got %+v", descResp.Paths[0].Edges)
	}
	if descResp.Paths[0].Score <= descResp.Paths[1].Score {
		t.Fatalf("expected clean path score (%.4f) > hub path score (%.4f)", descResp.Paths[0].Score, descResp.Paths[1].Score)
	}

	// reliability_asc puts the highest-reliability path at the end (prompt tail).
	ascResp, err := db.SearchPaths(ctx, ToolSearchPathsRequest{
		NodeIDs:       []string{"entity:a", "entity:b"},
		MaxDepth:      3,
		ScoringMode:   graph.PathScoringFlow,
		Alpha:         0.8,
		FlowThreshold: 0.01,
		Order:         graph.PathOrderReliabilityAsc,
	})
	if err != nil {
		t.Fatalf("search paths flow asc: %v", err)
	}
	if len(ascResp.Paths) != 2 || ascResp.Paths[1].Edges[0].To != "entity:clean" {
		t.Fatalf("expected clean path at prompt tail under reliability_asc, got %+v", ascResp.Paths)
	}

	// Verify workflow memory.reads op="paths" injects SearchPaths output on claim.
	if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{
		ID: "path_read_wf",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"from": map[string]any{"type": "string"},
				"to":   map[string]any{"type": "string"},
			},
			"required": []string{"from", "to"},
		},
		Nodes: []WorkflowNode{
			{
				ID:   "investigate",
				Kind: WorkflowReasoning,
				Bind: map[string]string{"from": "input.from", "to": "input.to"},
				Memory: WorkflowMemory{
					Reads: []WorkflowMemoryOp{
						{
							Op: "paths",
							As: "dep_paths",
							Args: map[string]any{
								"node_ids":     []any{"{{input.from}}", "{{input.to}}"},
								"scoring_mode": "flow",
								"order":        "reliability_asc",
							},
						},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("save path_read_wf: %v", err)
	}
	inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{
		Workflow: "path_read_wf",
		Input:    map[string]any{"from": "entity:a", "to": "entity:b"},
	})
	if err != nil {
		t.Fatalf("start path_read_wf: %v", err)
	}
	claimed, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w", Max: 1})
	if err != nil || len(claimed.Claims) != 1 {
		t.Fatalf("claim path_read_wf: %v (%d)", err, len(claimed.Claims))
	}
	raw, _ := json.Marshal(claimed.Claims[0].Input["dep_paths"])
	var parsed ToolSearchPathsResponse
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Paths) != 2 {
		t.Fatalf("expected 2 paths injected via memory.reads op=paths, got %s", string(raw))
	}
}

func TestWorkflowForkContinuePartialAndExecutionCostStats(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "fork_cost.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Save policy with OnReworkExhausted=continue_partial and DeadlineMS.
	if _, err := db.SaveWorkflowPolicy(ctx, WorkflowPolicy{
		Name:              "partial_rework",
		Mode:              WorkflowSequential,
		OnValidationFail:  WorkflowRework,
		MaxRework:         1,
		OnReworkExhausted: WorkflowContinuePartial,
		DeadlineMS:        30000,
	}); err != nil {
		t.Fatalf("save policy: %v", err)
	}

	thinkOff := false
	if _, err := db.SaveWorkflowDefinition(ctx, WorkflowDefinition{
		ID:     "resilient_wf",
		Policy: "partial_rework",
		Nodes: []WorkflowNode{
			{
				ID:        "draft",
				Kind:      WorkflowReasoning,
				ModelTier: "fast",
				Thinking:  &thinkOff,
				BudgetMS:  5000,
				Cascade: []WorkflowCascadeTier{
					{Model: "model-fast", Tier: "fast", MinConfidence: 0.8},
					{Model: "model-strong", Tier: "frontier"},
				},
				OutputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{"text": map[string]any{"type": "string"}},
					"required":   []string{"text"},
				},
			},
			{
				ID:        "check",
				Kind:      WorkflowValidation,
				After:     []string{"draft"},
				Validates: []string{"draft"},
			},
			{
				ID:    "finalize",
				Kind:  WorkflowReasoning,
				After: []string{"check"},
				Bind:  map[string]string{"draft_text": "draft.output.text"},
				OutputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{"final": map[string]any{"type": "string"}},
					"required":   []string{"final"},
				},
			},
		},
	}); err != nil {
		t.Fatalf("save workflow: %v", err)
	}

	inst, err := db.StartWorkflow(ctx, WorkflowStartRequest{Workflow: "resilient_wf"})
	if err != nil {
		t.Fatalf("start workflow: %v", err)
	}

	// Attempt 1: draft runs -> check fails (triggers rework 1) -> draft runs again -> check fails again -> continue_partial lets finalize run!
	for attempt := 1; attempt <= 2; attempt++ {
		c, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w", Max: 1})
		if err != nil || len(c.Claims) != 1 || c.Claims[0].NodeID != "draft" {
			t.Fatalf("claim draft %d: err=%v claims=%+v", attempt, err, c.Claims)
		}
		if c.Claims[0].Thinking == nil || *c.Claims[0].Thinking != false || len(c.Claims[0].Cascade) != 2 || c.Claims[0].DeadlineMS != 30000 {
			t.Fatalf("expected routing/budget fields on claim, got %+v", c.Claims[0])
		}
		modelID := "model-fast"
		esc := 0
		cost := 0.002
		if attempt == 2 {
			modelID = "model-strong"
			esc = 1
			cost = 0.02
		}
		if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{
			InstanceID:  inst.ID,
			NodeID:      "draft",
			Lease:       c.Claims[0].Lease,
			Output:      map[string]any{"text": "v" + string(rune('0'+attempt))},
			Tokens:      500,
			CostUSD:     cost,
			ModelID:     modelID,
			Escalations: esc,
		}); err != nil {
			t.Fatalf("report draft %d: %v", attempt, err)
		}

		vc, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w", Max: 1})
		if err != nil || len(vc.Claims) != 1 || vc.Claims[0].NodeID != "check" {
			t.Fatalf("claim check %d: err=%v claims=%+v", attempt, err, vc.Claims)
		}
		fail := false
		if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{
			InstanceID: inst.ID,
			NodeID:     "check",
			Lease:      vc.Claims[0].Lease,
			Passed:     &fail,
			Reason:     "still partial",
		}); err != nil {
			t.Fatalf("report check %d: %v", attempt, err)
		}
	}

	// Rework is now exhausted: under continue_partial, finalize should be claimable!
	fc, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w", Max: 1})
	if err != nil || len(fc.Claims) != 1 || fc.Claims[0].NodeID != "finalize" {
		t.Fatalf("expected finalize claimable after continue_partial, got err=%v claims=%+v", err, fc.Claims)
	}
	if _, err := db.ReportWorkflowNode(ctx, WorkflowReportRequest{
		InstanceID: inst.ID,
		NodeID:     "finalize",
		Lease:      fc.Claims[0].Lease,
		Output:     map[string]any{"final": "partial-ok"},
		Tokens:     200,
		CostUSD:    0.001,
		ModelID:    "model-fast",
	}); err != nil {
		t.Fatalf("report finalize: %v", err)
	}

	doneInst, err := db.GetWorkflowInstance(ctx, inst.ID)
	if err != nil || doneInst.Status != WorkflowInstanceCompleted {
		t.Fatalf("expected completed instance, got status=%s err=%v", doneInst.Status, err)
	}

	// Fork from "finalize": draft and check stay done, only finalize runs again!
	forked, err := db.ForkWorkflowFromNode(ctx, WorkflowForkRequest{
		SourceInstanceID: inst.ID,
		FromNodeID:       "finalize",
		Reason:           "updated finalizer prompt",
	})
	if err != nil {
		t.Fatalf("fork workflow: %v", err)
	}
	if forked.Status != WorkflowInstanceRunning {
		t.Fatalf("expected forked instance running, got %s", forked.Status)
	}
	forkClaim, err := db.ClaimWorkflowNodes(ctx, WorkflowClaimRequest{InstanceID: forked.ID, Worker: "w", Max: 1})
	if err != nil || len(forkClaim.Claims) != 1 || forkClaim.Claims[0].NodeID != "finalize" {
		t.Fatalf("expected fork to resume at finalize, got err=%v claims=%+v", err, forkClaim.Claims)
	}
	if forkClaim.Claims[0].Input["draft_text"] != "v2" {
		t.Fatalf("expected ancestor output draft_text=v2 preserved in fork, got %+v", forkClaim.Claims[0].Input)
	}
	if forkClaim.Claims[0].Rework["reason"] != "updated finalizer prompt" {
		t.Fatalf("expected fork reason attached as rework context, got %+v", forkClaim.Claims[0].Rework)
	}

	// Mirror execution graph and verify ExecutionCostStats!
	if err := db.MirrorWorkflow(ctx, inst.ID); err != nil {
		t.Fatalf("mirror workflow: %v", err)
	}
	stats, err := db.ExecutionCostStats(ctx, ExecutionCostStatsRequest{Kind: StepKindLLMCall})
	if err != nil {
		t.Fatalf("execution cost stats: %v", err)
	}
	if stats.TotalCalls < 3 || stats.TotalCostUSD <= 0.02 || stats.CostPerSuccessUSD <= 0 || stats.TotalEscalations != 1 {
		t.Fatalf("unexpected cost stats: %+v", stats)
	}
	// Verify toolbox dispatch for execution_cost_stats.
	if _, err := db.GraphRAGTools().Call(ctx, "execution_cost_stats", json.RawMessage(`{"kind":"LLMCall"}`)); err != nil {
		t.Fatalf("toolbox execution_cost_stats: %v", err)
	}
}
