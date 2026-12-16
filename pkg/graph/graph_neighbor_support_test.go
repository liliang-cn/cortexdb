package graph

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// buildSupportFixture writes a hub whose neighbors all score the same at one
// hop, each named by a different number of edges, as an extractor files one
// relation per document that states it:
//
//	hub -cites-> aa                       (1 edge)
//	hub -cites-> mm, mm -cites-> hub      (2 edges, both directions)
//	hub -cites-> zz, -related-> zz, -cites-> zz   (3 edges)
//	hub -cites-> pp -cites-> far
//	hub -cites-> qq -cites-> far
//	hub -cites-> rr -cites-> dim
//	hub -cites-> far                      (1 edge at one hop, 2 more at two)
func buildSupportFixture(t *testing.T, g *GraphStore) {
	t.Helper()
	ctx := context.Background()
	for _, id := range []string{"hub", "aa", "mm", "zz", "pp", "qq", "rr", "far", "dim"} {
		if err := g.UpsertNode(ctx, &GraphNode{ID: id, NodeType: "entity", Content: id, Vector: []float32{1, 0, 0}}); err != nil {
			t.Fatalf("node %s: %v", id, err)
		}
	}
	for _, e := range []struct{ id, from, to, typ string }{
		{"e01", "hub", "aa", "cites"},
		{"e02", "hub", "mm", "cites"},
		{"e03", "mm", "hub", "cites"},
		{"e04", "hub", "zz", "cites"},
		{"e05", "hub", "zz", "related"},
		{"e06", "hub", "zz", "cites"},
		{"e07", "hub", "pp", "cites"},
		{"e08", "pp", "far", "cites"},
		{"e09", "hub", "qq", "cites"},
		{"e10", "qq", "far", "cites"},
		{"e11", "hub", "rr", "cites"},
		{"e12", "rr", "dim", "cites"},
		{"e13", "hub", "far", "cites"},
	} {
		if err := g.UpsertEdge(ctx, &GraphEdge{ID: e.id, FromNodeID: e.from, ToNodeID: e.to, EdgeType: e.typ, Weight: 1}); err != nil {
			t.Fatalf("edge %s: %v", e.id, err)
		}
	}
}

func neighborIDs(ns []ScoredNeighbor) []string {
	ids := make([]string, 0, len(ns))
	for _, n := range ns {
		ids = append(ids, n.NodeID)
	}
	return ids
}

// Neighbors that tie on score and distance come out by the number of edges
// that reach them, most first, before id: a node named by many documents is
// a closer neighbor than one named once.
func TestWeightedNeighborsTiesBreakOnSupport(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	buildSupportFixture(t, g)
	ctx := context.Background()

	got, err := g.WeightedNeighbors(ctx, "hub", 1, "both", nil, RelationPolicies{"*": {}})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		id      string
		support int
	}{{"zz", 3}, {"mm", 2}, {"aa", 1}, {"far", 1}, {"pp", 1}, {"qq", 1}, {"rr", 1}}
	if len(got) != len(want) {
		t.Fatalf("neighbors = %v", neighborIDs(got))
	}
	for i, w := range want {
		if got[i].NodeID != w.id || got[i].Support != w.support || got[i].Score != 0.5 {
			t.Fatalf("neighbor %d = %+v, want %s with support %d and score 0.5; order %v", i, got[i], w.id, w.support, neighborIDs(got))
		}
	}
}

