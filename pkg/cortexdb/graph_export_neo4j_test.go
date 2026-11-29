package cortexdb

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// forNeo4jBackends runs a test on a SQLite brain and on a PostgreSQL one
// (skipped, and said so, without CORTEXDB_TEST_POSTGRES).
func forNeo4jBackends(t *testing.T, fn func(t *testing.T, db *DB)) {
	for _, b := range decisionBackends(t) {
		t.Run(b.name, func(t *testing.T) { fn(t, b.open(t)) })
	}
}

// seedNeo4jGraph writes a graph with every kind of property value an export
// has to map, a chunk the export leaves out, and edges into and out of it.
func seedNeo4jGraph(t *testing.T, db *DB) {
	t.Helper()
	ctx := context.Background()
	g := db.Graph()
	nodes := []*graph.GraphNode{
		{ID: "person:ada", NodeType: "Person", Content: "Ada Lovelace", Properties: map[string]any{
			"born":    1815,
			"big":     int64(1) << 60,
			"height":  1.65,
			"alive":   false,
			"tags":    []any{"math", "poetry; science"},
			"scores":  []any{1, 2.5},
			"mixed":   []any{"a", 1},
			"address": map[string]any{"city": "London"},
			"id":      "kept under another name",
			"ns:key":  "colon",
			"flex":    7,
		}},
		{ID: "person:charles", NodeType: "Person", Content: "Charles 'the' Babbage\nline two", Properties: map[string]any{
			"born": 1791,
			"flex": "seven",
			"tags": []any{},
		}},
		{ID: "thing:engine", NodeType: "Machine", Content: "Analytical Engine"},
		{ID: "untyped", Content: "no type"},
		{ID: "chunk:1", NodeType: "chunk", Content: "a passage of a document"},
	}
	for _, n := range nodes {
		if err := g.UpsertNode(ctx, n); err != nil {
			t.Fatalf("node %s: %v", n.ID, err)
		}
	}
	edges := []*graph.GraphEdge{
		{ID: "e1", FromNodeID: "person:ada", ToNodeID: "thing:engine", EdgeType: "wrote_about", Weight: 0.5,
			Properties: map[string]any{"year": 1843, "weight": "the edge's own"}},
		{ID: "e2", FromNodeID: "person:charles", ToNodeID: "thing:engine", EdgeType: "designed", Weight: 1},
		{ID: "e3", FromNodeID: "person:ada", ToNodeID: "untyped", Weight: 2},
		{ID: "e4", FromNodeID: "thing:engine", ToNodeID: "chunk:1", EdgeType: "mentioned_in", Weight: 1},
		{ID: "e5", FromNodeID: "untyped", ToNodeID: "chunk:1", EdgeType: "has_chunk", Weight: 1},
	}
	for _, e := range edges {
		if err := g.UpsertEdge(ctx, e); err != nil {
			t.Fatalf("edge %s: %v", e.ID, err)
		}
	}
}

