package graphflow

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

type benchStubLLM struct{}

func (benchStubLLM) GenerateJSON(_ context.Context, _, _ string) ([]byte, error) {
	return []byte(`{"title":"Cluster","summary":"Related entities.","findings":["Key finding"]}`), nil
}

func BenchmarkResolveEntitiesLinkFirst(b *testing.B) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(b.TempDir(), "resolve_bench.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	types := []string{"person", "org", "service", "concept"}
	nodes := make([]*graph.GraphNode, 0, 400)
	edges := make([]*graph.GraphEdge, 0, 800)
	for i := 0; i < 400; i++ {
		nt := types[i%len(types)]
		prefix := string(rune('a' + (i % 6)))
		name := fmt.Sprintf("%s_component_%03d", prefix, i)
		if i%25 == 1 {
			name = fmt.Sprintf("%s_component_%03d_v2", prefix, i-1)
		}
		nodes = append(nodes, &graph.GraphNode{
			ID:       fmt.Sprintf("entity:%s:%03d", nt, i),
			Content:  name,
			NodeType: nt,
		})
	}
	if _, err := db.Graph().UpsertNodesBatch(ctx, nodes); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 399; i++ {
		edges = append(edges, &graph.GraphEdge{
			ID:         fmt.Sprintf("edge:rel:%03d", i),
			FromNodeID: nodes[i].ID,
			ToNodeID:   nodes[i+1].ID,
			EdgeType:   "relates_to",
			Weight:     1.0,
		})
	}
	if _, err := db.Graph().UpsertEdgesBatch(ctx, edges); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ResolveEntities(ctx, db, ResolveOptions{DryRun: true}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBuildCommunitySummaries(b *testing.B) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(b.TempDir(), "comm_bench.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	const clusters = 20
	const perCluster = 10
	nodes := make([]*graph.GraphNode, 0, clusters*perCluster)
	edges := make([]*graph.GraphEdge, 0, clusters*perCluster*2)
	for c := 0; c < clusters; c++ {
		for i := 0; i < perCluster; i++ {
			id := fmt.Sprintf("entity:c%02d_n%02d", c, i)
			nodes = append(nodes, &graph.GraphNode{
				ID:       id,
				Content:  fmt.Sprintf("Entity %d-%d", c, i),
				NodeType: "concept",
			})
		}
		for i := 0; i < perCluster; i++ {
			from := fmt.Sprintf("entity:c%02d_n%02d", c, i)
			to1 := fmt.Sprintf("entity:c%02d_n%02d", c, (i+1)%perCluster)
			to2 := fmt.Sprintf("entity:c%02d_n%02d", c, (i+2)%perCluster)
			edges = append(edges,
				&graph.GraphEdge{ID: fmt.Sprintf("e:%d:%d:1", c, i), FromNodeID: from, ToNodeID: to1, EdgeType: "uses", Weight: 1},
				&graph.GraphEdge{ID: fmt.Sprintf("e:%d:%d:2", c, i), FromNodeID: from, ToNodeID: to2, EdgeType: "links", Weight: 1},
			)
		}
	}
	if _, err := db.Graph().UpsertNodesBatch(ctx, nodes); err != nil {
		b.Fatal(err)
	}
	if _, err := db.Graph().UpsertEdgesBatch(ctx, edges); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := BuildCommunitySummaries(ctx, db, CommunityOptions{LLM: benchStubLLM{}, MinSize: 3}); err != nil {
			b.Fatal(err)
		}
	}
}
