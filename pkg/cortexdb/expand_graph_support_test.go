package cortexdb

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// expand_graph with relation_policies names, next to each scored node, the
// edges that reach it: an extractor files a relation once per document that
// states it, so a neighbor named by many documents outranks one named once,
// and the limit keeps it. The seeds carry no support.
func TestExpandGraphServesTheSupportOfEachScoredNode(t *testing.T) {
	db, tools, ctx := openIngestBrain(t, "support")
	for _, id := range []string{"entity:hub", "entity:aa", "entity:mm", "entity:zz"} {
		if err := db.graph.UpsertNode(ctx, &graph.GraphNode{ID: id, NodeType: "entity", Content: id, Vector: []float32{1, 0, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []struct{ id, from, to string }{
		{"e1", "entity:hub", "entity:aa"},
		{"e2", "entity:hub", "entity:mm"},
		{"e3", "entity:mm", "entity:hub"},
		{"e4", "entity:hub", "entity:zz"},
		{"e5", "entity:hub", "entity:zz"},
		{"e6", "entity:zz", "entity:hub"},
	} {
		if err := db.graph.UpsertEdge(ctx, &graph.GraphEdge{ID: e.id, FromNodeID: e.from, ToNodeID: e.to, EdgeType: "cites", Weight: 1}); err != nil {
			t.Fatal(err)
		}
	}
	out, err := tools.Call(ctx, "expand_graph", json.RawMessage(`{"node_ids":["entity:hub"],"max_hops":1,"limit":2,"relation_policies":{"*":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, ok := out.(*ToolExpandGraphResponse)
	if !ok {
		t.Fatalf("expand_graph returned %T", out)
	}
	if want := map[string]int{"entity:zz": 3, "entity:mm": 2}; !reflect.DeepEqual(resp.Support, want) {
		t.Fatalf("support = %v, want %v (the limit keeps the two most-supported)", resp.Support, want)
	}
	if want := map[string]float64{"entity:hub": 1, "entity:zz": 0.5, "entity:mm": 0.5}; !reflect.DeepEqual(resp.Scores, want) {
		t.Fatalf("scores = %v, want %v", resp.Scores, want)
	}

	// Without relation_policies nothing is scored, and nothing is supported.
	out, err = tools.Call(ctx, "expand_graph", json.RawMessage(`{"node_ids":["entity:hub"],"max_hops":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp := out.(*ToolExpandGraphResponse); resp.Support != nil || resp.Scores != nil {
		t.Fatalf("an unscored expansion serves support %v and scores %v", resp.Support, resp.Scores)
	}
}

// Two seeds that reach the same node: its support is the one of the seed
// that gave its score, and on equal scores the larger. A seed reached
// from another seed carries none.
func TestExpandGraphSupportFollowsTheBestSeed(t *testing.T) {
	db, tools, ctx := openIngestBrain(t, "support-seeds")
	for _, id := range []string{"entity:s1", "entity:s2", "entity:x"} {
		if err := db.graph.UpsertNode(ctx, &graph.GraphNode{ID: id, NodeType: "entity", Content: id, Vector: []float32{1, 0, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []struct{ id, from, to string }{
		{"e1", "entity:s1", "entity:x"},
		{"e2", "entity:s2", "entity:x"},
		{"e3", "entity:s2", "entity:x"},
		{"e4", "entity:s1", "entity:s2"},
	} {
		if err := db.graph.UpsertEdge(ctx, &graph.GraphEdge{ID: e.id, FromNodeID: e.from, ToNodeID: e.to, EdgeType: "cites", Weight: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for _, seeds := range []string{`["entity:s1","entity:s2"]`, `["entity:s2","entity:s1"]`} {
		out, err := tools.Call(ctx, "expand_graph", json.RawMessage(`{"node_ids":`+seeds+`,"max_hops":1,"relation_policies":{"*":{}}}`))
		if err != nil {
			t.Fatal(err)
		}
		support := out.(*ToolExpandGraphResponse).Support
		if want := map[string]int{"entity:x": 2}; !reflect.DeepEqual(support, want) {
			t.Fatalf("seeds %s: support = %v, want %v (a seed reached from the other carries none)", seeds, support, want)
		}
	}
}

// supportOf keeps the support of the nodes the response still scores: a
// node the expiry gate or the type filter took out of the scores is not
// named by its support either.
func TestSupportOfFollowsTheScores(t *testing.T) {
	got := supportOf(map[string]float64{"a": 1, "b": 0.5}, map[string]int{"b": 2, "gone": 4})
	if want := map[string]int{"b": 2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("supportOf = %v, want %v", got, want)
	}
	if got := supportOf(nil, map[string]int{"b": 2}); got != nil {
		t.Fatalf("supportOf without scores = %v, want nil", got)
	}
}

// A seed that reaches a node with a lower score does not lend it its
// support, however many edges it has.
func TestExpandGraphSupportIsNotTakenFromAWeakerSeed(t *testing.T) {
	db, tools, ctx := openIngestBrain(t, "support-weaker")
	for _, id := range []string{"entity:s1", "entity:s2", "entity:x"} {
		if err := db.graph.UpsertNode(ctx, &graph.GraphNode{ID: id, NodeType: "entity", Content: id, Vector: []float32{1, 0, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []struct{ id, from, typ string }{
		{"e1", "entity:s1", "strong"},
		{"e2", "entity:s2", "weak"},
		{"e3", "entity:s2", "weak"},
		{"e4", "entity:s2", "weak"},
	} {
		if err := db.graph.UpsertEdge(ctx, &graph.GraphEdge{ID: e.id, FromNodeID: e.from, ToNodeID: "entity:x", EdgeType: e.typ, Weight: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for _, seeds := range []string{`["entity:s1","entity:s2"]`, `["entity:s2","entity:s1"]`} {
		out, err := tools.Call(ctx, "expand_graph", json.RawMessage(`{"node_ids":`+seeds+`,"max_hops":1,"relation_policies":{"strong":{"weight":1},"weak":{"weight":0.5}}}`))
		if err != nil {
			t.Fatal(err)
		}
		resp := out.(*ToolExpandGraphResponse)
		if resp.Scores["entity:x"] != 0.5 || !reflect.DeepEqual(resp.Support, map[string]int{"entity:x": 1}) {
			t.Fatalf("seeds %s: score %v, support %v; want 0.5 from s1, with its one edge", seeds, resp.Scores["entity:x"], resp.Support)
		}
	}
}

// The support counts the edges the response would serve: a relation stated
// only by an expired document reaches the node in the walk, and is not
// counted, so it cannot decide what a limit keeps.
func TestExpandGraphSupportDoesNotCountWhatAnExpiredDocumentStates(t *testing.T) {
	db, tools, ctx := openIngestBrain(t, "support-expired")
	for _, d := range []string{"old1", "old2", "old3"} {
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: d, Content: "Old text " + d + ".", ExpiresAt: strPtr(pastInstant())}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "live", Content: "Live text."}); err != nil {
		t.Fatal(err)
	}
	call := func(name, args string) any {
		t.Helper()
		out, err := tools.Call(ctx, name, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	call("upsert_entities", `{"entities":[{"name":"Echo"},{"name":"Bravo"},{"name":"Delta"},{"name":"Charlie"}]}`)
	call("upsert_relations", `{"document_id":"live","relations":[{"from":"Echo","to":"Bravo","type":"works_with"},{"from":"Echo","to":"Delta","type":"works_with"},{"from":"Delta","to":"Echo","type":"works_with"}]}`)
	for _, d := range []string{"old1", "old2", "old3"} {
		call("upsert_relations", `{"document_id":"`+d+`","relations":[{"from":"Echo","to":"Bravo","type":"works_with"}]}`)
	}
	call("upsert_relations", `{"document_id":"old1","relations":[{"from":"Echo","to":"Charlie","type":"works_with"}]}`)
	echo, bravo, delta, charlie := EntityNodeID("Echo"), EntityNodeID("Bravo"), EntityNodeID("Delta"), EntityNodeID("Charlie")

	all := call("expand_graph", `{"node_ids":["`+echo+`"],"max_hops":1,"relation_policies":{"*":{"weight":1}}}`).(*ToolExpandGraphResponse)
	if all.Support[bravo] != 1 || all.Support[delta] != 2 {
		t.Fatalf("support = %v, want %s 1 (its live edge) and %s 2", all.Support, bravo, delta)
	}
	if _, has := all.Support[charlie]; has {
		t.Fatalf("support = %v: %s is reached only over an expired document's edge", all.Support, charlie)
	}
	// The walk and the scores do not depend on the count: as on main, the
	// node only the expired edge reaches keeps its score.
	if all.Scores[charlie] != 0.5 || all.Scores[bravo] != 0.5 || all.Scores[delta] != 0.5 {
		t.Fatalf("scores = %v, want 0.5 for %s, %s and %s", all.Scores, bravo, delta, charlie)
	}
	one := call("expand_graph", `{"node_ids":["`+echo+`"],"max_hops":1,"limit":1,"relation_policies":{"*":{"weight":1}}}`).(*ToolExpandGraphResponse)
	if _, kept := one.Scores[delta]; !kept || !reflect.DeepEqual(one.Support, map[string]int{delta: 2}) {
		t.Fatalf("limit 1 kept scores %v, support %v; want %s, which two live edges reach", one.Scores, one.Support, delta)
	}
}

// Two hops out, what lies behind an edge only an expired document states is
// not counted either: three live edges past it give no support.
func TestExpandGraphSupportDoesNotCountPastAnExpiredEdge(t *testing.T) {
	db, tools, ctx := openIngestBrain(t, "support-expired-path")
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "old", Content: "Old text.", ExpiresAt: strPtr(pastInstant())}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"live1", "live2", "live3"} {
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: d, Content: "Live text " + d + "."}); err != nil {
			t.Fatal(err)
		}
	}
	call := func(args string) {
		t.Helper()
		if _, err := tools.Call(ctx, "upsert_relations", json.RawMessage(args)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tools.Call(ctx, "upsert_entities", json.RawMessage(`{"entities":[{"name":"Echo"},{"name":"Alpha"},{"name":"Mid"},{"name":"Zulu"}]}`)); err != nil {
		t.Fatal(err)
	}
	call(`{"document_id":"live1","relations":[{"from":"Echo","to":"Alpha","type":"works_with"}]}`)
	call(`{"document_id":"old","relations":[{"from":"Echo","to":"Mid","type":"works_with"}]}`)
	for _, d := range []string{"live1", "live2", "live3"} {
		call(`{"document_id":"` + d + `","relations":[{"from":"Mid","to":"Zulu","type":"works_with"}]}`)
	}
	out, err := tools.Call(ctx, "expand_graph", json.RawMessage(`{"node_ids":["`+EntityNodeID("Echo")+`"],"max_hops":2,"relation_policies":{"*":{"weight":1}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := out.(*ToolExpandGraphResponse).Support, map[string]int{EntityNodeID("Alpha"): 1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("support = %v, want %v: Zulu is reached only past the expired Echo–Mid edge", got, want)
	}
}
