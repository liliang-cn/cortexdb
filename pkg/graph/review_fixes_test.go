package graph

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// Regression test for Claude #2 / Self #4:
// Two separate GraphStore handles on the same SQLite file must not serve stale
// kg_namespaces cache entries after the other handle registers, updates, or
// deletes a namespace.
func TestNamespaceCacheCrossHandleInvalidation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ns_cross_handle.db")

	storeA, gA := openGraphOnPath(t, dbPath)
	defer func() { _ = storeA.Close() }()
	storeB, gB := openGraphOnPath(t, dbPath)
	defer func() { _ = storeB.Close() }()

	// Warm A's namespace cache.
	if _, err := gA.ListNamespaces(ctx); err != nil {
		t.Fatalf("gA.ListNamespaces: %v", err)
	}
	gA.nsMu.RLock()
	warmed := gA.nsCached
	gA.nsMu.RUnlock()
	if !warmed {
		t.Fatalf("expected gA namespace cache to be warm")
	}

	// Register acme: on B.
	if err := gB.UpsertNamespace(ctx, Namespace{Prefix: "acme", URI: "https://acme.example/"}); err != nil {
		t.Fatalf("gB.UpsertNamespace: %v", err)
	}

	// UpsertTriple on A using compact IRI acme:x must immediately see B's namespace.
	triple := &RDFTriple{
		Subject:   NewIRI("acme:x"),
		Predicate: NewIRI("acme:rel"),
		Object:    NewLiteral("val"),
	}
	if err := gA.UpsertTriple(ctx, triple); err != nil {
		t.Fatalf("gA.UpsertTriple: %v", err)
	}

	subj := NewIRI("https://acme.example/x")
	found, err := gA.FindTriples(ctx, TriplePattern{Subject: &subj})
	if err != nil {
		t.Fatalf("gA.FindTriples: %v", err)
	}
	if len(found) != 1 || found[0].Subject.Value != "https://acme.example/x" || found[0].Predicate.Value != "https://acme.example/rel" {
		t.Fatalf("expected acme:x expanded to https://acme.example/x, got %+v", found)
	}

	// Update acme: on B -> A must immediately see the updated URI.
	if err := gB.UpsertNamespace(ctx, Namespace{Prefix: "acme", URI: "https://v2.acme.example/"}); err != nil {
		t.Fatalf("gB.UpsertNamespace v2: %v", err)
	}
	expanded, err := gA.ExpandIRI(ctx, "acme:x")
	if err != nil || expanded != "https://v2.acme.example/x" {
		t.Fatalf("gA.ExpandIRI after B update = %q, %v; want https://v2.acme.example/x", expanded, err)
	}

	// Delete acme: on B -> A must immediately stop expanding acme:.
	if err := gB.DeleteNamespace(ctx, "acme"); err != nil {
		t.Fatalf("gB.DeleteNamespace: %v", err)
	}
	expandedAfterDel, err := gA.ExpandIRI(ctx, "acme:x")
	if err != nil || expandedAfterDel != "acme:x" {
		t.Fatalf("gA.ExpandIRI after B delete = %q, %v; want acme:x", expandedAfterDel, err)
	}

	// PostgreSQL dialect bypasses the indefinite in-memory cache completely.
	gPG := &GraphStore{
		store:       gA.store,
		db:          gA.db,
		dialect:     sqldialect.For(sqldialect.Postgres),
		schemaReady: true,
	}
	if err := gB.UpsertNamespace(ctx, Namespace{Prefix: "pg", URI: "https://pg.example/"}); err != nil {
		t.Fatalf("gB.UpsertNamespace pg: %v", err)
	}
	pgExpanded, err := gPG.ExpandIRI(ctx, "pg:item")
	if err != nil || pgExpanded != "https://pg.example/item" {
		t.Fatalf("gPG.ExpandIRI = %q, %v", pgExpanded, err)
	}
	gPG.nsMu.RLock()
	pgCached := gPG.nsCached
	gPG.nsMu.RUnlock()
	if pgCached {
		t.Fatalf("expected Postgres dialect to bypass in-memory namespace cache")
	}
}