// Support counts the edges at the depth of the neighbor's score: far is one
// hop away by one edge, and the two edges that reach it at two hops do not
// add to it.
func TestWeightedNeighborsSupportIsAtTheScoredDepth(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	buildSupportFixture(t, g)
	ctx := context.Background()

	got, err := g.WeightedNeighbors(ctx, "hub", 2, "out", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ScoredNeighbor{}
	for _, n := range got {
		byID[n.NodeID] = n
	}
	if far := byID["far"]; far.Distance != 1 || far.Support != 1 {
		t.Fatalf("far = %+v, want distance 1 and support 1", far)
	}
	if dim := byID["dim"]; dim.Distance != 2 || dim.Support != 1 {
		t.Fatalf("dim = %+v, want distance 2 and support 1", dim)
	}
}

// At two hops, a node reached through two neighbors outranks one reached
// through a single neighbor at the same score.
func TestWeightedNeighborsSupportAtTwoHops(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	buildSupportFixture(t, g)
	ctx := context.Background()

	// Without the direct edge e13, far is two hops away, reached by e08 and e10.
	if err := g.DeleteEdge(ctx, "e13"); err != nil {
		t.Fatal(err)
	}
	got, err := g.WeightedNeighbors(ctx, "hub", 2, "out", nil, RelationPolicies{"*": {}})
	if err != nil {
		t.Fatal(err)
	}
	var twoHops []ScoredNeighbor
	for _, n := range got {
		if n.Distance == 2 {
			twoHops = append(twoHops, n)
		}
	}
	if len(twoHops) != 2 || twoHops[0].NodeID != "far" || twoHops[0].Support != 2 || twoHops[1].NodeID != "dim" || twoHops[1].Support != 1 {
		t.Fatalf("two hops = %+v, want far (support 2) before dim (support 1)", twoHops)
	}
}

// The limit of ScoredNeighbors keeps the best-supported neighbors among
// equal scores, not the first ids: a hub of more neighbors than the limit
// keeps the one named most.
func TestScoredNeighborsLimitKeepsSupport(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	buildSupportFixture(t, g)
	ctx := context.Background()

	got, err := g.ScoredNeighbors(ctx, "hub", TraversalOptions{MaxDepth: 1, Direction: "both", Limit: 2, Relations: RelationPolicies{"*": {}}})
	if err != nil {
		t.Fatal(err)
	}
	if ids := neighborIDs(got); len(ids) != 2 || ids[0] != "zz" || ids[1] != "mm" {
		t.Fatalf("limit 2 kept %v, want [zz mm]", ids)
	}
}

// writeEdges writes the nodes the edges name, then the edges, weight 1.
func writeEdges(t *testing.T, g *GraphStore, edges [][4]string) {
	t.Helper()
	ctx := context.Background()
	seen := map[string]bool{}
	for _, e := range edges {
		for _, id := range []string{e[1], e[2]} {
			if seen[id] {
				continue
			}
			seen[id] = true
			if err := g.UpsertNode(ctx, &GraphNode{ID: id, NodeType: "entity", Content: id, Vector: []float32{1, 0, 0}}); err != nil {
				t.Fatalf("node %s: %v", id, err)
			}
		}
		if err := g.UpsertEdge(ctx, &GraphEdge{ID: e[0], FromNodeID: e[1], ToNodeID: e[2], EdgeType: e[3], Weight: 1}); err != nil {
			t.Fatalf("edge %s: %v", e[0], err)
		}
	}
}

func supportsOf(ns []ScoredNeighbor) map[string]int {
	out := map[string]int{}
	for _, n := range ns {
		out[n.NodeID] = n.Support
	}
	return out
}

// Only the edges that give a node its score count: an edge of a type the
// policies weigh lower reaches the node all the same, and is not counted.
func TestWeightedNeighborsSupportCountsOnlyTheEdgesThatGiveTheScore(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"a1", "hub", "alpha", "works_at"}, {"a2", "hub", "alpha", "works_at"},
		{"b1", "hub", "bravo", "works_at"},
		{"b2", "hub", "bravo", "co_occurs_with"}, {"b3", "hub", "bravo", "co_occurs_with"},
		{"b4", "hub", "bravo", "co_occurs_with"}, {"b5", "hub", "bravo", "co_occurs_with"},
	})
	got, err := g.WeightedNeighbors(context.Background(), "hub", 1, "both", nil, RelationPolicies{"works_at": {Weight: 1}, "*": {Weight: 0.1}})
	if err != nil {
		t.Fatal(err)
	}
	if ids := neighborIDs(got); len(ids) != 2 || ids[0] != "alpha" || got[0].Support != 2 || got[1].Support != 1 {
		t.Fatalf("got %+v, want alpha (2 works_at) before bravo (1 works_at; its co_occurs_with edges give no score)", got)
	}
}

