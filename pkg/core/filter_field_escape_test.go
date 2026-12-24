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
		"mine":   {"owner": "me", "作者": "我"},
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
	if hits := search("x') = 1 OR 1=1 OR json_extract(e.metadata, '$.x", "nobody"); len(hits) != 0 {
		t.Errorf("a crafted field name matched %d rows, want none", len(hits))
	}
	for field, value := range map[string]string{"owner": "me", "作者": "我"} {
		if hits := search(field, value); len(hits) != 1 || hits[0].ID != "mine" {
			t.Errorf("field %q: %d hits, want the one row that has it", field, len(hits))
		}
	}
}
