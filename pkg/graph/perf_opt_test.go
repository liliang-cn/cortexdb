package graph

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

func TestRDFNamespaceCacheInvalidationAndIndexes(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "rdf_cache.db"))
	defer func() { _ = store.Close() }()

	// Composite indexes must exist on kg_triples.
	for _, idxName := range []string{"idx_kg_triples_spo", "idx_kg_triples_pos"} {
		var name string
		err := g.queryRow(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idxName).Scan(&name)
		if err != nil || name != idxName {
			t.Fatalf("expected index %s to exist, got name=%q err=%v", idxName, name, err)
		}
	}

	// Upsert a custom namespace and verify cache populates and resolves it.
	if err := g.UpsertNamespace(ctx, Namespace{Prefix: "ex", URI: "https://example.org/"}); err != nil {
		t.Fatalf("UpsertNamespace: %v", err)
	}
	expanded, err := g.ExpandIRI(ctx, "ex:alice")
	if err != nil || expanded != "https://example.org/alice" {
		t.Fatalf("ExpandIRI(ex:alice) = %q, %v", expanded, err)
	}
	g.nsMu.RLock()
	cached := g.nsCached
	g.nsMu.RUnlock()
	if !cached {
		t.Fatalf("expected namespace cache to be populated after ExpandIRI")
	}

	// Mutating the slice returned by ListNamespaces must not corrupt the cache.
	nsList, err := g.ListNamespaces(ctx)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	if len(nsList) > 0 {
		nsList[0].URI = "https://corrupted.invalid/"
	}
	expanded2, err := g.ExpandIRI(ctx, "ex:alice")
	if err != nil || expanded2 != "https://example.org/alice" {
		t.Fatalf("cache was mutated by caller slice: %q, %v", expanded2, err)
	}

	// Update namespace -> cache invalidated -> new URI returned.
	if err := g.UpsertNamespace(ctx, Namespace{Prefix: "ex", URI: "https://v2.example.org/"}); err != nil {
		t.Fatalf("UpsertNamespace v2: %v", err)
	}
	expanded3, err := g.ExpandIRI(ctx, "ex:alice")
	if err != nil || expanded3 != "https://v2.example.org/alice" {
		t.Fatalf("ExpandIRI after update = %q, %v", expanded3, err)
	}

	// Delete namespace -> cache invalidated -> prefix no longer expands.
	if err := g.DeleteNamespace(ctx, "ex"); err != nil {
		t.Fatalf("DeleteNamespace: %v", err)
	}
	expanded4, err := g.ExpandIRI(ctx, "ex:alice")
	if err != nil || expanded4 != "ex:alice" {
		t.Fatalf("ExpandIRI after delete = %q, %v", expanded4, err)
	}
}

func TestLazyNodeHNSWDeleteHighestRowIDNoRebuild(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "lazy_del_max.db"))
	defer func() { _ = store.Close() }()

	for i := 0; i < 5; i++ {
		if err := g.UpsertNode(ctx, &GraphNode{
			ID:       fmt.Sprintf("n:%d", i),
			NodeType: "Doc",
			Content:  fmt.Sprintf("doc %d", i),
			Vector:   []float32{1, float32(i) * 0.1, 0, 0},
		}); err != nil {
			t.Fatalf("UpsertNode %d: %v", i, err)
		}
	}

	// Trigger lazy HNSW build.
	if _, err := g.HybridSearch(ctx, &HybridQuery{Vector: []float32{1, 0, 0, 0}, TopK: 3}); err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	firstIdx := g.currentHNSW()
	if firstIdx == nil {
		t.Fatalf("expected lazy HNSW to be built")
	}

	// Delete the last-inserted (highest rowid) node; HNSW should stay hot without rebuild.
	if err := g.DeleteNode(ctx, "n:4"); err != nil {
		t.Fatalf("DeleteNode n:4: %v", err)
	}
	hits, err := g.HybridSearch(ctx, &HybridQuery{Vector: []float32{1, 0, 0, 0}, TopK: 5})
	if err != nil {
		t.Fatalf("HybridSearch after delete: %v", err)
	}
	if len(hits) != 4 {
		t.Fatalf("expected 4 hits after deleting n:4, got %d", len(hits))
	}
	if g.currentHNSW() != firstIdx {
		t.Fatalf("deleting highest-rowid node triggered an unnecessary HNSW rebuild")
	}
}

