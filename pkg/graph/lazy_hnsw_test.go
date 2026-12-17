package graph

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

func openGraphOnPath(t *testing.T, dbPath string) (*core.SQLiteStore, *GraphStore) {
	t.Helper()
	ctx := context.Background()
	store, err := core.New(dbPath, 4)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	if err := store.Init(ctx); err != nil {
		_ = store.Close()
		t.Fatalf("store.Init: %v", err)
	}
	g := NewGraphStore(store)
	if err := g.InitGraphSchema(ctx); err != nil {
		_ = store.Close()
		t.Fatalf("InitGraphSchema: %v", err)
	}
	return store, g
}

func TestLazyNodeHNSWZeroStartupCostAndVectorlessSkip(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lazy_zero.db")
	store, g := openGraphOnPath(t, dbPath)
	defer func() { _ = store.Close() }()

	// Upsert both vectorized and vectorless nodes.
	for _, n := range []*GraphNode{
		{ID: "v:a", NodeType: "Doc", Content: "a", Vector: []float32{1, 0, 0, 0}},
		{ID: "v:b", NodeType: "Doc", Content: "b", Vector: []float32{0.98, 0.2, 0, 0}},
		{ID: "s:x", NodeType: "Entity", Content: "x"},
		{ID: "s:y", NodeType: "Entity", Content: "y"},
		{ID: "s:hub1", NodeType: "Entity", Content: "h1"},
		{ID: "s:hub2", NodeType: "Entity", Content: "h2"},
	} {
		if err := g.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode %s: %v", n.ID, err)
		}
	}
	for _, e := range []*GraphEdge{
		{ID: "e1", FromNodeID: "s:x", ToNodeID: "s:hub1", EdgeType: "LINK", Weight: 1},
		{ID: "e2", FromNodeID: "s:x", ToNodeID: "s:hub2", EdgeType: "LINK", Weight: 1},
		{ID: "e3", FromNodeID: "s:y", ToNodeID: "s:hub1", EdgeType: "LINK", Weight: 1},
		{ID: "e4", FromNodeID: "s:y", ToNodeID: "s:hub2", EdgeType: "LINK", Weight: 1},
	} {
		if err := g.UpsertEdge(ctx, e); err != nil {
			t.Fatalf("UpsertEdge %s: %v", e.ID, err)
		}
	}

	// Zero startup cost: HNSW must remain nil after open and writes.
	if g.currentHNSW() != nil {
		t.Fatalf("expected lazy HNSW to stay nil before any vector graph query")
	}

	// Structural-only PredictEdges on a vectorless node must NOT trigger HNSW build.
	preds, err := g.PredictEdges(ctx, "s:x", 5)
	if err != nil {
		t.Fatalf("PredictEdges vectorless: %v", err)
	}
	if len(preds) != 1 || preds[0].ToNodeID != "s:y" || preds[0].Method != "combined" {
		t.Fatalf("expected structural prediction s:y, got %+v", preds)
	}
	if g.currentHNSW() != nil {
		t.Fatalf("expected vectorless PredictEdges not to build node HNSW")
	}

	// First vector PredictEdges lazily builds HNSW with only the 2 vectorized nodes.
	vPreds, err := g.PredictEdges(ctx, "v:a", 5)
	if err != nil {
		t.Fatalf("PredictEdges vectorized: %v", err)
	}
	if len(vPreds) != 1 || vPreds[0].ToNodeID != "v:b" {
		t.Fatalf("expected vector prediction v:b, got %+v", vPreds)
	}
	idx := g.currentHNSW()
	if idx == nil || idx.index.Count() != 2 {
		t.Fatalf("expected lazy HNSW with 2 vectorized nodes, got %+v", idx)
	}
}