// Regression test for Claude #4 / Self #10:
// Rebuild starts -> a new node is written during buildNodeHNSW -> rebuild
// finishes -> a batch of 2 unchanged nodes is synced -> subsequent HNSW search
// must STILL find the node written during the build.
func TestLazyNodeHNSWConcurrentWriteDuringRebuildNotDropped(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lazy_concurrent_rebuild.db")
	store, g := openGraphOnPath(t, dbPath)
	defer func() { _ = store.Close() }()

	n1 := &GraphNode{ID: "n:1", NodeType: "Doc", Content: "one", Vector: []float32{1, 0, 0, 0}}
	n2 := &GraphNode{ID: "n:2", NodeType: "Doc", Content: "two", Vector: []float32{0, 1, 0, 0}}
	for _, n := range []*GraphNode{n1, n2} {
		if err := g.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode %s: %v", n.ID, err)
		}
	}

	// Warm initial lazy HNSW index so version triggers and state are active.
	if _, err := g.HybridSearch(ctx, &HybridQuery{Vector: []float32{1, 0, 0, 0}, TopK: 5}); err != nil {
		t.Fatalf("initial HybridSearch: %v", err)
	}

	// Force a build below by dropping the index the warm-up made.
	n3 := &GraphNode{ID: "n:3", NodeType: "Doc", Content: "three", Vector: []float32{0, 0, 1, 0}}
	if _, err := g.UpsertNodesBatch(ctx, []*GraphNode{n3}); err != nil {
		t.Fatalf("UpsertNodesBatch n:3: %v", err)
	}

	buildScanned := make(chan struct{})
	allowInstall := make(chan struct{})
	g.hnswMu.Lock()
	g.hnswIndex = nil
	g.hnswBuildHook = func() {
		close(buildScanned)
		<-allowInstall
	}
	g.hnswMu.Unlock()

	buildDone := make(chan struct{})
	go func() {
		defer close(buildDone)
		_ = g.ensureNodeHNSW(ctx, 4)
	}()

	// Wait until buildNodeHNSW has finished scanning (without n:during).
	<-buildScanned

	// Write a brand-new node while the rebuild is paused before installing.
	during := &GraphNode{ID: "n:during", NodeType: "Doc", Content: "during", Vector: []float32{0, 0, 0, 1}}
	if err := g.UpsertNode(ctx, during); err != nil {
		t.Fatalf("UpsertNode n:during: %v", err)
	}

	// Let the rebuild finish installing its stale snapshot.
	close(allowInstall)
	<-buildDone

	g.hnswMu.Lock()
	g.hnswBuildHook = nil
	built := g.hnswIndex
	g.hnswMu.Unlock()
	if _, ok := built.index.Vector("n:during"); !ok {
		t.Fatalf("the write that landed during the build was not replayed into the index")
	}

	// Replay Claude #4: upsert/sync a batch of 2 unchanged nodes.
	g.SyncUpsertedNodes(ctx, []*GraphNode{n1, n2})

	hits, err := g.HybridSearch(ctx, &HybridQuery{Vector: []float32{0, 0, 0, 1}, TopK: 5})
	if err != nil {
		t.Fatalf("HybridSearch after concurrent write + unchanged batch sync: %v", err)
	}
	var foundDuring bool
	for _, h := range hits {
		if h.Node.ID == "n:during" {
			foundDuring = true
			break
		}
	}
	if !foundDuring {
		t.Fatalf("expected n:during to be found by HNSW search, got %+v", hits)
	}
	if g.currentHNSW() != built {
		t.Fatalf("the index was rebuilt for a write it already held")
	}
}