// At two hops too, a path weaker than the best does not count.
func TestWeightedNeighborsSupportAtTwoHopsCountsTheBestPathsOnly(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"m1", "hub", "mid", "works_at"}, {"m2", "mid", "bravo", "works_at"},
		{"w1", "hub", "weak", "co_occurs_with"}, {"w2", "weak", "bravo", "co_occurs_with"},
		{"w3", "hub", "weak2", "co_occurs_with"}, {"w4", "weak2", "bravo", "co_occurs_with"},
	})
	got, err := g.WeightedNeighbors(context.Background(), "hub", 2, "both", nil, RelationPolicies{"works_at": {Weight: 1}, "*": {Weight: 0.1}})
	if err != nil {
		t.Fatal(err)
	}
	if s := supportsOf(got); s["bravo"] != 1 {
		t.Fatalf("support = %v, want bravo 1: the two co_occurs_with paths are weaker than the works_at one", s)
	}
}

// Edges the policies refuse, or that edge_types leaves out, are not followed,
// and so not counted.
func TestWeightedNeighborsSupportLeavesOutTheEdgesTheWalkDoesNotTake(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"a1", "hub", "alpha", "cites"}, {"a2", "hub", "alpha", "cites"},
		{"b1", "hub", "bravo", "cites"}, {"b2", "hub", "bravo", "mentions"}, {"b3", "hub", "bravo", "mentions"},
		{"b4", "hub", "bravo", "related"}, {"b5", "hub", "bravo", "related"},
	})
	ctx := context.Background()
	refused, err := g.WeightedNeighbors(ctx, "hub", 1, "both", nil, RelationPolicies{"mentions": {Weight: -1}, "*": {Weight: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if s := supportsOf(refused); s["alpha"] != 2 || s["bravo"] != 3 {
		t.Fatalf("with mentions refused, support = %v, want alpha 2, bravo 3", s)
	}
	typed, err := g.WeightedNeighbors(ctx, "hub", 1, "both", []string{"cites"}, RelationPolicies{"*": {Weight: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if s := supportsOf(typed); s["alpha"] != 2 || s["bravo"] != 1 || typed[0].NodeID != "alpha" {
		t.Fatalf("with edge_types cites, support = %v, order %v; want alpha 2 first, bravo 1", s, neighborIDs(typed))
	}
}

// Two nodes may tie on score at different distances (a weight above 1 makes
// the farther one score as much): the nearer comes first whatever its
// support, so a limit keeps the node a farther one is reached through.
func TestWeightedNeighborsDistanceComesBeforeSupport(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"n1", "hub", "near", "cites"},
		{"s1", "hub", "via1", "strong"}, {"s2", "via1", "far", "cites"},
		{"s3", "hub", "via2", "strong"}, {"s4", "via2", "far", "cites"},
	})
	got, err := g.WeightedNeighbors(context.Background(), "hub", 2, "both", nil, RelationPolicies{"strong": {Weight: 1.5}, "cites": {Weight: 1}})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ScoredNeighbor{}
	pos := map[string]int{}
	for i, n := range got {
		byID[n.NodeID], pos[n.NodeID] = n, i
	}
	far, near := byID["far"], byID["near"]
	if far.Score != near.Score || far.Distance != 2 || near.Distance != 1 || far.Support != 2 || near.Support != 1 {
		t.Fatalf("fixture: far %+v, near %+v, want equal scores at distances 2 and 1, supports 2 and 1", far, near)
	}
	if pos["near"] > pos["far"] {
		t.Fatalf("order %v: want near (distance 1) before far (distance 2, support 2)", neighborIDs(got))
	}
}

// The score decides before the support: a node reached by many weaker
// edges comes after one reached by a single stronger edge.
func TestWeightedNeighborsScoreComesBeforeSupport(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"a1", "hub", "alpha", "strong"},
		{"b1", "hub", "bravo", "weak"}, {"b2", "hub", "bravo", "weak"}, {"b3", "hub", "bravo", "weak"},
	})
	got, err := g.WeightedNeighbors(context.Background(), "hub", 1, "both", nil, RelationPolicies{"strong": {Weight: 1}, "weak": {Weight: 0.5}})
	if err != nil {
		t.Fatal(err)
	}
	if ids := neighborIDs(got); len(ids) != 2 || ids[0] != "alpha" || got[1].Support != 3 {
		t.Fatalf("got %+v, want alpha (score 0.5, support 1) before bravo (score 0.25, support 3)", got)
	}
}