func TestSimilarityInGraphUsesHNSW(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "sim_hnsw.db"))
	defer func() { _ = store.Close() }()

	nodes := []*GraphNode{
		{ID: "a", NodeType: "Doc", Vector: []float32{1, 0, 0, 0}},
		{ID: "b", NodeType: "Doc", Vector: []float32{0.99, 0.1, 0, 0}},
		{ID: "c", NodeType: "Doc", Vector: []float32{0.5, 0.8, 0, 0}},
		{ID: "d", NodeType: "Doc", Vector: []float32{0, 0, 1, 0}},
	}
	for _, n := range nodes {
		if err := g.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode %s: %v", n.ID, err)
		}
	}

	res, err := g.SimilarityInGraph(ctx, "a", core.SearchOptions{TopK: 2})
	if err != nil {
		t.Fatalf("SimilarityInGraph: %v", err)
	}
	if len(res) != 2 || res[0].Node.ID != "b" || res[1].Node.ID != "c" {
		t.Fatalf("unexpected SimilarityInGraph results: %+v", res)
	}
	if g.currentHNSW() == nil {
		t.Fatalf("expected SimilarityInGraph with TopK>0 to use lazy HNSW")
	}
}

func TestBatchLookupOver1000IDs(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "chunk_1000.db"))
	defer func() { _ = store.Close() }()

	const count = 1050
	nodes := make([]*GraphNode, count)
	ids := make([]string, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("n:%04d", i)
		ids[i] = id
		nodes[i] = &GraphNode{ID: id, NodeType: "Item", Content: id, Vector: []float32{1, 0, 0, 0}}
	}
	if _, err := g.UpsertNodesBatch(ctx, nodes); err != nil {
		t.Fatalf("UpsertNodesBatch: %v", err)
	}

	got, err := g.getNodesByIDs(ctx, ids)
	if err != nil {
		t.Fatalf("getNodesByIDs(%d): %v", count, err)
	}
	if len(got) != count {
		t.Fatalf("getNodesByIDs returned %d, want %d", len(got), count)
	}

	edges := make([]*GraphEdge, count)
	eids := make([]string, count)
	for i := 0; i < count; i++ {
		eid := fmt.Sprintf("e:%04d", i)
		eids[i] = eid
		edges[i] = &GraphEdge{
			ID:         eid,
			FromNodeID: ids[i],
			ToNodeID:   ids[(i+1)%count],
			EdgeType:   "NEXT",
			Weight:     1.0,
		}
	}
	if _, err := g.UpsertEdgesBatch(ctx, edges); err != nil {
		t.Fatalf("UpsertEdgesBatch: %v", err)
	}
	gotEdges, err := g.GetEdgesBatch(ctx, eids)
	if err != nil {
		t.Fatalf("GetEdgesBatch(%d): %v", count, err)
	}
	if len(gotEdges) != count {
		t.Fatalf("GetEdgesBatch returned %d, want %d", len(gotEdges), count)
	}
}

func TestGetGraphStatisticsDSUComponents(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "stats_dsu.db"))
	defer func() { _ = store.Close() }()

	// Component 1: a-b-c cycle; Component 2: d-e; Component 3: f (singleton with self-loop); Component 4: g (isolated).
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		if err := g.UpsertNode(ctx, &GraphNode{ID: id, NodeType: "N", Vector: []float32{1, 0, 0, 0}}); err != nil {
			t.Fatalf("UpsertNode %s: %v", id, err)
		}
	}
	for i, p := range [][2]string{{"a", "b"}, {"b", "c"}, {"c", "a"}, {"d", "e"}, {"f", "f"}} {
		if err := g.UpsertEdge(ctx, &GraphEdge{
			ID:         fmt.Sprintf("e%d", i),
			FromNodeID: p[0],
			ToNodeID:   p[1],
			EdgeType:   "LINK",
			Weight:     1.0,
		}); err != nil {
			t.Fatalf("UpsertEdge %d: %v", i, err)
		}
	}

	stats, err := g.GetGraphStatistics(ctx)
	if err != nil {
		t.Fatalf("GetGraphStatistics: %v", err)
	}
	if stats.NodeCount != 7 || stats.EdgeCount != 5 || stats.ConnectedComponents != 4 {
		t.Fatalf("unexpected stats: %+v, want nodes=7 edges=5 components=4", stats)
	}
}