// Regression test for Self #9:
// When handle A deletes the max-rowid node and handle B inserts a new node that
// reuses that exact max-rowid before A's syncHNSWDeletes completes, A must
// read the insert from the change log so HNSW sees the newly inserted node.
func TestLazyNodeHNSWCrossProcessInsertIntoReusedMaxRowIDAfterDelete(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lazy_reused_rowid.db")

	storeA, gA := openGraphOnPath(t, dbPath)
	defer func() { _ = storeA.Close() }()
	storeB, gB := openGraphOnPath(t, dbPath)
	defer func() { _ = storeB.Close() }()

	for _, n := range []*GraphNode{
		{ID: "n:1", NodeType: "Doc", Content: "1", Vector: []float32{1, 0, 0, 0}},
		{ID: "n:2", NodeType: "Doc", Content: "2", Vector: []float32{0, 1, 0, 0}},
		{ID: "n:3", NodeType: "Doc", Content: "3", Vector: []float32{0, 0, 1, 0}},
	} {
		if err := gA.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode %s: %v", n.ID, err)
		}
	}

	// Build lazy HNSW on A (maxNode = 3).
	if _, err := gA.HybridSearch(ctx, &HybridQuery{Vector: []float32{1, 0, 0, 0}, TopK: 5}); err != nil {
		t.Fatalf("initial HybridSearch: %v", err)
	}

	var oldMaxRowID int64
	if err := gA.queryRow(ctx, `SELECT MAX(rowid) FROM graph_nodes`).Scan(&oldMaxRowID); err != nil {
		t.Fatalf("max rowid: %v", err)
	}

	// Simulate A committing DELETE of max-rowid node n:3, then B immediately
	// inserting n:ext (which reuses oldMaxRowID), before A runs syncHNSWDeletes.
	res, err := gA.exec(ctx, `DELETE FROM graph_nodes WHERE id = ?`, "n:3")
	if err != nil {
		t.Fatalf("delete n:3: %v", err)
	}
	deleted, err := res.RowsAffected()
	if err != nil || deleted != 1 {
		t.Fatalf("deleted = %d, err=%v", deleted, err)
	}

	if err := gB.UpsertNode(ctx, &GraphNode{
		ID:       "n:ext",
		NodeType: "Doc",
		Content:  "ext",
		Vector:   []float32{0, 0, 0, 1},
	}); err != nil {
		t.Fatalf("gB.UpsertNode n:ext: %v", err)
	}

	var extRowID int64
	if err := gA.queryRow(ctx, `SELECT rowid FROM graph_nodes WHERE id = 'n:ext'`).Scan(&extRowID); err != nil {
		t.Fatalf("n:ext rowid: %v", err)
	}
	if extRowID != oldMaxRowID {
		t.Fatalf("expected n:ext to reuse max rowid %d, got %d", oldMaxRowID, extRowID)
	}

	// Now A finishes syncHNSWDeletes for its 1 deleted row.
	gA.syncHNSWDeletes(ctx, []string{"n:3"})

	// A's next HNSW search must find n:ext.
	hits, err := gA.HybridSearch(ctx, &HybridQuery{Vector: []float32{0, 0, 0, 1}, TopK: 5})
	if err != nil {
		t.Fatalf("gA.HybridSearch: %v", err)
	}
	var foundExt bool
	for _, h := range hits {
		if h.Node.ID == "n:ext" {
			foundExt = true
			break
		}
	}
	if !foundExt {
		t.Fatalf("expected gA HNSW search to find n:ext inserted into reused max-rowid, got %+v", hits)
	}
}

// Regression test for Self #1:
// canUsePrefixRange must reject '&' suffix (whose byte+1 is '\”) and control
// bytes like NUL, so HierarchicalCommunities works cleanly with them.
func TestHierarchicalCommunitiesPrefixRangeSpecialChars(t *testing.T) {
	if canUsePrefixRange("r&") {
		t.Fatalf("canUsePrefixRange(\"r&\") = true, want false")
	}
	if canUsePrefixRange("a\x00b") {
		t.Fatalf("canUsePrefixRange(\"a\\x00b\") = true, want false")
	}
	if canUsePrefixRange("a'b") {
		t.Fatalf("canUsePrefixRange(\"a'b\") = true, want false")
	}
	if canUsePrefixRange("a~") {
		t.Fatalf("canUsePrefixRange(\"a~\") = true, want false")
	}
	if !canUsePrefixRange("entity:") {
		t.Fatalf("canUsePrefixRange(\"entity:\") = false, want true")
	}

	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "prefix_special.db"))
	defer func() { _ = store.Close() }()

	nodes := []*GraphNode{
		{ID: "r&1", NodeType: "N", Content: "r&1"},
		{ID: "r&2", NodeType: "N", Content: "r&2"},
		{ID: "r'other", NodeType: "N", Content: "r'other"},
		{ID: "a\x00b1", NodeType: "N", Content: "nul1"},
		{ID: "a\x00b2", NodeType: "N", Content: "nul2"},
		{ID: "other", NodeType: "N", Content: "other"},
	}
	for _, n := range nodes {
		if err := g.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode %q: %v", n.ID, err)
		}
	}
	edges := []*GraphEdge{
		{ID: "e1", FromNodeID: "r&1", ToNodeID: "r&2", EdgeType: "LINK", Weight: 1},
		{ID: "e2", FromNodeID: "a\x00b1", ToNodeID: "a\x00b2", EdgeType: "LINK", Weight: 1},
	}
	for _, e := range edges {
		if err := g.UpsertEdge(ctx, e); err != nil {
			t.Fatalf("UpsertEdge %s: %v", e.ID, err)
		}
	}

	hAmp, err := g.HierarchicalCommunities(ctx, HierarchyOptions{NodeIDPrefix: "r&"})
	if err != nil {
		t.Fatalf("HierarchicalCommunities(r&): %v", err)
	}
	if len(hAmp.Levels) == 0 || len(hAmp.Levels[0].Communities) == 0 {
		t.Fatalf("expected non-empty hierarchy for r&, got %+v", hAmp)
	}
	var ampNodes int
	for _, c := range hAmp.Levels[0].Communities {
		ampNodes += len(c.Nodes)
	}
	if ampNodes != 2 {
		t.Fatalf("expected 2 nodes for prefix r&, got %d (%+v)", ampNodes, hAmp.Levels[0].Communities)
	}

	hNul, err := g.HierarchicalCommunities(ctx, HierarchyOptions{NodeIDPrefix: "a\x00b"})
	if err != nil {
		t.Fatalf("HierarchicalCommunities(a\\x00b): %v", err)
	}
	if len(hNul.Levels) == 0 || len(hNul.Levels[0].Communities) == 0 {
		t.Fatalf("expected non-empty hierarchy for a\\x00b, got %+v", hNul)
	}
	var nulNodes int
	for _, c := range hNul.Levels[0].Communities {
		nulNodes += len(c.Nodes)
	}
	if nulNodes != 2 {
		t.Fatalf("expected 2 nodes for prefix a\\x00b, got %d (%+v)", nulNodes, hNul.Levels[0].Communities)
	}
}