func TestLazyNodeHNSWHotInProcessAndCrossProcessInvalidation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lazy_xproc.db")
	storeA, gA := openGraphOnPath(t, dbPath)
	defer func() { _ = storeA.Close() }()
	storeB, gB := openGraphOnPath(t, dbPath)
	defer func() { _ = storeB.Close() }()

	if err := gA.UpsertNode(ctx, &GraphNode{ID: "n:seed", NodeType: "Doc", Content: "seed", Vector: []float32{1, 0, 0, 0}}); err != nil {
		t.Fatalf("upsert seed: %v", err)
	}
	if err := gA.UpsertNode(ctx, &GraphNode{ID: "n:old", NodeType: "Doc", Content: "old", Vector: []float32{0.9, 0.1, 0, 0}}); err != nil {
		t.Fatalf("upsert old: %v", err)
	}

	// Trigger lazy build on storeA.
	hits, err := gA.HybridSearch(ctx, &HybridQuery{Vector: []float32{1, 0, 0, 0}, TopK: 5})
	if err != nil || len(hits) != 2 {
		t.Fatalf("initial HybridSearch: err=%v len=%d", err, len(hits))
	}
	firstIdx := gA.currentHNSW()
	if firstIdx == nil {
		t.Fatalf("expected lazy HNSW built on storeA")
	}

	// In-process UpsertNode updates the existing lazy HNSW in place (no rebuild).
	if err := gA.UpsertNode(ctx, &GraphNode{ID: "n:inproc", NodeType: "Doc", Content: "inproc", Vector: []float32{0.95, 0.05, 0, 0}}); err != nil {
		t.Fatalf("in-process upsert: %v", err)
	}
	hits2, err := gA.HybridSearch(ctx, &HybridQuery{Vector: []float32{1, 0, 0, 0}, TopK: 5})
	if err != nil || len(hits2) != 3 {
		t.Fatalf("post in-process HybridSearch: err=%v len=%d", err, len(hits2))
	}
	if gA.currentHNSW() != firstIdx {
		t.Fatalf("expected in-process upsert to keep lazy HNSW hot without rebuilding")
	}

	// Cross-process write via storeB: insert new close neighbor + delete n:old.
	if err := gB.UpsertNode(ctx, &GraphNode{ID: "n:external", NodeType: "Doc", Content: "ext", Vector: []float32{0.99, 0.01, 0, 0}}); err != nil {
		t.Fatalf("external upsert: %v", err)
	}
	if err := gB.DeleteNode(ctx, "n:old"); err != nil {
		t.Fatalf("external delete: %v", err)
	}

	// storeA must read the external writes from the change log: see n:external, and drop n:old.
	preds, err := gA.PredictEdges(ctx, "n:seed", 5)
	if err != nil {
		t.Fatalf("PredictEdges after external writes: %v", err)
	}
	if gA.currentHNSW() != firstIdx {
		t.Fatalf("expected the external writes to be applied to the index, not to rebuild it")
	}
	var sawExternal, sawOld bool
	for _, p := range preds {
		if p.ToNodeID == "n:external" {
			sawExternal = true
		}
		if p.ToNodeID == "n:old" {
			sawOld = true
		}
	}
	if !sawExternal || sawOld {
		t.Fatalf("expected n:external present and n:old absent after cross-process sync, got %+v", preds)
	}
}

