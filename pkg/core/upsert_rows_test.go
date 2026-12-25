package core

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func openRowsStore(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := New(filepath.Join(t.TempDir(), "rows.db"), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func countRows(t *testing.T, s *SQLiteStore, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A batch longer than one statement holds is written whole, and both text
// indexes hold every row of it.
func TestUpsertBatchWritesEveryRowOfALongBatch(t *testing.T) {
	s := openRowsStore(t)
	n := 2*upsertRowsMax + 7
	embs := make([]*Embedding, n)
	for i := range embs {
		embs[i] = &Embedding{ID: fmt.Sprintf("c%d", i), Vector: []float32{1, float32(i)}, Content: fmt.Sprintf("chunk number%d", i)}
	}
	embs[3].Content = "large " + strings.Repeat("x", upsertRowsMaxBytes)
	for range 2 { // written, then replaced
		if err := s.UpsertBatch(context.Background(), embs); err != nil {
			t.Fatal(err)
		}
		if got := countRows(t, s, `SELECT count(*) FROM embeddings`); got != n {
			t.Fatalf("%d rows, want %d", got, n)
		}
		for _, index := range []string{"chunks_fts", "chunks_fts_cjk"} {
			if got := countRows(t, s, `SELECT count(*) FROM `+index+` WHERE `+index+` MATCH 'chunk'`); got != n-1 {
				t.Fatalf("%s finds %d rows, want %d", index, got, n-1)
			}
			if _, err := s.db.Exec(`INSERT INTO ` + index + `(` + index + `, rank) VALUES('integrity-check', 1)`); err != nil {
				t.Fatalf("%s: %v", index, err)
			}
		}
	}
}

// An id given twice in a batch ends as its last row, in the table and in the
// text index.
func TestUpsertBatchKeepsTheLastOfTwoRowsWithOneID(t *testing.T) {
	s := openRowsStore(t)
	err := s.UpsertBatch(context.Background(), []*Embedding{
		{ID: "a", Vector: []float32{1, 0}, Content: "former"},
		{ID: "b", Vector: []float32{1, 0}, Content: "other"},
		{ID: "a", Vector: []float32{0, 1}, Content: "latter"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, s, `SELECT count(*) FROM embeddings WHERE id = 'a' AND content = 'latter'`); got != 1 {
		t.Fatalf("last row kept %d times, want once", got)
	}
	if got := countRows(t, s, `SELECT count(*) FROM chunks_fts WHERE chunks_fts MATCH 'former'`); got != 0 {
		t.Fatalf("the index still finds the first row %d times", got)
	}
}

// A row the store refuses is named by its index, and nothing of the batch is
// kept.
func TestUpsertBatchNamesTheRowThatFails(t *testing.T) {
	s := openRowsStore(t)
	err := s.UpsertBatch(context.Background(), []*Embedding{
		{ID: "a", Vector: []float32{1, 0}, Content: "one"},
		{ID: "b", Vector: []float32{1, 0}, Content: "two", DocID: "no such document"},
		{ID: "c", Vector: []float32{1, 0}, Content: "three"},
	})
	if err == nil || !strings.Contains(err.Error(), "failed to insert embedding at index 1") {
		t.Fatalf("err %v, want it to name index 1", err)
	}
	if got := countRows(t, s, `SELECT count(*) FROM embeddings`); got != 0 {
		t.Fatalf("%d rows kept of a failed batch", got)
	}
}