// Regression test for Claude #5 + Self #5:
//  1. A DotProduct store must NOT route SimilarityInGraph (or HybridSearch) through
//     cosine-only HNSW, or a high-magnitude node with low cosine similarity gets dropped.
//  2. An explicit HNSW index with mismatched dimensions must fall back cleanly to
//     exact scan instead of returning an empty slice.
func TestSimilarityInGraphDotProductAndHNSWDimMismatch(t *testing.T) {
	ctx := context.Background()

	t.Run("DotProductRanksLargeMagnitudeFirst", func(t *testing.T) {
		store, err := core.NewWithConfig(core.Config{
			Path:         filepath.Join(t.TempDir(), "dot_product.db"),
			VectorDim:    4,
			SimilarityFn: core.DotProduct,
		})
		if err != nil {
			t.Fatalf("NewWithConfig: %v", err)
		}
		defer func() { _ = store.Close() }()
		if err := store.Init(ctx); err != nil {
			t.Fatalf("store.Init: %v", err)
		}
		g := NewGraphStore(store)
		if err := g.InitGraphSchema(ctx); err != nil {
			t.Fatalf("InitGraphSchema: %v", err)
		}

		if err := g.UpsertNode(ctx, &GraphNode{
			ID:       "seed",
			NodeType: "Doc",
			Vector:   []float32{1, 0, 0, 0},
		}); err != nil {
			t.Fatalf("upsert seed: %v", err)
		}
		// 60 distractors exceed HNSW's top-50 candidate limit for TopK=1, all with cosine ~0.99.
		for i := 0; i < 60; i++ {
			if err := g.UpsertNode(ctx, &GraphNode{
				ID:       fmt.Sprintf("unit:%02d", i),
				NodeType: "Doc",
				Vector:   []float32{0.99, 0.14, 0, 0},
			}); err != nil {
				t.Fatalf("upsert distractor %d: %v", i, err)
			}
		}
		// Low cosine (~0.0995) so cosine HNSW ranks it last, but dot product = 100!
		if err := g.UpsertNode(ctx, &GraphNode{
			ID:       "big",
			NodeType: "Doc",
			Vector:   []float32{100, 1000, 0, 0},
		}); err != nil {
			t.Fatalf("upsert big: %v", err)
		}

		res, err := g.SimilarityInGraph(ctx, "seed", core.SearchOptions{TopK: 1})
		if err != nil {
			t.Fatalf("SimilarityInGraph: %v", err)
		}
		if len(res) != 1 || res[0].Node.ID != "big" || res[0].VectorScore != 100 {
			t.Fatalf("expected big with score 100 ranked #1, got %+v", res)
		}

		hRes, err := g.HybridSearch(ctx, &HybridQuery{Vector: []float32{1, 0, 0, 0}, TopK: 1})
		if err != nil {
			t.Fatalf("HybridSearch: %v", err)
		}
		if len(hRes) != 1 || hRes[0].Node.ID != "big" {
			t.Fatalf("expected HybridSearch on DotProduct store to rank big #1, got %+v", hRes)
		}
	})

	t.Run("ExplicitHNSWDimensionMismatchFallsBack", func(t *testing.T) {
		store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "dim_mismatch.db"))
		defer func() { _ = store.Close() }()

		for _, n := range []*GraphNode{
			{ID: "n3", NodeType: "Doc", Vector: []float32{1, 0, 0}},
			{ID: "q4", NodeType: "Doc", Vector: []float32{1, 0, 0, 0}},
			{ID: "match4", NodeType: "Doc", Vector: []float32{0.95, 0.05, 0, 0}},
		} {
			if err := g.UpsertNode(ctx, n); err != nil {
				t.Fatalf("UpsertNode %s: %v", n.ID, err)
			}
		}
		// Explicitly enable 3-dim HNSW, then query a 4-dim node.
		if err := g.EnableHNSWIndex(3); err != nil {
			t.Fatalf("EnableHNSWIndex(3): %v", err)
		}

		res, err := g.SimilarityInGraph(ctx, "q4", core.SearchOptions{TopK: 1})
		if err != nil {
			t.Fatalf("SimilarityInGraph with dim mismatch: %v", err)
		}
		if len(res) != 1 || res[0].Node.ID != "match4" {
			t.Fatalf("expected fallback to exact scan returning match4, got %+v", res)
		}
	})
}

