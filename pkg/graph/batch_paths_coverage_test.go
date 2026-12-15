package graph

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

func TestGraphBatchAndFlowPathsAndChangeFeed(t *testing.T) {
	ctx := context.Background()
	vecStore, err := core.New(filepath.Join(t.TempDir(), "batch_paths.db"), 0)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer func() { _ = vecStore.Close() }()
	if err := vecStore.Init(ctx); err != nil {
		t.Fatalf("vecStore.Init: %v", err)
	}

	store := NewGraphStore(vecStore)
	if err := store.InitGraphSchema(ctx); err != nil {
		t.Fatalf("InitGraphSchema: %v", err)
	}

	// Empty batches return cleanly.
	if res, err := store.UpsertNodesBatch(ctx, nil); err != nil || res.SuccessCount != 0 {
		t.Fatalf("empty UpsertNodesBatch: res=%+v err=%v", res, err)
	}
	if res, err := store.DeleteNodesBatch(ctx, nil); err != nil || res.SuccessCount != 0 {
		t.Fatalf("empty DeleteNodesBatch: res=%+v err=%v", res, err)
	}
	if res, err := store.UpsertEdgesBatch(ctx, nil); err != nil || res.SuccessCount != 0 {
		t.Fatalf("empty UpsertEdgesBatch: res=%+v err=%v", res, err)
	}
	if res, err := store.DeleteEdgesBatch(ctx, nil); err != nil || res.SuccessCount != 0 {
		t.Fatalf("empty DeleteEdgesBatch: res=%+v err=%v", res, err)
	}
	if m, err := store.GetNodesBatch(ctx, nil); err != nil || len(m) != 0 {
		t.Fatalf("empty GetNodesBatch: len=%d err=%v", len(m), err)
	}
	if m, err := store.GetEdgesBatch(ctx, nil); err != nil || len(m) != 0 {
		t.Fatalf("empty GetEdgesBatch: len=%d err=%v", len(m), err)
	}

	// Upsert nodes + edges in batch.
	nodes := []*GraphNode{
		{ID: "n1", NodeType: "person", Content: "Alice", Vector: []float32{1, 0}, Properties: map[string]any{"name": "Alice"}},
		{ID: "n2", NodeType: "service", Content: "Checkout", Vector: []float32{0.8, 0.2}, Properties: map[string]any{"name": "Checkout"}},
		{ID: "n3", NodeType: "database", Content: "PaymentsDB", Vector: []float32{0, 1}, Properties: map[string]any{"name": "PaymentsDB"}},
		{ID: "n4", NodeType: "service", Content: "Billing", Properties: map[string]any{"name": "Billing"}},
	}
	nRes, err := store.UpsertNodesBatch(ctx, nodes)
	if err != nil || nRes.SuccessCount != 4 || nRes.Err() != nil {
		t.Fatalf("UpsertNodesBatch: res=%+v err=%v", nRes, err)
	}

	edges := []*GraphEdge{
		{ID: "e1", FromNodeID: "n1", ToNodeID: "n2", EdgeType: "owns", Weight: 0.9},
		{ID: "e2", FromNodeID: "n2", ToNodeID: "n3", EdgeType: "depends_on", Weight: 0.8},
		{ID: "e3", FromNodeID: "n1", ToNodeID: "n4", EdgeType: "owns", Weight: 0.5},
		{ID: "e4", FromNodeID: "n4", ToNodeID: "n3", EdgeType: "depends_on", Weight: 0.4},
	}
	eRes, err := store.UpsertEdgesBatch(ctx, edges)
	if err != nil || eRes.SuccessCount != 4 {
		t.Fatalf("UpsertEdgesBatch: res=%+v err=%v", eRes, err)
	}

	gotNodes, err := store.GetNodesBatch(ctx, []string{"n1", "n2", "n3", "missing"})
	if err != nil || len(gotNodes) != 3 {
		t.Fatalf("GetNodesBatch: len=%d err=%v", len(gotNodes), err)
	}
	gotEdges, err := store.GetEdgesBatch(ctx, []string{"e1", "e2", "missing"})
	if err != nil || len(gotEdges) != 2 {
		t.Fatalf("GetEdgesBatch: len=%d err=%v", len(gotEdges), err)
	}

	// Flow-scored SearchPaths (covers computePathFlowResources & scoreFlowPath) + reliability_asc + error branches.
	flowRes, err := store.SearchPaths(ctx, []string{"n1", "n3"}, PathSearchOptions{
		MaxDepth:       3,
		ScoringMode:    PathScoringFlow,
		Order:          PathOrderReliabilityAsc,
		UseEdgeWeights: true,
		Alpha:          0.85,
		FlowThreshold:  0.001,
		Direction:      "out",
	})
	if err != nil || len(flowRes.Paths) == 0 {
		t.Fatalf("SearchPaths flow: res=%+v err=%v", flowRes, err)
	}
	// Open single-seed flow search.
	if _, err := store.SearchPaths(ctx, []string{"n1"}, PathSearchOptions{
		MaxDepth:    2,
		ScoringMode: PathScoringFlow,
		Direction:   "both",
	}); err != nil {
		t.Fatalf("SearchPaths flow single-seed: %v", err)
	}
	if _, err := store.SearchPaths(ctx, []string{"n1"}, PathSearchOptions{Direction: "bogus"}); err == nil {
		t.Errorf("expected invalid direction error")
	}
	if _, err := store.SearchPaths(ctx, []string{"n1"}, PathSearchOptions{ScoringMode: "bogus"}); err == nil {
		t.Errorf("expected invalid scoring_mode error")
	}
	if _, err := store.SearchPaths(ctx, []string{"n1"}, PathSearchOptions{Order: "bogus"}); err == nil {
		t.Errorf("expected invalid order error")
	}

	// ExecuteBatch with mixed upsert & delete nodes/edges.
	if res, err := store.ExecuteBatch(ctx, nil); err != nil || res == nil {
		t.Fatalf("ExecuteBatch(nil): res=%+v err=%v", res, err)
	}
	execRes, err := store.ExecuteBatch(ctx, &BatchGraphOperation{
		NodeUpserts: []*GraphNode{
			{ID: "n5", NodeType: "service", Content: "TempSvc"},
		},
		EdgeUpserts: []*GraphEdge{
			{ID: "e5", FromNodeID: "n1", ToNodeID: "n5", EdgeType: "calls", Weight: 0.7},
		},
		EdgeDeletes: []string{"e4"},
		NodeDeletes: []string{"n4"},
	})
	if err != nil || execRes == nil || execRes.SuccessCount == 0 {
		t.Fatalf("ExecuteBatch: res=%+v err=%v", execRes, err)
	}

	// DeleteEdgesBatch & DeleteNodesBatch standalone.
	deRes, err := store.DeleteEdgesBatch(ctx, []string{"e5", "nonexistent-edge"})
	if err != nil || deRes.SuccessCount < 1 {
		t.Fatalf("DeleteEdgesBatch: res=%+v err=%v", deRes, err)
	}
	dnRes, err := store.DeleteNodesBatch(ctx, []string{"n5", "nonexistent-node"})
	if err != nil || dnRes.SuccessCount < 1 {
		t.Fatalf("DeleteNodesBatch: res=%+v err=%v", dnRes, err)
	}

	// BatchResult.Err() non-empty branch.
	br := &BatchResult{FailedCount: 1, Errors: []error{errors.New("boom")}}
	if br.Err() == nil {
		t.Errorf("expected non-nil BatchResult.Err()")
	}

	// ChangeFeed enable + disable + ChangesPrunedError.Error()/Unwrap().
	if err := store.EnsureChangeFeed(ctx); err != nil {
		t.Fatalf("EnsureChangeFeed: %v", err)
	}
	if err := store.DisableChangeFeed(ctx); err != nil {
		t.Fatalf("DisableChangeFeed: %v", err)
	}
	cpErr := &ChangesPrunedError{After: 1, PrunedThrough: 10}
	if cpErr.Error() == "" || !errors.Is(cpErr, ErrChangesPruned) {
		t.Errorf("unexpected ChangesPrunedError: %v", cpErr)
	}
}
