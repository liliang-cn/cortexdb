package cortexdb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

func TestExplainQueryPlansAvoidFullTableScans(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "plans.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Graph().InitGraphSchema(ctx); err != nil {
		t.Fatalf("init graph schema: %v", err)
	}

	// 1. findOntologyNodeByName uses idx_graph_nodes_entity_content without full scan or temp sort.
	ontPlan := explainPlan(t, db,
		`SELECT id, COALESCE(node_type,'') FROM graph_nodes WHERE content = ? AND `+
			sqldialect.PrefixRangeClause(db.Dialect(), "id", EntityNodeIDPrefix)+` ORDER BY id`,
		[]any{"Checkout Service"})
	if !strings.Contains(ontPlan, "idx_graph_nodes_entity_content") {
		t.Errorf("expected idx_graph_nodes_entity_content in plan:\n%s", ontPlan)
	}
	if strings.Contains(ontPlan, "USE TEMP B-TREE") {
		t.Errorf("unexpected temp B-tree sort in ontology name lookup plan:\n%s", ontPlan)
	}

	// 2. verify_claims contradictionIndex uses partial index idx_graph_edges_contradicts.
	contraPlan := explainPlan(t, db, contradictionEdgesSQL, nil)
	if !strings.Contains(contraPlan, "idx_graph_edges_contradicts") {
		t.Errorf("expected idx_graph_edges_contradicts in plan:\n%s", contraPlan)
	}

	// 3. Entity prefix range seeks primary key instead of scanning graph_nodes.
	entityRangePlan := explainPlan(t, db,
		`SELECT id, COALESCE(content,'') FROM graph_nodes WHERE `+
			sqldialect.PrefixRangeClause(db.Dialect(), "id", EntityNodeIDPrefix), nil)
	if strings.Contains(entityRangePlan, "SCAN graph_nodes") {
		t.Errorf("expected primary-key SEARCH instead of full table SCAN:\n%s", entityRangePlan)
	}

	// 4. Paginated listGraphPageEdgesAndDegree seeks idx_edges_walk_from / idx_edges_walk_to.
	outPlan := explainPlan(t, db, `
		SELECT e.from_node_id, COALESCE(e.edge_type,''), e.to_node_id
		FROM graph_edges e
		JOIN graph_nodes t ON t.id = e.to_node_id
		WHERE e.from_node_id IN (?, ?)
		  AND e.edge_type != 'has_chunk'
		  AND COALESCE(t.node_type,'') != 'chunk'
		ORDER BY e.from_node_id, e.to_node_id, e.edge_type`, []any{"entity:a", "entity:b"})
	if !strings.Contains(outPlan, "idx_edges_walk_from") {
		t.Errorf("expected idx_edges_walk_from in outgoing page edge plan:\n%s", outPlan)
	}
	inPlan := explainPlan(t, db, `
		SELECT e.to_node_id, COUNT(*)
		FROM graph_edges e
		JOIN graph_nodes f ON f.id = e.from_node_id
		WHERE e.to_node_id IN (?, ?)
		  AND e.edge_type != 'has_chunk'
		  AND COALESCE(f.node_type,'') != 'chunk'
		GROUP BY e.to_node_id`, []any{"entity:a", "entity:b"})
	if !strings.Contains(inPlan, "idx_edges_walk_to") {
		t.Errorf("expected idx_edges_walk_to in incoming page degree plan:\n%s", inPlan)
	}
}