// Regression test for Self #7:
// GetEdgesBatch must deduplicate edgeIDs before chunking so duplicates across
// 200-ID chunks never return duplicate edges.
func TestGetEdgesBatchDeduplicatesAcrossChunks(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "edges_dedupe.db"))
	defer func() { _ = store.Close() }()

	if err := g.UpsertNode(ctx, &GraphNode{ID: "u", NodeType: "N"}); err != nil {
		t.Fatalf("upsert u: %v", err)
	}
	if err := g.UpsertNode(ctx, &GraphNode{ID: "v", NodeType: "N"}); err != nil {
		t.Fatalf("upsert v: %v", err)
	}

	const uniqueCount = 210
	edges := make([]*GraphEdge, uniqueCount)
	ids := make([]string, 0, uniqueCount+40)
	for i := 0; i < uniqueCount; i++ {
		id := fmt.Sprintf("e:%03d", i)
		edges[i] = &GraphEdge{ID: id, FromNodeID: "u", ToNodeID: "v", EdgeType: "LINK", Weight: 1}
		ids = append(ids, id)
	}
	if _, err := g.UpsertEdgesBatch(ctx, edges); err != nil {
		t.Fatalf("UpsertEdgesBatch: %v", err)
	}

	// Repeat IDs from chunk 0 in chunk 1 (indices >= 200).
	for i := 0; i < 40; i++ {
		ids = append(ids, fmt.Sprintf("e:%03d", i))
	}

	got, err := g.GetEdgesBatch(ctx, ids)
	if err != nil {
		t.Fatalf("GetEdgesBatch: %v", err)
	}
	if len(got) != uniqueCount {
		t.Fatalf("GetEdgesBatch returned %d edges, want %d unique edges", len(got), uniqueCount)
	}
	seen := make(map[string]bool, len(got))
	for _, e := range got {
		if seen[e.ID] {
			t.Fatalf("duplicate edge returned: %s", e.ID)
		}
		seen[e.ID] = true
	}
}

// Regression test for SubgraphEdges error propagation on the AsOf branch.
func TestSubgraphEdgesAsOfPropagatesErrors(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "subgraph_asof_err.db"))
	defer func() { _ = store.Close() }()

	if err := g.UpsertNode(ctx, &GraphNode{ID: "a", NodeType: "N"}); err != nil {
		t.Fatalf("upsert a: %v", err)
	}
	if err := g.UpsertNode(ctx, &GraphNode{ID: "b", NodeType: "N"}); err != nil {
		t.Fatalf("upsert b: %v", err)
	}
	if err := g.UpsertEdge(ctx, &GraphEdge{ID: "e1", FromNodeID: "a", ToNodeID: "b", EdgeType: "LINK", Weight: 1}); err != nil {
		t.Fatalf("upsert e1: %v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	asOfCancelled := WithReadOptions(cancelled, ReadOptions{AsOf: time.Now()})

	if _, err := g.SubgraphEdges(asOfCancelled, []string{"a", "b"}); err == nil {
		t.Fatalf("expected SubgraphEdges on AsOf branch to propagate cancelled context error")
	}
}