func TestPredictEdgesScaleAndWalkIndexPlans(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lazy_scale.db")
	store, g := openGraphOnPath(t, dbPath)
	defer func() { _ = store.Close() }()

	// Verify 1-hop and 2-hop edge queries in PredictEdges use covering walk indexes.
	for _, tc := range []struct {
		query string
		want  string
		args  []any
	}{
		{`SELECT to_node_id FROM graph_edges WHERE from_node_id = ?`, "idx_edges_walk_from", []any{"n:0"}},
		{`SELECT from_node_id FROM graph_edges WHERE to_node_id = ?`, "idx_edges_walk_to", []any{"n:0"}},
		{`SELECT from_node_id, to_node_id FROM graph_edges WHERE from_node_id IN (?, ?)`, "idx_edges_walk_from", []any{"n:1", "n:2"}},
		{`SELECT to_node_id, from_node_id FROM graph_edges WHERE to_node_id IN (?, ?)`, "idx_edges_walk_to", []any{"n:1", "n:2"}},
	} {
		rows, err := g.query(ctx, "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
		if err != nil {
			t.Fatalf("explain %q: %v", tc.query, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		joined := strings.Join(plan, "\n")
		if !strings.Contains(joined, tc.want) {
			t.Errorf("expected %s in plan for %q:\n%s", tc.want, tc.query, joined)
		}
	}

	// Seed 200 nodes distributed around the unit circle plus a near-twin of node 0.
	const total = 200
	for i := 0; i < total; i++ {
		angle := float64(i) * (2 * math.Pi / float64(total))
		vec := []float32{float32(math.Cos(angle)), float32(math.Sin(angle)), 0, 0}
		if err := g.UpsertNode(ctx, &GraphNode{
			ID:       fmt.Sprintf("n:%d", i),
			NodeType: "Doc",
			Content:  fmt.Sprintf("doc %d", i),
			Vector:   vec,
		}); err != nil {
			t.Fatalf("upsert %d: %v", i, err)
		}
	}
	if err := g.UpsertNode(ctx, &GraphNode{
		ID:       "n:twin",
		NodeType: "Doc",
		Content:  "near twin",
		Vector:   []float32{0.999, 0.04, 0, 0},
	}); err != nil {
		t.Fatalf("upsert twin: %v", err)
	}

	preds, err := g.PredictEdges(ctx, "n:0", 5)
	if err != nil {
		t.Fatalf("PredictEdges scale: %v", err)
	}
	if len(preds) == 0 {
		t.Fatalf("expected vector predictions on 200-node graph")
	}
	var foundTwin bool
	for _, p := range preds {
		if p.ToNodeID == "n:twin" {
			foundTwin = true
		}
	}
	if !foundTwin {
		t.Fatalf("expected n:twin in top predictions, got %+v", preds)
	}
}

func TestSimpleHNSWEdgeCasesAndHNSWSearch(t *testing.T) {
	ctx := context.Background()

	// NewSimpleHNSW(0, 0) defaults maxConns and learns dimension from first Add.
	idx := NewSimpleHNSW(0, 0)
	if idx.Search([]float32{1, 0, 0}, 5) != nil {
		t.Fatalf("expected nil on empty Search")
	}
	if idx.Search(nil, 5) != nil || idx.Search([]float32{1, 0}, 0) != nil {
		t.Fatalf("expected nil on empty query or zero k")
	}
	// Empty ID or nil vector is a safe no-op.
	if err := idx.Add("", []float32{1, 0, 0}); err != nil {
		t.Fatalf("Add empty id: %v", err)
	}
	if err := idx.Add("x", nil); err != nil {
		t.Fatalf("Add nil vec: %v", err)
	}
	idx.Remove("")

	// Learn 3-d from first real vector; mismatched dimension is ignored cleanly.
	if err := idx.Add("b", []float32{1, 0, 0}); err != nil {
		t.Fatalf("Add b: %v", err)
	}
	if err := idx.Add("a", []float32{1, 0, 0}); err != nil {
		t.Fatalf("Add a: %v", err)
	}
	if err := idx.Add("wrong_dim", []float32{1, 0}); err != nil {
		t.Fatalf("Add wrong_dim: %v", err)
	}
	if idx.Count() != 2 {
		t.Fatalf("expected 2 indexed vectors, got %d", idx.Count())
	}
	if idx.Search([]float32{1, 0}, 5) != nil {
		t.Fatalf("expected nil for mismatched query dim")
	}
	// Identical scores break ties deterministically by nodeID ("a" < "b").
	hits := idx.Search([]float32{1, 0, 0}, 2)
	if len(hits) != 2 || hits[0].nodeID != "a" || hits[1].nodeID != "b" {
		t.Fatalf("unexpected deterministic tie-break order: %+v", hits)
	}

	// HNSWSearch fails when not enabled, succeeds after EnableHNSWIndex(0) auto-dim.
	dbPath := filepath.Join(t.TempDir(), "hnsw_edges.db")
	store, g := openGraphOnPath(t, dbPath)
	defer func() { _ = store.Close() }()

	if _, err := g.HNSWSearch(ctx, []float32{1, 0, 0, 0}, 5, 0.5); err == nil {
		t.Fatalf("expected HNSWSearch to fail when index is not enabled")
	}
	_ = g.UpsertNode(ctx, &GraphNode{ID: "n1", NodeType: "Doc", Content: "n1", Vector: []float32{1, 0, 0, 0}})
	_ = g.UpsertNode(ctx, &GraphNode{ID: "n2", NodeType: "Doc", Content: "n2", Vector: []float32{0.9, 0.1, 0, 0}})
	_ = g.UpsertNode(ctx, &GraphNode{ID: "n_bad_dim", NodeType: "Doc", Content: "bad", Vector: []float32{1, 0}})

	if err := g.EnableHNSWIndex(0); err != nil {
		t.Fatalf("EnableHNSWIndex(0): %v", err)
	}
	res, err := g.HNSWSearch(ctx, []float32{1, 0, 0, 0}, 2, 0.5)
	if err != nil || len(res) != 2 {
		t.Fatalf("HNSWSearch: err=%v res=%+v", err, res)
	}
}

func TestLazyHNSWDeleteSyncTypeFilterAndFallbackPaths(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lazy_branches.db")
	store, g := openGraphOnPath(t, dbPath)
	defer func() { _ = store.Close() }()

	// Seed mixed node types + self-loop + bidirectional 2-hop edges.
	for _, n := range []*GraphNode{
		{ID: "a", NodeType: "Alpha", Content: "a", Vector: []float32{1, 0, 0, 0}},
		{ID: "b", NodeType: "Beta", Content: "b", Vector: []float32{0.95, 0.05, 0, 0}},
		{ID: "c", NodeType: "Alpha", Content: "c", Vector: []float32{0.92, 0.08, 0, 0}},
		{ID: "hub", NodeType: "Beta", Content: "hub", Vector: []float32{0, 1, 0, 0}},
		{ID: "solo", NodeType: "Alpha", Content: "solo", Vector: []float32{0, 0, 1, 0}},
	} {
		if err := g.UpsertNode(ctx, n); err != nil {
			t.Fatalf("upsert %s: %v", n.ID, err)
		}
	}
	for _, e := range []*GraphEdge{
		{ID: "e_ah", FromNodeID: "a", ToNodeID: "hub", EdgeType: "LINK", Weight: 1},
		// Bidirectional edges between hub and c test seenPair deduplication.
		{ID: "e_hc", FromNodeID: "hub", ToNodeID: "c", EdgeType: "LINK", Weight: 1},
		{ID: "e_ch", FromNodeID: "c", ToNodeID: "hub", EdgeType: "LINK", Weight: 1},
		// Self-loop on solo tests len(n1) == 0 in commonNeighborCounts.
		{ID: "e_self", FromNodeID: "solo", ToNodeID: "solo", EdgeType: "SELF", Weight: 1},
	} {
		if err := g.UpsertEdge(ctx, e); err != nil {
			t.Fatalf("edge %s: %v", e.ID, err)
		}
	}

	// Type-filtered HybridSearch exercises hasTypeFilter path in vectorCandidates.
	filtered, err := g.HybridSearch(ctx, &HybridQuery{
		Vector:      []float32{1, 0, 0, 0},
		TopK:        2,
		GraphFilter: &GraphFilter{NodeTypes: []string{"Alpha"}},
	})
	if err != nil || len(filtered) != 2 {
		t.Fatalf("filtered HybridSearch: err=%v len=%d", err, len(filtered))
	}
	for _, h := range filtered {
		if h.Node.NodeType != "Alpha" {
			t.Fatalf("expected only Alpha nodes, got %s", h.Node.NodeType)
		}
	}

	// Self-loop PredictEdges + bidirectional 2-hop PredictEdges.
	if _, err := g.PredictEdges(ctx, "solo", 5); err != nil {
		t.Fatalf("PredictEdges solo: %v", err)
	}
	preds, err := g.PredictEdges(ctx, "a", 5)
	if err != nil || len(preds) == 0 {
		t.Fatalf("PredictEdges a: err=%v preds=%+v", err, preds)
	}

	// In-process delete & sync nil/empty guards while lazy HNSW is active.
	g.SyncUpsertedNodes(ctx, nil)
	g.SyncUpsertedNodes(ctx, []*GraphNode{nil, {ID: ""}})
	g.SyncDeletedNodeIDs(ctx, nil)
	g.SyncDeletedNodeIDs(ctx, []string{"", "b"})
	if err := g.DeleteNode(ctx, "b"); err != nil {
		t.Fatalf("DeleteNode b: %v", err)
	}
	if _, _, err := g.RetractNodes(ctx, []string{"solo"}); err != nil {
		t.Fatalf("RetractNodes solo: %v", err)
	}
	if g.ensureNodeHNSW(ctx, 0) != nil {
		t.Fatalf("expected nil HNSW for dim 0")
	}

	// Exercise the !usedIndex streaming fallback in PredictEdges (Postgres dialect without pgvector/HNSW).
	gFallback := &GraphStore{
		store:   g.store,
		db:      g.db,
		dialect: sqldialect.For(sqldialect.Postgres),
	}
	if gFallback.ensureNodeHNSW(ctx, 4) != nil {
		t.Fatalf("expected nil HNSW for unindexed Postgres dialect")
	}
	fbPreds, err := gFallback.PredictEdges(ctx, "a", 5)
	if err != nil || len(fbPreds) == 0 {
		t.Fatalf("PredictEdges fallback: err=%v preds=%+v", err, fbPreds)
	}

	// Cancelled context exercises SQL error propagation in PredictEdges helpers.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := g.undirectedNeighbors(cancelled, "a"); err == nil {
		t.Fatalf("expected error on cancelled undirectedNeighbors")
	}
	if _, err := g.commonNeighborCounts(cancelled, "a", map[string]bool{"hub": true}); err == nil {
		t.Fatalf("expected error on cancelled commonNeighborCounts")
	}
}
