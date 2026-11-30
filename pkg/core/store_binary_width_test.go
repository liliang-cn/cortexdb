package core

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// widthStore opens a binary store whose dimension is left to detection, on
// path, as cortexdb-grpc does.
func widthStore(t *testing.T, path string) *SQLiteStore {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Path = path
	cfg.IndexType = IndexTypeBinary
	s, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func widthRows(ids []int, vectors [][]float32) []*Embedding {
	out := make([]*Embedding, 0, len(ids))
	for _, i := range ids {
		out = append(out, &Embedding{ID: fmt.Sprintf("e%02d", i), Vector: vectors[i]})
	}
	return out
}

// reopenedOverPlaceholders is a binary store reopened over six rows of 32
// dimensions — what a store filled without an embedder holds — and the
// vectors of 8 dimensions an embedder then gives for the same rows.
func reopenedOverPlaceholders(t *testing.T) (*SQLiteStore, [][]float32, string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "width.db")
	first := widthStore(t, path)
	if err := first.UpsertBatch(ctx, widthRows([]int{0, 1, 2, 3, 4, 5}, lowRankVectors(6, 32, 4, 7))); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	s := widthStore(t, path)
	if idx := s.currentBinaryIndex(); idx == nil || idx.Dim() != 32 || idx.Size() != 6 {
		t.Fatalf("the reopened store did not index its six stored vectors: %v", idx)
	}
	return s, lowRankVectors(6, 8, 4, 8), path
}

func TestABinaryStoreReopenedTakesVectorsOfAnotherWidth(t *testing.T) {
	s, narrow, _ := reopenedOverPlaceholders(t)
	if err := s.UpsertBatch(context.Background(), widthRows([]int{0}, narrow)); err != nil {
		t.Fatalf("a vector of the embedder's width was refused: %v", err)
	}
	if got := s.config.VectorDim; got != 0 {
		t.Fatalf("opening the index set the store's dimension to %d, want it left to detection", got)
	}
}

func TestARowRewrittenAtAnotherWidthLeavesTheBinaryIndex(t *testing.T) {
	s, narrow, _ := reopenedOverPlaceholders(t)
	ctx := context.Background()
	if err := s.UpsertBatch(ctx, widthRows([]int{0, 1}, narrow)); err != nil {
		t.Fatal(err)
	}
	idx := s.currentBinaryIndex()
	if idx.Dim() != 32 || idx.Size() != 4 {
		t.Fatalf("after two of six rows: width %d, %d vectors, want 32 and 4", idx.Dim(), idx.Size())
	}
	wide := lowRankVectors(6, 32, 4, 7)
	ids, _ := idx.Candidates(wide[0], 6)
	for _, id := range ids {
		if id == "e00" || id == "e01" {
			t.Fatalf("the index still shortlists %s by the vector it no longer holds: %v", id, ids)
		}
	}
	res, err := s.Search(ctx, wide[2], SearchOptions{TopK: 1})
	if err != nil || len(res) != 1 || res[0].ID != "e02" {
		t.Fatalf("search at the index's width: %v %v", res, err)
	}
}

func TestTheBinaryIndexIsRebuiltAtTheStoresWidthWhenReopened(t *testing.T) {
	s, narrow, path := reopenedOverPlaceholders(t)
	ctx := context.Background()
	if err := s.UpsertBatch(ctx, widthRows([]int{0, 1, 2, 3, 4, 5}, narrow)); err != nil {
		t.Fatal(err)
	}

	// Until the store is opened again the index keeps its width, holds
	// nothing, and a search at the new width scans the table.
	if idx := s.currentBinaryIndex(); idx.Dim() != 32 || idx.Size() != 0 {
		t.Fatalf("after all six rows: width %d, %d vectors, want 32 and 0", idx.Dim(), idx.Size())
	}
	res, err := s.Search(ctx, narrow[4], SearchOptions{TopK: 1})
	if err != nil || len(res) != 1 || res[0].ID != "e04" {
		t.Fatalf("search at the new width before reopening: %v %v", res, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	again := widthStore(t, path)
	if idx := again.currentBinaryIndex(); idx == nil || idx.Dim() != 8 || idx.Size() != 6 {
		t.Fatalf("the reopened store did not index its six rewritten vectors: %v", idx)
	}
	res, err = again.Search(ctx, narrow[4], SearchOptions{TopK: 1})
	if err != nil || len(res) != 1 || res[0].ID != "e04" {
		t.Fatalf("search at the new width after reopening: %v %v", res, err)
	}
}

// setWidthStore opens a binary store of a set dimension on path.
func setWidthStore(t *testing.T, path string, dim int) *SQLiteStore {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Path = path
	cfg.VectorDim = dim
	cfg.IndexType = IndexTypeBinary
	s, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// A store whose dimension is set keeps it: it refuses another width, and the
// width of the rows it finds at open does not replace it.
func TestABinaryStoreOfASetDimensionKeepsIt(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "set.db")
	s := setWidthStore(t, path, 32)
	if err := s.UpsertBatch(ctx, widthRows([]int{0, 1}, lowRankVectors(2, 32, 4, 7))); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertBatch(ctx, widthRows([]int{0, 1}, lowRankVectors(2, 8, 4, 8))); err == nil {
		t.Fatal("a store of 32 dimensions took vectors of 8")
	}
	if idx := s.currentBinaryIndex(); idx.Dim() != 32 || idx.Size() != 2 {
		t.Fatalf("width %d, %d vectors, want 32 and 2", idx.Dim(), idx.Size())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	other := setWidthStore(t, path, 8)
	if idx := other.currentBinaryIndex(); idx == nil || idx.Dim() != 8 || idx.Size() != 0 {
		t.Fatalf("a store set to 8 dimensions, opened over rows of 32, has the index %v", idx)
	}
	if got := other.config.VectorDim; got != 8 {
		t.Fatalf("the store's set dimension became %d", got)
	}
}