func TestListGraphPageByIDMatchesWholeGraphDegreesAndCacheInvalidates(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "list_pages.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	for _, n := range []*graph.GraphNode{
		{ID: "entity:a", NodeType: "Service", Content: "A"},
		{ID: "entity:b", NodeType: "Service", Content: "B"},
		{ID: "entity:c", NodeType: "Service", Content: "C"},
		{ID: "chunk:1", NodeType: "chunk", Content: "raw chunk"},
	} {
		if err := db.Graph().UpsertNode(ctx, n); err != nil {
			t.Fatalf("upsert node %s: %v", n.ID, err)
		}
	}
	for _, e := range []*graph.GraphEdge{
		{ID: "e1", FromNodeID: "entity:a", ToNodeID: "entity:b", EdgeType: "DEPENDS_ON", Weight: 1},
		{ID: "e2", FromNodeID: "entity:c", ToNodeID: "entity:a", EdgeType: "CALLS", Weight: 1},
		{ID: "e3", FromNodeID: "entity:b", ToNodeID: "entity:b", EdgeType: "SELF", Weight: 1},
		{ID: "e4", FromNodeID: "entity:a", ToNodeID: "chunk:1", EdgeType: "has_chunk", Weight: 1},
		{ID: "e5", FromNodeID: "chunk:1", ToNodeID: "entity:b", EdgeType: "mentions", Weight: 1},
	} {
		if err := db.Graph().UpsertEdge(ctx, e); err != nil {
			t.Fatalf("upsert edge %s: %v", e.ID, err)
		}
	}

	// Page 1 of size 2: entity:a (deg=2: out e1 + in e2), entity:b (deg=3: in e1 + self e3 out+in)
	p1, err := db.ListGraphAll(ctx, GraphListAllRequest{Order: "id", Limit: 2})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if p1.TotalNodes != 3 || !p1.Truncated || len(p1.Nodes) != 2 {
		t.Fatalf("unexpected page 1 summary: %+v", p1)
	}
	if p1.Nodes[0].ID != "entity:a" || p1.Nodes[0].Degree != 2 {
		t.Fatalf("expected entity:a degree 2, got %+v", p1.Nodes[0])
	}
	if p1.Nodes[1].ID != "entity:b" || p1.Nodes[1].Degree != 3 {
		t.Fatalf("expected entity:b degree 3 (including self-loop), got %+v", p1.Nodes[1])
	}
	if len(p1.Edges) != 2 {
		t.Fatalf("expected 2 outgoing edges on page 1 (e1, e3), got %+v", p1.Edges)
	}

	// Page 2: entity:c (deg=1: out e2)
	p2, err := db.ListGraphAll(ctx, GraphListAllRequest{Order: "id", Limit: 2, Cursor: p1.NextCursor})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if p2.Truncated || len(p2.Nodes) != 1 || p2.Nodes[0].ID != "entity:c" || p2.Nodes[0].Degree != 1 {
		t.Fatalf("unexpected page 2: %+v", p2)
	}
	if len(p2.Edges) != 1 || p2.Edges[0].From != "entity:c" || p2.Edges[0].To != "entity:a" {
		t.Fatalf("unexpected page 2 edges: %+v", p2.Edges)
	}

	// Adding a node invalidates the cached TotalNodes count immediately.
	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: "entity:d", NodeType: "Service", Content: "D"}); err != nil {
		t.Fatalf("upsert entity:d: %v", err)
	}
	after, err := db.ListGraphAll(ctx, GraphListAllRequest{Order: "id", Limit: 1})
	if err != nil {
		t.Fatalf("after insert: %v", err)
	}
	if after.TotalNodes != 4 {
		t.Fatalf("expected TotalNodes=4 after insert, got %d", after.TotalNodes)
	}
}

func TestDropHubEntitiesCachesPassageCountAndInvalidates(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "ppr_hub_cache.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Seed 50 chunk passages: limit = max(20, 0.10*50) = 20.
	totalChunks := 50
	for i := 0; i < totalChunks; i++ {
		id := "chunk:" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: id, NodeType: "chunk", Content: id}); err != nil {
			t.Fatalf("upsert chunk: %v", err)
		}
	}
	counts := map[string]int{
		"entity:specific": 5,
		"entity:border":   25,
		"entity:hub":      50,
	}
	kept, err := db.dropHubEntities(ctx, []string{"entity:specific", "entity:border", "entity:hub"}, counts, "chunk")
	if err != nil {
		t.Fatalf("dropHubEntities first call: %v", err)
	}
	if len(kept) != 1 || kept[0] != "entity:specific" {
		t.Fatalf("expected only entity:specific kept at limit=20, got %v", kept)
	}
	// Second call hits graphAnswers cache with identical result.
	kept2, err := db.dropHubEntities(ctx, []string{"entity:specific", "entity:border", "entity:hub"}, counts, "chunk")
	if err != nil || len(kept2) != 1 || kept2[0] != "entity:specific" {
		t.Fatalf("dropHubEntities cached call: err=%v kept=%v", err, kept2)
	}
	// Adding 250 more chunks raises limit to max(20, 0.10*300)=30, invalidating the cache so entity:border is now kept.
	for i := totalChunks; i < 300; i++ {
		id := "chunk:" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: id, NodeType: "chunk", Content: id}); err != nil {
			t.Fatalf("upsert chunk %d: %v", i, err)
		}
	}
	totalChunks = 300
	kept3, err := db.dropHubEntities(ctx, []string{"entity:specific", "entity:border", "entity:hub"}, counts, "chunk")
	if err != nil || len(kept3) != 2 || kept3[0] != "entity:specific" || kept3[1] != "entity:border" {
		t.Fatalf("expected cache invalidation to keep entity:border at limit=30, got err=%v kept=%v", err, kept3)
	}

	// Verify GraphHealth folds Freshness in single pass accurately.
	health, err := db.GraphHealth(ctx, GraphHealthOptions{})
	if err != nil {
		t.Fatalf("GraphHealth: %v", err)
	}
	if health.Freshness == nil || health.Freshness.LiveNodes != totalChunks {
		t.Fatalf("expected Freshness.LiveNodes=%d, got %+v", totalChunks, health.Freshness)
	}
}