// A walk in pages of two reads every entity node and every edge between
// entities once, chunks and the edges that touch them left out, and an
// untyped node kept along with its edge.
func TestGraphExportPageWalksTheEntityGraphOnce(t *testing.T) {
	forNeo4jBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		seedNeo4jGraph(t, db)

		walk := func(kind string) ([]string, []string) {
			var ids, cursors []string
			cursor := ""
			for {
				page, err := db.ExportGraphPage(ctx, GraphExportPageRequest{Kind: kind, Cursor: cursor, Limit: 2})
				if err != nil {
					t.Fatalf("%s page: %v", kind, err)
				}
				for _, n := range page.Nodes {
					ids = append(ids, n.ID)
				}
				for _, e := range page.Edges {
					ids = append(ids, e.ID)
				}
				if page.NextCursor == "" {
					return ids, cursors
				}
				cursors = append(cursors, page.NextCursor)
				cursor = page.NextCursor
			}
		}
		nodes, nodeCursors := walk("nodes")
		if want := []string{"person:ada", "person:charles", "thing:engine", "untyped"}; !reflect.DeepEqual(nodes, want) {
			t.Fatalf("nodes %v, want %v", nodes, want)
		}
		edges, _ := walk("edges")
		if want := []string{"e1", "e2", "e3"}; !reflect.DeepEqual(edges, want) {
			t.Fatalf("edges %v, want %v", edges, want)
		}

		if _, err := db.ExportGraphPage(ctx, GraphExportPageRequest{Kind: "edges", Cursor: nodeCursors[0]}); err == nil {
			t.Fatal("a node cursor was taken for an edge walk")
		}
		if _, err := db.ExportGraphPage(ctx, GraphExportPageRequest{Kind: "Nodes"}); err == nil {
			t.Fatal("an unknown kind was taken")
		}

		page, err := db.ExportGraphPage(ctx, GraphExportPageRequest{Kind: "nodes"})
		if err != nil {
			t.Fatal(err)
		}
		ada := page.Nodes[0]
		if ada.Type != "Person" || ada.Content != "Ada Lovelace" || ada.Properties["big"] != json.Number("1152921504606846976") {
			t.Fatalf("ada read back as %+v", ada)
		}
		edgePage, err := db.ExportGraphPage(ctx, GraphExportPageRequest{Kind: "edges"})
		if err != nil {
			t.Fatal(err)
		}
		if e := edgePage.Edges[0]; e.From != "person:ada" || e.To != "thing:engine" || e.Type != "wrote_about" || e.Weight != 0.5 {
			t.Fatalf("e1 read back as %+v", e)
		}
	})
}

func readNeo4jCSV(t *testing.T, path string) (header []string, rows map[string]map[string]string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	records, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	header = records[0]
	rows = map[string]map[string]string{}
	key := 0
	if header[0] == ":START_ID" {
		key = 3 // the relationship's id column
	}
	for _, rec := range records[1:] {
		row := map[string]string{}
		for i, h := range header {
			row[h] = rec[i]
		}
		rows[rec[key]] = row
	}
	return header, rows
}

