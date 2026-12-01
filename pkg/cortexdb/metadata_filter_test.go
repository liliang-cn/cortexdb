package cortexdb

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func metadataEq(key, value string) MetadataFilter { return MetadataFilter{"key": key, "eq": value} }

func metadataNe(key, value string) MetadataFilter { return MetadataFilter{"key": key, "ne": value} }

func metadataExists(key string, want bool) MetadataFilter {
	return MetadataFilter{"key": key, "exists": want}
}

func metadataIn(key string, values ...string) MetadataFilter {
	return MetadataFilter{"key": key, "in": values}
}

func metadataAnd(nodes ...MetadataFilter) MetadataFilter { return MetadataFilter{"and": nodes} }

func metadataOr(nodes ...MetadataFilter) MetadataFilter { return MetadataFilter{"or": nodes} }

func metadataNot(node MetadataFilter) MetadataFilter { return MetadataFilter{"not": node} }

// A filter is a tree the caller writes as JSON. Each node is one boolean
// operator over nodes, or one comparison on one key; anything else is
// refused before any SQL is written, with the reason.
func TestMetadataFilterValidation(t *testing.T) {
	// deep(n) is n levels, wide(n) n nodes, values(n) n values over two in.
	deep := func(n int) MetadataFilter {
		f := metadataEq("theme", "x")
		for range n - 1 {
			f = metadataNot(f)
		}
		return f
	}
	wide := func(n int) MetadataFilter {
		var children []MetadataFilter
		for i := range n - 1 {
			children = append(children, metadataEq("theme", fmt.Sprint(i)))
		}
		return metadataOr(children...)
	}
	// deepAnd(n) is n levels through and and or rather than not.
	deepAnd := func(n int) MetadataFilter {
		f := metadataEq("theme", "x")
		for i := range n - 1 {
			if i%2 == 0 {
				f = metadataAnd(f)
			} else {
				f = metadataOr(f)
			}
		}
		return f
	}
	values := func(n int) MetadataFilter {
		many := make([]string, n)
		for i := range many {
			many[i] = fmt.Sprint(i)
		}
		return metadataOr(metadataIn("theme", many[:n/2]...), metadataIn("nature", many[n/2:]...))
	}
	for _, tc := range []struct {
		name, json, err string
	}{
		{"eq", `{"key":"theme","eq":"security"}`, ""},
		{"ne", `{"key":"status","ne":"replaced"}`, ""},
		{"in", `{"key":"theme","in":["a","b"]}`, ""},
		{"exists", `{"key":"theme","exists":false}`, ""},
		{"and", `{"and":[{"key":"theme","eq":"a"},{"key":"nature","eq":"rule"}]}`, ""},
		{"or", `{"or":[{"key":"theme","eq":"a"},{"not":{"key":"theme","exists":true}}]}`, ""},
		{"reserved key", `{"key":"_review_status","eq":"accepted"}`, ""},
		{"hyphen", `{"key":"distinct-from","exists":true}`, ""},
		{"empty filter", `{}`, ""},
		{"empty node", `{"not":{}}`, "one operator"},
		{"name in capitals", `{"KEY":"theme","EQ":"security"}`, "unknown name"},
		{"two spellings of eq", `{"key":"theme","eq":"security","EQ":"infra"}`, "unknown name"},
		{"capitals inside", `{"and":[{"key":"theme","Eq":"a"}]}`, "unknown name"},
		{"two comparisons", `{"key":"theme","eq":"a","ne":"b"}`, "one operator"},
		{"comparison and group", `{"key":"theme","eq":"a","and":[{"key":"x","eq":"y"}]}`, "one operator"},
		{"two groups", `{"and":[{"key":"x","eq":"y"}],"or":[{"key":"x","eq":"y"}]}`, "one operator"},
		{"key alone", `{"key":"theme"}`, "one operator"},
		{"comparison without key", `{"eq":"a"}`, "needs a key"},
		{"key on a group", `{"key":"theme","not":{"key":"x","eq":"y"}}`, "one operator"},
		{"dot", `{"key":"a.b","eq":"c"}`, "key"},
		{"quote", `{"key":"a'b","eq":"c"}`, "key"},
		{"space", `{"key":"a b","eq":"c"}`, "key"},
		{"longest key", `{"key":"` + strings.Repeat("k", metadataFilterMaxKey) + `","eq":"c"}`, ""},
		{"too long", `{"key":"` + strings.Repeat("k", metadataFilterMaxKey+1) + `","eq":"c"}`, "key"},
		{"empty and", `{"and":[]}`, "empty list"},
		{"empty in", `{"key":"theme","in":[]}`, "empty list"},
		{"inner fault", `{"and":[{"key":"theme","eq":"a"},{}]}`, "one operator"},
		{"unknown name", `{"key":"theme","like":"a%"}`, "unknown field"},
		{"number value", `{"key":"theme","eq":5}`, "cannot unmarshal"},
		{"string for a list", `{"key":"theme","in":"a"}`, "cannot unmarshal"},
		{"empty in beside eq", `{"key":"theme","eq":"a","in":[]}`, "empty list"},
		{"empty or beside and", `{"and":[{"key":"theme","eq":"a"}],"or":[]}`, "empty list"},
		{"null not beside eq", `{"key":"theme","eq":"a","not":null}`, "null"},
		{"null value", `{"key":"theme","eq":null}`, "null"},
		{"null in a list", `{"key":"theme","in":["a",null]}`, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f MetadataFilter
			if err := json.Unmarshal([]byte(tc.json), &f); err != nil {
				t.Fatal(err)
			}
			err := f.Validate()
			switch {
			case tc.err == "" && err != nil:
				t.Fatalf("refused a valid filter: %v", err)
			case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
				t.Fatalf("got %v, want an error naming %q", err, tc.err)
			}
		})
	}
	for name, f := range map[string]func(int) MetadataFilter{
		"depth":          deep,
		"depth by group": deepAnd,
		"nodes":          wide,
		"values":         values,
	} {
		bound := map[string]int{"depth": metadataFilterMaxDepth, "depth by group": metadataFilterMaxDepth, "nodes": metadataFilterMaxNodes, "values": metadataFilterMaxValues}[name]
		if err := f(bound).Validate(); err != nil {
			t.Errorf("%s at the bound %d: refused: %v", name, bound, err)
		}
		if err := f(bound + 1).Validate(); err == nil || !strings.Contains(err.Error(), "at most") {
			t.Errorf("%s past the bound: got %v, want a bound named", name, err)
		}
	}
	// From the Go API a value may not even be JSON.
	if err := (MetadataFilter{"key": "theme", "eq": func() {}}).Validate(); err == nil || !strings.Contains(err.Error(), "metadata filter") {
		t.Errorf("a value JSON cannot hold: got %v", err)
	}
	var none MetadataFilter
	if err := none.Validate(); err != nil {
		t.Errorf("no filter is no constraint: %v", err)
	}
}

