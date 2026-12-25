package core

import (
	"context"
	"path/filepath"
	"testing"
)

// A filter's field name is spliced into the statement as a JSON path. One that
// closes the quote around it must stay a name nothing carries, not turn into
// SQL that lets every row through.
func TestAFilterFieldCannotLeaveItsQuotes(t *testing.T) {
	ctx := context.Background()
	s, err := New(filepath.Join(t.TempDir(), "f.db"), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Init(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for id, meta := range map[string]map[string]string{
		"mine": {
			"owner":    "me",
			"作者":       "我",
			`a"b`:      "quoted",
			`user's`:   "apostrophe",
			"with.dot": "dotted",
			"a b":      "spaced",
		},
		"theirs": {"owner": "them"},
	} {
		if err := s.Upsert(ctx, &Embedding{ID: id, Vector: []float32{1, 0}, Content: id, Metadata: meta}); err != nil {
			t.Fatal(err)
		}
	}
	search := func(field string, value any) []ScoredEmbedding {
		t.Helper()
		hits, err := s.SearchWithAdvancedFilter(ctx, []float32{1, 0}, AdvancedSearchOptions{
			SearchOptions: SearchOptions{TopK: 10},
			PreFilter:     NewMetadataFilter().Equal(field, value).Build(),
		})
		if err != nil {
			t.Fatalf("field %q: %v", field, err)
		}
		return hits
	}
	for _, crafted := range []string{
		"x') = 1 OR 1=1 OR json_extract(e.metadata, '$.x",
		`x") = 1 OR 1=1 --`,
		`x\"') OR 1=1 --`,
	} {
		if hits := search(crafted, "nobody"); len(hits) != 0 {
			t.Errorf("crafted field %q matched %d rows, want none", crafted, len(hits))
		}
	}
	for field, value := range map[string]string{
		"owner":    "me",
		"作者":       "我",
		`a"b`:      "quoted",
		`user's`:   "apostrophe",
		"with.dot": "dotted",
		"a b":      "spaced",
	} {
		if hits := search(field, value); len(hits) != 1 || hits[0].ID != "mine" {
			t.Errorf("field %q: %d hits, want the one row that has it", field, len(hits))
		}
	}
}
