package graph

import (
	"context"
	"slices"
	"testing"
)

// buildTypeOfFixture writes hub -> aa (stored "place") and hub -> bb
// (stored "person"); typeOfFixture serves each with the other's type.
func buildTypeOfFixture(t *testing.T, g *GraphStore) {
	t.Helper()
	ctx := context.Background()
	for id, nodeType := range map[string]string{"hub": "entity", "aa": "place", "bb": "person"} {
		if err := g.UpsertNode(ctx, &GraphNode{ID: id, NodeType: nodeType, Content: id, Vector: []float32{1, 0, 0}}); err != nil {
			t.Fatalf("node %s: %v", id, err)
		}
	}
	for _, e := range []struct{ id, to string }{{"e1", "aa"}, {"e2", "bb"}} {
		if err := g.UpsertEdge(ctx, &GraphEdge{ID: e.id, FromNodeID: "hub", ToNodeID: e.to, EdgeType: "near", Weight: 1}); err != nil {
			t.Fatalf("edge %s: %v", e.id, err)
		}
	}
}

func typeOfFixture(node *GraphNode) string {
	return map[string]string{"aa": "person", "bb": "place"}[node.ID]
}

// admitAll is a step filter that admits every edge, so a walk takes the
// path that runs one.
func admitAll(_ context.Context, _ string, edges []*GraphEdge) ([]*GraphEdge, error) {
	return edges, nil
}

// TypeOf decides the type NodeTypes filters on, on every walk: breadth
// first with and without a step filter, up to a limit, and scored. Unset,
// the stored type decides.
func TestATraversalFiltersOnTheTypeTypeOfGives(t *testing.T) {
	_, g, cleanup := setupTestGraph(t)
	defer cleanup()
	buildTypeOfFixture(t, g)
	ctx := context.Background()
	ids := func(nodes []*GraphNode) []string {
		out := make([]string, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, n.ID)
		}
		slices.Sort(out)
		return out
	}
	for name, opts := range map[string]TraversalOptions{
		"breadth first":               {},
		"breadth first with a filter": {Admit: admitAll},
		"breadth first up to a limit": {Admit: admitAll, Limit: 2},
		"fast path up to a limit":     {Limit: 2},
		"scored":                      {Relations: RelationPolicies{RelationPolicyDefaultKey: {Weight: 1}}},
	} {
		for typeOf, want := range map[bool]string{false: "aa", true: "bb"} {
			opts.NodeTypes = []string{"place"}
			opts.TypeOf = nil
			if typeOf {
				opts.TypeOf = typeOfFixture
			}
			nodes, err := g.Neighbors(ctx, "hub", opts)
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(nodes); !slices.Equal(got, []string{want}) {
				t.Errorf("%s, TypeOf set %v: node_types [place] keeps %v, want [%s]", name, typeOf, got, want)
			}
			if len(opts.Relations) == 0 {
				continue
			}
			scored, err := g.ScoredNeighbors(ctx, "hub", opts)
			if err != nil {
				t.Fatal(err)
			}
			if got := neighborIDs(scored); !slices.Equal(got, []string{want}) {
				t.Errorf("ScoredNeighbors, TypeOf set %v: node_types [place] keeps %v, want [%s]", typeOf, got, want)
			}
		}
	}
}