// The CSV names every column with the type that holds all of its values,
// writes each value as neo4j-admin reads that type, and carries the labels,
// the relationship types and the ends.
func TestTheNeo4jCSVTypesEveryColumn(t *testing.T) {
	forNeo4jBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		seedNeo4jGraph(t, db)
		dir := t.TempDir()
		res, err := db.ExportNeo4j(ctx, Neo4jExportOptions{Dir: dir, PageSize: 2})
		if err != nil {
			t.Fatal(err)
		}
		if res.Nodes != 4 || res.Relationships != 3 || res.SkippedRelationships != 0 {
			t.Fatalf("result %+v", res)
		}
		if !strings.Contains(res.ImportCommand, "--array-delimiter=U+001F") || !strings.Contains(res.ImportCommand, "--multiline-fields=true") {
			t.Fatalf("the import command lacks the options the files need: %s", res.ImportCommand)
		}

		header, nodes := readNeo4jCSV(t, filepath.Join(dir, "nodes.csv"))
		wantHeader := []string{"id:ID", ":LABEL", "content",
			"address:string", "alive:boolean", "big:long", "born:long", "flex:string", "height:double",
			"prop_id:string", "mixed:string", "ns_key:string", "scores:double[]", "tags:string[]"}
		if !reflect.DeepEqual(header, wantHeader) {
			t.Fatalf("node header\n got %q\nwant %q", header, wantHeader)
		}
		ada := nodes["person:ada"]
		for col, want := range map[string]string{
			":LABEL":          "CortexNode\x1fPerson",
			"content":         "Ada Lovelace",
			"address:string":  `{"city":"London"}`,
			"alive:boolean":   "false",
			"big:long":        "1152921504606846976",
			"born:long":       "1815",
			"flex:string":     "7",
			"height:double":   "1.65",
			"prop_id:string":  "kept under another name",
			"mixed:string":    `["a",1]`,
			"ns_key:string":   "colon",
			"scores:double[]": "1\x1f2.5",
			"tags:string[]":   "math\x1fpoetry; science",
		} {
			if ada[col] != want {
				t.Errorf("ada %s = %q, want %q", col, ada[col], want)
			}
		}
		charles := nodes["person:charles"]
		if charles["content"] != "Charles 'the' Babbage\nline two" || charles["flex:string"] != "seven" || charles["tags:string[]"] != "" {
			t.Errorf("charles %v", charles)
		}
		if nodes["untyped"][":LABEL"] != "CortexNode" {
			t.Errorf("untyped labels %q", nodes["untyped"][":LABEL"])
		}
		if _, ok := nodes["chunk:1"]; ok {
			t.Error("the chunk was exported")
		}

		relHeader, rels := readNeo4jCSV(t, filepath.Join(dir, "relationships.csv"))
		wantRel := []string{":START_ID", ":END_ID", ":TYPE", "id", "weight:double", "prop_weight:string", "year:long"}
		if !reflect.DeepEqual(relHeader, wantRel) {
			t.Fatalf("relationship header\n got %q\nwant %q", relHeader, wantRel)
		}
		if e := rels["e1"]; e[":START_ID"] != "person:ada" || e[":END_ID"] != "thing:engine" || e[":TYPE"] != "wrote_about" ||
			e["weight:double"] != "0.5" || e["prop_weight:string"] != "the edge's own" || e["year:long"] != "1843" {
			t.Errorf("e1 %v", e)
		}
		if rels["e3"][":TYPE"] != "RELATED_TO" {
			t.Errorf("an untyped edge is %q", rels["e3"][":TYPE"])
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 2 {
			t.Errorf("the directory holds %d files, want nodes.csv and relationships.csv only", len(entries))
		}
	})
}

// The script creates the constraint the MERGEs lean on, merges every node
// under CortexNode with its type as a label and every relationship by id, and
// quotes what it writes.
func TestTheNeo4jCypherScriptMergesWhatItWrites(t *testing.T) {
	forNeo4jBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		seedNeo4jGraph(t, db)
		dir := t.TempDir()
		res, err := db.ExportNeo4j(ctx, Neo4jExportOptions{Dir: dir, Format: "cypher"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Nodes != 4 || res.Relationships != 3 {
			t.Fatalf("result %+v", res)
		}
		data, err := os.ReadFile(filepath.Join(dir, "import.cypher"))
		if err != nil {
			t.Fatal(err)
		}
		script := string(data)
		for _, want := range []string{
			"CREATE CONSTRAINT cortexdb_node_id IF NOT EXISTS FOR (n:CortexNode) REQUIRE n.id IS UNIQUE;\n",
			"MERGE (n:CortexNode {id: row.id}) SET n += row.props, n:`Person`;\n",
			"MERGE (n:CortexNode {id: row.id}) SET n += row.props;\n",
			`{id: 'person:charles', props: {` + "`born`: 1791, `content`: 'Charles \\'the\\' Babbage\\nline two', `flex`: 'seven', `tags`: []}}",
			"`big`: 1152921504606846976",
			"`height`: 1.65",
			"`scores`: [1.0, 2.5]",
			"`mixed`: '[\"a\",1]'",
			"`address`: '{\"city\":\"London\"}'",
			"`prop_id`: 'kept under another name'",
			"`ns:key`: 'colon'",
			"MERGE (a)-[r:`wrote_about` {id: row.id}]->(b) SET r += row.props;\n",
			"MERGE (a)-[r:`RELATED_TO` {id: row.id}]->(b)",
			"`prop_weight`: 'the edge\\'s own', `weight`: 0.5, `year`: 1843",
			"`weight`: 2.0",
		} {
			if !strings.Contains(script, want) {
				t.Errorf("the script lacks %s", want)
			}
		}
		if strings.Contains(script, "chunk:1") || strings.Contains(script, "has_chunk") {
			t.Error("the script carries the chunk")
		}
		if strings.Index(script, "CREATE CONSTRAINT") != 0 || strings.Index(script, "MERGE (a)") < strings.LastIndex(script, "MERGE (n:") {
			t.Error("the constraint, then the nodes, then the relationships")
		}
	})
}