// The stored weight of an edge does not change what it counts for: the
// support counts edges, whatever their weight.
func TestWeightedNeighborsSupportCountsEdgesWhateverTheirStoredWeight(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	ctx := context.Background()
	for _, id := range []string{"hub", "alpha"} {
		if err := g.UpsertNode(ctx, &GraphNode{ID: id, NodeType: "entity", Content: id, Vector: []float32{1, 0, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	for i, w := range []float64{0.3, 0.7, 2} {
		if err := g.UpsertEdge(ctx, &GraphEdge{ID: fmt.Sprintf("w%d", i), FromNodeID: "hub", ToNodeID: "alpha", EdgeType: "cites", Weight: w}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := g.WeightedNeighbors(ctx, "hub", 1, "both", nil, RelationPolicies{"*": {Weight: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Support != 3 {
		t.Fatalf("got %+v, want alpha with support 3", got)
	}
}

// Two paths whose weights are the same product in another order tie, though
// floating point may round them a hair apart.
func TestWeightedNeighborsEqualProductsTie(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"p1", "hub", "x1", "ta"}, {"p2", "x1", "y1", "tb"}, {"p3", "y1", "end", "tc"},
		{"q1", "hub", "x2", "tc"}, {"q2", "x2", "y2", "tb"}, {"q3", "y2", "end", "ta"},
	})
	got, err := g.WeightedNeighbors(context.Background(), "hub", 3, "both", nil, RelationPolicies{"ta": {Weight: 0.1}, "tb": {Weight: 0.2}, "tc": {Weight: 0.3}})
	if err != nil {
		t.Fatal(err)
	}
	if s := supportsOf(got); s["end"] != 2 {
		t.Fatalf("support = %v, want end 2 (0.1·0.2·0.3 and 0.3·0.2·0.1)", s)
	}
}

// The same with the paths arriving in the other order: which product comes
// first, the larger by a hair or the smaller, the two tie.
func TestWeightedNeighborsEqualProductsTieInEitherOrder(t *testing.T) {
	for _, order := range [][3]string{{"ta", "tb", "tc"}, {"tc", "tb", "ta"}} {
		_, g, cleanup := setupTestGraph(t)
		writeEdges(t, g, [][4]string{
			{"p1", "hub", "x1", order[0]}, {"p2", "x1", "y1", order[1]}, {"p3", "y1", "end", order[2]},
			{"q1", "hub", "x2", order[2]}, {"q2", "x2", "y2", order[1]}, {"q3", "y2", "end", order[0]},
		})
		got, err := g.WeightedNeighbors(context.Background(), "hub", 3, "both", nil, RelationPolicies{"ta": {Weight: 0.1}, "tb": {Weight: 0.2}, "tc": {Weight: 0.3}})
		cleanup()
		if err != nil {
			t.Fatal(err)
		}
		if s := supportsOf(got); s["end"] != 2 {
			t.Fatalf("order %v: support = %v, want end 2", order, s)
		}
	}
}

// Weights that differ by more than rounding do not tie: the tolerance is
// for the last bits of a product, not for close weights.
func TestWeightedNeighborsCloseWeightsDoNotTie(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{{"a1", "hub", "alpha", "ta"}, {"b1", "hub", "alpha", "tb"}})
	got, err := g.WeightedNeighbors(context.Background(), "hub", 1, "both", nil, RelationPolicies{"ta": {Weight: 0.5}, "tb": {Weight: 0.5000001}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Support != 1 {
		t.Fatalf("got %+v, want alpha with support 1: 0.5 and 0.5000001 are two weights", got)
	}
	if !sameWeight(0.1*0.2*0.3, 0.3*0.2*0.1) || sameWeight(0.5, 0.5000001) || sameWeight(1, 1+1e-9) {
		t.Fatal("sameWeight: want equal products to match and 1e-7, 1e-9 apart not to")
	}
}

// A node whose best weight comes over an uncounted edge passes no support
// on, though a weaker counted edge reaches it too: what lies behind it is
// counted only along its best path.
func TestScoredNeighborsCountsBehindTheBestPathOnly(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"a1", "hub", "alpha", "strong"},
		{"hidden1", "hub", "mid", "strong"}, {"w1", "hub", "mid", "weak"},
		{"z1", "mid", "zulu", "strong"}, {"z2", "mid", "zulu", "strong"}, {"z3", "mid", "zulu", "strong"},
	})
	count := func(_ context.Context, _ string, edges []*GraphEdge) ([]*GraphEdge, error) {
		var kept []*GraphEdge
		for _, e := range edges {
			if e.ID != "hidden1" {
				kept = append(kept, e)
			}
		}
		return kept, nil
	}
	got, err := g.ScoredNeighbors(context.Background(), "hub", TraversalOptions{MaxDepth: 2, Direction: "both", Relations: RelationPolicies{"strong": {Weight: 1}, "weak": {Weight: 0.5}}, Count: count})
	if err != nil {
		t.Fatal(err)
	}
	if s := supportsOf(got); s["zulu"] != 0 || s["mid"] != 0 || s["alpha"] != 1 {
		t.Fatalf("support = %v, want zulu 0 and mid 0 (its best edge is not counted), alpha 1", s)
	}
}

// Count, when set, is the part of the edges the support counts: the walk and
// the scores are the same, and an edge it leaves out is not counted.
func TestScoredNeighborsCountsOnlyWhatCountLets(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"a1", "hub", "alpha", "cites"}, {"a2", "hub", "alpha", "cites"},
		{"b1", "hub", "bravo", "cites"}, {"hidden1", "hub", "bravo", "cites"}, {"hidden2", "hub", "bravo", "cites"},
		{"hidden3", "hub", "charlie", "cites"},
	})
	count := func(_ context.Context, _ string, edges []*GraphEdge) ([]*GraphEdge, error) {
		var kept []*GraphEdge
		for _, e := range edges {
			if len(e.ID) < 6 || e.ID[:6] != "hidden" {
				kept = append(kept, e)
			}
		}
		return kept, nil
	}
	ctx := context.Background()
	plain, err := g.ScoredNeighbors(ctx, "hub", TraversalOptions{MaxDepth: 1, Direction: "both", Relations: RelationPolicies{"*": {Weight: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	counted, err := g.ScoredNeighbors(ctx, "hub", TraversalOptions{MaxDepth: 1, Direction: "both", Relations: RelationPolicies{"*": {Weight: 1}}, Count: count})
	if err != nil {
		t.Fatal(err)
	}
	if s := supportsOf(plain); s["bravo"] != 3 || s["charlie"] != 1 {
		t.Fatalf("without Count, support = %v, want bravo 3, charlie 1", s)
	}
	s := supportsOf(counted)
	if len(counted) != 3 || s["alpha"] != 2 || s["bravo"] != 1 || s["charlie"] != 0 || counted[0].NodeID != "alpha" {
		t.Fatalf("with Count, %+v; want the same three nodes, alpha 2 first, bravo 1, charlie 0", counted)
	}
	for i := range counted {
		if counted[i].Score != 0.5 {
			t.Fatalf("Count changed a score: %+v", counted[i])
		}
	}
}

// An error of Count stops the walk.
func TestScoredNeighborsStopsOnACountError(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{{"a1", "hub", "alpha", "cites"}})
	fail := func(context.Context, string, []*GraphEdge) ([]*GraphEdge, error) { return nil, errCountProbe }
	if _, err := g.ScoredNeighbors(context.Background(), "hub", TraversalOptions{MaxDepth: 1, Relations: RelationPolicies{"*": {Weight: 1}}, Count: fail}); err == nil {
		t.Fatal("no error")
	}
	// An error past the first node stops the walk too.
	writeEdges(t, g, [][4]string{{"a2", "alpha", "beyond", "cites"}})
	failPast := func(_ context.Context, from string, edges []*GraphEdge) ([]*GraphEdge, error) {
		if from == "alpha" {
			return nil, errCountProbe
		}
		return edges, nil
	}
	if _, err := g.ScoredNeighbors(context.Background(), "hub", TraversalOptions{MaxDepth: 2, Relations: RelationPolicies{"*": {Weight: 1}}, Count: failPast}); err == nil {
		t.Fatal("no error from alpha")
	}
}

var errCountProbe = errors.New("count probe")

// A node whose score comes over an edge Count leaves out has no support,
// though a weaker edge Count keeps reaches it.
func TestScoredNeighborsSupportIsNoneWhenTheScoreComesOverAnUncountedEdge(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{{"hidden1", "hub", "alpha", "strong"}, {"a1", "hub", "alpha", "weak"}})
	count := func(_ context.Context, _ string, edges []*GraphEdge) ([]*GraphEdge, error) {
		var kept []*GraphEdge
		for _, e := range edges {
			if e.ID != "hidden1" {
				kept = append(kept, e)
			}
		}
		return kept, nil
	}
	got, err := g.ScoredNeighbors(context.Background(), "hub", TraversalOptions{MaxDepth: 1, Relations: RelationPolicies{"strong": {Weight: 1}, "weak": {Weight: 0.5}}, Count: count})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Score != 0.5 || got[0].Support != 0 {
		t.Fatalf("got %+v, want alpha at 0.5 (its strong edge) with no support", got)
	}
}

// At two hops, an edge counts only if the path to it does: a node reached
// over an uncounted first edge has no support from what lies behind it,
// however many counted edges come after.
func TestScoredNeighborsCountsWholePaths(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	writeEdges(t, g, [][4]string{
		{"a1", "hub", "alpha", "cites"},
		{"hidden1", "hub", "mid", "cites"},
		{"z1", "mid", "zulu", "cites"}, {"z2", "mid", "zulu", "cites"}, {"z3", "mid", "zulu", "cites"},
		{"am", "alpha", "mid", "cites"}, // mid again at depth 2, so the walk stands on it twice
	})
	calls := map[string]int{}
	count := func(_ context.Context, from string, edges []*GraphEdge) ([]*GraphEdge, error) {
		calls[from]++
		var kept []*GraphEdge
		for _, e := range edges {
			if e.FromNodeID != from && e.ToNodeID != from {
				t.Errorf("count got edge %s from %s, which does not touch it", e.ID, from)
			}
			if e.ID != "hidden1" {
				kept = append(kept, e)
			}
		}
		return kept, nil
	}
	got, err := g.ScoredNeighbors(context.Background(), "hub", TraversalOptions{MaxDepth: 3, Direction: "both", Relations: RelationPolicies{"*": {Weight: 1}}, Count: count})
	if err != nil {
		t.Fatal(err)
	}
	if calls["mid"] == 0 {
		t.Fatal("count never ran from mid")
	}
	if s := supportsOf(got); s["zulu"] != 0 || s["mid"] != 0 || s["alpha"] != 1 {
		t.Fatalf("support = %v, want zulu 0 and mid 0 (behind an uncounted edge), alpha 1", s)
	}
	for node, n := range calls {
		if n != 1 {
			t.Errorf("count ran %d times from %s, want once per node", n, node)
		}
	}
}
