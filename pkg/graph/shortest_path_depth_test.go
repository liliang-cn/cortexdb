package graph

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

func TestShortestPathRespectsDefaultAndCustomMaxDepth(t *testing.T) {
	ctx := context.Background()
	store, err := core.New(filepath.Join(t.TempDir(), "sp_depth.db"), 4)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("init store: %v", err)
	}

	g := NewGraphStore(store)
	if err := g.InitGraphSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	// Create a 20-hop linear chain: n0 -> n1 -> ... -> n20.
	const chainLen = 20
	for i := 0; i <= chainLen; i++ {
		id := fmt.Sprintf("n%d", i)
		if err := g.UpsertNode(ctx, &GraphNode{ID: id, NodeType: "Node", Content: id}); err != nil {
			t.Fatalf("upsert node %s: %v", id, err)
		}
		if i > 0 {
			prev := fmt.Sprintf("n%d", i-1)
			if err := g.UpsertEdge(ctx, &GraphEdge{
				ID:         fmt.Sprintf("e%d", i),
				FromNodeID: prev,
				ToNodeID:   id,
				EdgeType:   "NEXT",
				Weight:     1,
			}); err != nil {
				t.Fatalf("upsert edge %d: %v", i, err)
			}
		}
	}

	// Exactly at DefaultMaxShortestPathDepth (16) must succeed.
	atLimit, err := g.ShortestPath(ctx, "n0", fmt.Sprintf("n%d", DefaultMaxShortestPathDepth))
	if err != nil {
		t.Fatalf("expected path at default limit %d, got err: %v", DefaultMaxShortestPathDepth, err)
	}
	if atLimit.Distance != DefaultMaxShortestPathDepth {
		t.Fatalf("expected distance %d, got %d", DefaultMaxShortestPathDepth, atLimit.Distance)
	}

	// Beyond DefaultMaxShortestPathDepth (20) must stop at depth bound instead of walking unbounded.
	if _, err := g.ShortestPath(ctx, "n0", "n20"); err == nil {
		t.Fatalf("expected depth-bounded ShortestPath to reject 20-hop path under default limit %d", DefaultMaxShortestPathDepth)
	}

	// Explicit maxDepth=20 finds the full chain.
	deep, err := g.ShortestPathAdmittingWithMaxDepth(ctx, "n0", "n20", nil, 20)
	if err != nil {
		t.Fatalf("expected explicit maxDepth=20 to succeed, got err: %v", err)
	}
	if deep.Distance != 20 {
		t.Fatalf("expected distance 20, got %d", deep.Distance)
	}
}