// Read over the wire, a page is JSON both ways. Decoded with
// DecodeGraphExportPage it writes the same files as the store read in
// process: no integer turned into a double on the way.
func TestTheNeo4jExportIsTheSameOverTheWire(t *testing.T) {
	forNeo4jBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		seedNeo4jGraph(t, db)
		wire := func(ctx context.Context, req GraphExportPageRequest) (*GraphExportPageResponse, error) {
			page, err := db.ExportGraphPage(ctx, req)
			if err != nil {
				return nil, err
			}
			data, err := json.Marshal(page)
			if err != nil {
				return nil, err
			}
			return DecodeGraphExportPage(data)
		}
		for _, format := range []string{"csv", "cypher"} {
			local, remote := t.TempDir(), t.TempDir()
			if _, err := db.ExportNeo4j(ctx, Neo4jExportOptions{Dir: local, Format: format, PageSize: 3}); err != nil {
				t.Fatal(err)
			}
			if _, err := WriteNeo4jExport(ctx, wire, Neo4jExportOptions{Dir: remote, Format: format, PageSize: 3}); err != nil {
				t.Fatal(err)
			}
			entries, _ := os.ReadDir(local)
			for _, e := range entries {
				a, _ := os.ReadFile(filepath.Join(local, e.Name()))
				b, err := os.ReadFile(filepath.Join(remote, e.Name()))
				if err != nil || !bytes.Equal(a, b) {
					t.Errorf("%s %s differs over the wire", format, e.Name())
				}
			}
		}
	})
}

// An edge whose end was not among the nodes written, a node added after the
// nodes were read, is left out and counted rather than written for Neo4j to
// refuse.
func TestAnEdgeToANodeNotWrittenIsLeftOut(t *testing.T) {
	forNeo4jBackends(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		seedNeo4jGraph(t, db)
		hiding := func(ctx context.Context, req GraphExportPageRequest) (*GraphExportPageResponse, error) {
			page, err := db.ExportGraphPage(ctx, req)
			if err != nil {
				return nil, err
			}
			kept := page.Nodes[:0]
			for _, n := range page.Nodes {
				if n.ID != "untyped" {
					kept = append(kept, n)
				}
			}
			page.Nodes = kept
			return page, nil
		}
		for _, format := range []string{"csv", "cypher"} {
			res, err := WriteNeo4jExport(ctx, hiding, Neo4jExportOptions{Dir: t.TempDir(), Format: format})
			if err != nil {
				t.Fatal(err)
			}
			if res.Nodes != 3 || res.Relationships != 2 || res.SkippedRelationships != 1 {
				t.Errorf("%s: %+v", format, res)
			}
		}
	})
}

func TestTheNeo4jExportRefusesWhatItDoesNotKnow(t *testing.T) {
	ctx := context.Background()
	db := listAllTestDB(t)
	if _, err := db.ExportNeo4j(ctx, Neo4jExportOptions{Dir: t.TempDir(), Format: "graphml"}); err == nil {
		t.Error("an unknown format was taken")
	}
	if _, err := db.ExportNeo4j(ctx, Neo4jExportOptions{}); err == nil {
		t.Error("no directory was taken")
	}
	stuck := func(ctx context.Context, req GraphExportPageRequest) (*GraphExportPageResponse, error) {
		return &GraphExportPageResponse{Kind: req.Kind, NextCursor: "same"}, nil
	}
	if _, err := WriteNeo4jExport(ctx, stuck, Neo4jExportOptions{Dir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "did not advance") {
		t.Errorf("a cursor that does not advance: %v", err)
	}
}