// metadataCorpus writes four documents that share every word, so only the
// filter decides which ones come back.
func metadataCorpus(t *testing.T, db *DB) {
	t.Helper()
	for _, r := range []KnowledgeSaveRequest{
		{KnowledgeID: "a", Content: "Cobalt valve report on Saffron Beacon.", Metadata: map[string]string{"theme": "security", "status": "current"}},
		{KnowledgeID: "b", Content: "Cobalt valve log on Saffron Beacon.", Metadata: map[string]string{"theme": "infra", "status": "current"}},
		{KnowledgeID: "c", Content: "Cobalt valve archive on Saffron Beacon.", Metadata: map[string]string{"theme": "security", "status": "replaced"}},
		{KnowledgeID: "d", Content: "Cobalt valve note on Saffron Beacon."},
	} {
		r.Entities = []ToolEntityInput{{Name: "Saffron Beacon"}}
		if _, err := db.SaveKnowledge(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
}

func knowledgeDocs(chunks []GraphRAGChunkResult) []string {
	var out []string
	for _, c := range chunks {
		if !slices.Contains(out, c.DocumentID) {
			out = append(out, c.DocumentID)
		}
	}
	slices.Sort(out)
	return out
}

// knowledge_search keeps the documents the filter admits, and only those,
// in every retrieval mode.
func TestKnowledgeSearchKeepsTheDocumentsTheMetadataFilterAdmits(t *testing.T) {
	cases := []struct {
		name   string
		filter MetadataFilter
		want   []string
	}{
		{"eq", metadataEq("theme", "security"), []string{"a", "c"}},
		{"ne keeps a missing key", metadataNe("status", "replaced"), []string{"a", "b", "d"}},
		{"in", metadataIn("theme", "security", "infra"), []string{"a", "b", "c"}},
		{"exists", metadataExists("theme", true), []string{"a", "b", "c"}},
		{"missing", metadataExists("theme", false), []string{"d"}},
		{"and", metadataAnd(metadataEq("theme", "security"), metadataNe("status", "replaced")), []string{"a"}},
		{"or", metadataOr(metadataEq("theme", "infra"), metadataExists("theme", false)), []string{"b", "d"}},
		{"not", metadataNot(metadataEq("theme", "security")), []string{"b", "d"}},
		{"nothing", metadataEq("theme", "absent"), nil},
	}
	for name, db := range lexicalBackends(t) {
		t.Run(name, func(t *testing.T) {
			metadataCorpus(t, db)
			for _, mode := range []string{RetrievalModeLexical, RetrievalModeGraph, RetrievalModePPR, RetrievalModeAuto} {
				for _, tc := range cases {
					r, err := db.SearchKnowledge(t.Context(), KnowledgeSearchRequest{Query: "cobalt valve Saffron Beacon", TopK: 10, RetrievalMode: mode,
						Plan: &RetrievalPlan{Filters: &RetrievalFilters{Metadata: tc.filter}}})
					if err != nil {
						t.Fatalf("%s %s: %v", mode, tc.name, err)
					}
					if got := knowledgeDocs(r.Chunks); !slices.Equal(got, tc.want) {
						t.Errorf("%s %s: got %v, want %v", mode, tc.name, got, tc.want)
					}
					for _, h := range r.Results {
						if !slices.Contains(tc.want, h.KnowledgeID) {
							t.Errorf("%s %s: result %s outside the filter", mode, tc.name, h.KnowledgeID)
						}
					}
				}
			}
		})
	}
}

// A narrow filter still fills top_k: the documents it leaves out never take
// the places it asked for, however many of them outrank the admitted ones.
func TestMetadataFilterFillsTopK(t *testing.T) {
	for name, db := range lexicalBackends(t) {
		t.Run(name, func(t *testing.T) {
			for i := range 30 {
				if _, err := db.SaveKnowledge(t.Context(), KnowledgeSaveRequest{KnowledgeID: fmt.Sprintf("noise-%02d", i),
					Content: "amber amber amber relay", Metadata: map[string]string{"theme": "infra"}}); err != nil {
					t.Fatal(err)
				}
			}
			for i := range 3 {
				if _, err := db.SaveKnowledge(t.Context(), KnowledgeSaveRequest{KnowledgeID: fmt.Sprintf("kept-%d", i),
					Content: fmt.Sprintf("amber relay %d and a much longer passage about other matters", i), Metadata: map[string]string{"theme": "security"}}); err != nil {
					t.Fatal(err)
				}
			}
			r, err := db.SearchKnowledge(t.Context(), KnowledgeSearchRequest{Query: "amber relay", TopK: 3,
				Plan: &RetrievalPlan{Filters: &RetrievalFilters{Metadata: metadataEq("theme", "security")}}})
			if err != nil {
				t.Fatal(err)
			}
			if got := knowledgeDocs(r.Chunks); !slices.Equal(got, []string{"kept-0", "kept-1", "kept-2"}) {
				t.Errorf("got %v", got)
			}
		})
	}
}

// The filter and document_ids both hold: a document must pass each.
func TestMetadataFilterAndDocumentIDsBothHold(t *testing.T) {
	for name, db := range lexicalBackends(t) {
		t.Run(name, func(t *testing.T) {
			metadataCorpus(t, db)
			r, err := db.SearchKnowledge(t.Context(), KnowledgeSearchRequest{Query: "cobalt valve", TopK: 10,
				Plan: &RetrievalPlan{Filters: &RetrievalFilters{DocumentIDs: []string{"a", "b"}, Metadata: metadataEq("theme", "security")}}})
			if err != nil {
				t.Fatal(err)
			}
			if got := knowledgeDocs(r.Chunks); !slices.Equal(got, []string{"a"}) {
				t.Errorf("got %v, want [a]", got)
			}
		})
	}
}

// The vector lane and a recall read the same filter.
func TestMetadataFilterHoldsForVectorsAndRecall(t *testing.T) {
	embedder := newKeywordEmbedder("cobalt", "valve", "saffron")
	cfg := DefaultConfig(filepath.Join(t.TempDir(), "metadata-vector.db"))
	cfg.Dimensions = embedder.Dim()
	db, err := Open(cfg, WithEmbedder(embedder))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	metadataCorpus(t, db)
	plan := &RetrievalPlan{Filters: &RetrievalFilters{Metadata: metadataEq("theme", "infra")}}
	for _, mode := range []string{RetrievalModeAuto, RetrievalModeGraph, RetrievalModePPR} {
		r, err := db.SearchKnowledge(t.Context(), KnowledgeSearchRequest{Query: "cobalt valve", TopK: 10, RetrievalMode: mode, Plan: plan})
		if err != nil {
			t.Fatal(err)
		}
		if got := knowledgeDocs(r.Chunks); !slices.Equal(got, []string{"b"}) {
			t.Errorf("%s: got %v, want [b]", mode, got)
		}
	}
	rec, err := db.KnowledgeMemory().Recall(t.Context(), KnowledgeMemoryRecallRequest{Query: "cobalt valve", DisableMemory: true, Plan: plan, TopKKnowledge: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := knowledgeDocs(rec.Chunks); !slices.Equal(got, []string{"b"}) {
		t.Errorf("recall: got %v, want [b]", got)
	}
	recall := KnowledgeMemoryRecallRequest{Query: "cobalt valve", DisableMemory: true, Plan: plan, TopKKnowledge: 10}
	reflected, err := db.KnowledgeMemory().Reflect(t.Context(), KnowledgeMemoryReflectRequest{Recall: recall})
	if err != nil {
		t.Fatal(err)
	}
	if got := knowledgeDocs(reflected.Recall.Chunks); !slices.Equal(got, []string{"b"}) {
		t.Errorf("reflect: got %v, want [b]", got)
	}
	consolidated, err := db.KnowledgeMemory().Consolidate(t.Context(), KnowledgeMemoryConsolidateRequest{Reflect: KnowledgeMemoryReflectRequest{Recall: recall}, MemoryID: "summary", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if got := knowledgeDocs(consolidated.Recall.Chunks); !slices.Equal(got, []string{"b"}) {
		t.Errorf("consolidate: got %v, want [b]", got)
	}
	if _, err := db.SaveMemory(t.Context(), MemorySaveRequest{MemoryID: "memo", Content: "cobalt valve memo", UserID: "u"}); err != nil {
		t.Fatal(err)
	}
	pack, err := db.KnowledgeMemory().BuildContextPack(t.Context(), KnowledgeMemoryBuildContextPackRequest{Query: "cobalt valve", UserID: "u", Plan: plan, TopKKnowledge: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := knowledgeDocs(pack.Chunks); !slices.Equal(got, []string{"b"}) {
		t.Errorf("context pack: got %v, want [b]", got)
	}
	if len(pack.Memories) == 0 {
		t.Errorf("memories ignore the filter, yet none came back: %+v", pack)
	}
}

// A malformed filter is an error, never a search without it.
func TestKnowledgeSearchRefusesAMalformedMetadataFilter(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "bad-filter.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	metadataCorpus(t, db)
	_, err = db.SearchKnowledge(t.Context(), KnowledgeSearchRequest{Query: "cobalt", Plan: &RetrievalPlan{Filters: &RetrievalFilters{Metadata: MetadataFilter{"key": "a'b", "eq": ""}}}})
	if err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Fatalf("got %v, want a refusal naming the filter", err)
	}
}

// The tools that do not confine their passages refuse the filter rather
// than answer as if it were not there.
func TestToolsWithoutPassageScopeRefuseTheMetadataFilter(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "refuse-filter.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	metadataCorpus(t, db)
	plan := &RetrievalPlan{Filters: &RetrievalFilters{Metadata: metadataEq("theme", "infra")}}
	tools := db.GraphRAGTools()
	check := func(name string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "knowledge_search") {
			t.Errorf("%s: got %v, want a refusal that names knowledge_search", name, err)
		}
	}
	_, err = tools.SearchText(t.Context(), ToolSearchTextRequest{Query: "cobalt", Plan: plan})
	check("search_text", err)
	_, err = tools.SearchGraphRAGLexical(t.Context(), ToolSearchGraphRAGLexicalRequest{Query: "cobalt", Plan: plan})
	check("search_graphrag_lexical", err)
	_, err = db.SearchGraphRAG(t.Context(), "cobalt", GraphRAGQueryOptions{Plan: plan})
	check("SearchGraphRAG", err)
}

// The tool schema says where the filter holds.
func TestKnowledgeSearchSchemaDescribesTheMetadataFilter(t *testing.T) {
	filters := toolRetrievalFiltersSchema()["properties"].(map[string]any)
	m, ok := filters["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("no metadata filter in the schema: %v", filters)
	}
	desc, _ := m["description"].(string)
	for _, want := range []string{"knowledge_search", "memory_search", "search_text and search_graphrag_lexical refuse it", "eq", "ne", "in", "exists", "and", "or", "not", "Memories ignore", "256 values in all"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description does not say %q: %s", want, desc)
		}
	}
}

// A plan's filter and a caller's filter both hold; either alone passes as is.
func TestMergedMetadataFiltersBothHold(t *testing.T) {
	a, b := metadataEq("theme", "a"), metadataEq("nature", "rule")
	got := mergeRetrievalFilters(&RetrievalFilters{Metadata: a}, &RetrievalFilters{Metadata: b})
	if got == nil || fmt.Sprint(got.Metadata) != fmt.Sprint(metadataAnd(a, b)) {
		t.Errorf("both: %+v", got)
	}
	if got := mergeRetrievalFilters(nil, &RetrievalFilters{Metadata: b}); got == nil || fmt.Sprint(got.Metadata) != fmt.Sprint(b) {
		t.Errorf("caller only: %+v", got)
	}
	if got := mergeRetrievalFilters(&RetrievalFilters{Metadata: a}, nil); got == nil || fmt.Sprint(got.Metadata) != fmt.Sprint(a) {
		t.Errorf("plan only: %+v", got)
	}
}

// A value stored as a JSON number compares as its text on both databases:
// the core store takes metadata of any type.
func TestMetadataFilterComparesNumbersAsText(t *testing.T) {
	for name, db := range lexicalBackends(t) {
		t.Run(name, func(t *testing.T) {
			metadataCorpus(t, db)
			if _, err := db.SQL().ExecContext(t.Context(), db.Dialect().Rebind(`UPDATE documents SET metadata = ? WHERE id = ?`), `{"year": 2026}`, "b"); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name   string
				filter MetadataFilter
				want   []string
			}{
				{"eq", metadataEq("year", "2026"), []string{"b"}},
				{"in", metadataIn("year", "1999", "2026"), []string{"b"}},
				{"ne", metadataNe("year", "2026"), []string{"a", "c", "d"}},
			} {
				r, err := db.SearchKnowledge(t.Context(), KnowledgeSearchRequest{Query: "cobalt valve", TopK: 10,
					Plan: &RetrievalPlan{Filters: &RetrievalFilters{Metadata: tc.filter}}})
				if err != nil {
					t.Fatal(err)
				}
				if got := knowledgeDocs(r.Chunks); !slices.Equal(got, tc.want) {
					t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
				}
			}
		})
	}
}

// A value is bound, never written into the query: one shaped like SQL
// matches the document that carries it, and only that one.
func TestMetadataFilterBindsItsValues(t *testing.T) {
	sly := `x' OR '1'='1`
	for name, db := range lexicalBackends(t) {
		t.Run(name, func(t *testing.T) {
			metadataCorpus(t, db)
			if _, err := db.SaveKnowledge(t.Context(), KnowledgeSaveRequest{KnowledgeID: "e", Content: "Cobalt valve memo on Saffron Beacon.", Metadata: map[string]string{"theme": sly}}); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				filter MetadataFilter
				want   []string
			}{
				{metadataEq("theme", sly), []string{"e"}},
				{metadataIn("theme", sly), []string{"e"}},
				{metadataNe("theme", sly), []string{"a", "b", "c", "d"}},
				{metadataEq("theme", `' OR 1=1 --`), nil},
			} {
				r, err := db.SearchKnowledge(t.Context(), KnowledgeSearchRequest{Query: "cobalt valve", TopK: 10,
					Plan: &RetrievalPlan{Filters: &RetrievalFilters{Metadata: tc.filter}}})
				if err != nil {
					t.Fatalf("%v: %v", tc.filter, err)
				}
				if got := knowledgeDocs(r.Chunks); !slices.Equal(got, tc.want) {
					t.Errorf("%v: got %v, want %v", tc.filter, got, tc.want)
				}
			}
		})
	}
}

// Over MCP, which checks each call against the schema it reflects from the
// request type, the server starts and the filter reaches knowledge_search.
func TestMetadataFilterOverMCP(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "metadata-mcp.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	metadataCorpus(t, db)
	c := context.Background()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := db.NewMCPServer(MCPServerOptions{}).Connect(c, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "metadata-test"}, nil).Connect(c, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	result, err := session.CallTool(c, &mcp.CallToolParams{Name: "knowledge_search", Arguments: map[string]any{
		"query": "cobalt valve", "top_k": 10,
		"plan": map[string]any{"filters": map[string]any{"metadata": map[string]any{
			"and": []any{map[string]any{"key": "theme", "eq": "security"}, map[string]any{"not": map[string]any{"key": "status", "eq": "replaced"}}}}}},
	}})
	if err != nil || result.IsError {
		t.Fatalf("knowledge_search over MCP: %v %+v", err, result)
	}
	payload, _ := json.Marshal(result.StructuredContent)
	var out KnowledgeSearchResponse
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatal(err)
	}
	if got := knowledgeDocs(out.Chunks); !slices.Equal(got, []string{"a"}) {
		t.Errorf("got %v, want [a]", got)
	}
}

// A recall reads the filter where it builds its passage scope: a malformed
// one is an error there too, never a recall without it.
func TestRecallRefusesAMalformedMetadataFilter(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "bad-recall.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	metadataCorpus(t, db)
	for _, disable := range []bool{true, false} {
		_, err := db.KnowledgeMemory().Recall(t.Context(), KnowledgeMemoryRecallRequest{Query: "cobalt valve", DisableMemory: disable, TopKKnowledge: 10,
			Plan: &RetrievalPlan{Filters: &RetrievalFilters{Metadata: MetadataFilter{"key": "theme", "like": "sec%"}}}})
		if err == nil || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("disable_memory=%v: got %v, want a refusal naming the filter", disable, err)
		}
	}
}

// The media lane keeps the documents the filter admits, as the text lanes do;
// document_ids holds there too.
func TestMetadataFilterHoldsForTheMediaLane(t *testing.T) {
	db, tools, ctx := openMediaBrain(t, WithMediaEmbedder(newConceptEmbedder("clip-test", "heron")))
	for id, theme := range map[string]string{"kept": "security", "dropped": "infra"} {
		if _, err := tools.IngestMedia(ctx, ToolIngestMediaRequest{DocumentID: id, MediaType: "image/png", Bytes: []byte("img:heron " + id), Metadata: map[string]string{"theme": theme}}); err != nil {
			t.Fatal(err)
		}
	}
	unfiltered, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{Query: "heron", TopK: 5})
	if err != nil {
		t.Fatal(err)
	}
	if got := knowledgeDocs(unfiltered.Chunks); !slices.Equal(got, []string{"dropped", "kept"}) {
		t.Fatalf("without a filter the media lane finds %v, want both images", got)
	}
	for name, filters := range map[string]*RetrievalFilters{
		"metadata":     {Metadata: metadataEq("theme", "security")},
		"document_ids": {DocumentIDs: []string{"kept"}},
	} {
		r, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{Query: "heron", TopK: 5, Plan: &RetrievalPlan{Filters: filters}})
		if err != nil {
			t.Fatal(err)
		}
		if got := knowledgeDocs(r.Chunks); !slices.Equal(got, []string{"kept"}) {
			t.Errorf("%s: got %v, want [kept]", name, got)
		}
	}
}

// memory_search refuses a malformed filter in every mode, and a valid one
// leaves its memories alone.
func TestMemorySearchChecksTheMetadataFilterAndKeepsItsMemories(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "memory.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	metadataCorpus(t, db)
	if _, err := db.SaveMemory(t.Context(), MemorySaveRequest{MemoryID: "memo", Content: "cobalt valve memo", UserID: "u"}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{RetrievalModeLexical, RetrievalModePPR} {
		bad := MemorySearchRequest{Query: "cobalt valve", UserID: "u", RetrievalMode: mode, EntityNames: []string{"Saffron Beacon"},
			Plan: &RetrievalPlan{Filters: &RetrievalFilters{Metadata: MetadataFilter{"key": "theme", "like": "sec%"}}}}
		if _, err := db.SearchMemory(t.Context(), bad); err == nil || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("%s: got %v, want a refusal naming the filter", mode, err)
		}
		good := bad
		good.Plan = &RetrievalPlan{Filters: &RetrievalFilters{Metadata: metadataEq("theme", "nothing-has-this")}}
		r, err := db.SearchMemory(t.Context(), good)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Results) == 0 {
			t.Errorf("%s: memories ignore the filter, yet none came back", mode)
		}
	}
}
