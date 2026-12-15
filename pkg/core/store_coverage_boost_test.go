package core

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreCRUDAdaptIVFAutoSaveAndMetadataCompare(t *testing.T) {
	ctx := context.Background()

	// 1. compareMetadataValues matrix across all branches.
	s := &SQLiteStore{}
	cases := []struct {
		a, b any
		want bool
	}{
		{nil, nil, true},
		{nil, "x", false},
		{"x", nil, false},
		{"hello", "hello", true},
		{"hello", "world", false},
		{"42", 42, true},
		{"3.5", 3.5, true},
		{"true", true, true},
		{3.5, 3.5, true},
		{3.0, 3, true},
		{3.5, "3.5", true},
		{3.5, "notnum", false},
		{5, 5, true},
		{5, 5.0, true},
		{5, "5", true},
		{5, "notint", false},
		{true, true, true},
		{true, false, false},
		{true, "true", true},
		{struct{}{}, struct{}{}, true},
	}
	for i, tc := range cases {
		if got := s.compareMetadataValues(tc.a, tc.b); got != tc.want {
			t.Errorf("compareMetadataValues case %d (%v,%v): got=%v want=%v", i, tc.a, tc.b, got, tc.want)
		}
	}
	_ = s.compareMetadataValues(true, "false")

	// 2. UpsertBatchWithAdapt + SearchWithFilter + ClearByDocID + DeleteByDocID + Clear.
	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "crud_cov.db")
	cfg.VectorDim = 4
	cfg.AutoDimAdapt = SmartAdapt
	cfg.HNSW.Enabled = true
	cfg.AutoSave = AutoSaveConfig{
		Enabled:     true,
		Interval:    25 * time.Millisecond,
		SaveOnClose: true,
		MinChanges:  1,
	}
	store, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	for _, docID := range []string{"d1", "d2"} {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO documents (id, title, content) VALUES (?, ?, ?)`, docID, docID, docID); err != nil {
			t.Fatalf("seed document %s: %v", docID, err)
		}
	}

	batch := []*Embedding{
		{ID: "a1", DocID: "d1", Collection: "default", Content: "short vec", Vector: []float32{1, 0}, Metadata: map[string]string{"env": "prod", "tier": "1"}},
		{ID: "a2", DocID: "d1", Collection: "default", Content: "long vec", Vector: []float32{0, 1, 0, 0, 0.5, 0.2}, Metadata: map[string]string{"env": "prod", "tier": "2"}},
		{ID: "a3", DocID: "d2", Collection: "default", Content: "exact vec", Vector: []float32{0, 0, 1, 0}, Metadata: map[string]string{"env": "dev", "tier": "1"}},
	}
	if err := store.UpsertBatchWithAdapt(ctx, batch); err != nil {
		t.Fatalf("UpsertBatchWithAdapt: %v", err)
	}
	// Empty UpsertBatchWithAdapt no-op.
	if err := store.UpsertBatchWithAdapt(ctx, nil); err != nil {
		t.Fatalf("empty UpsertBatchWithAdapt: %v", err)
	}

	// Exercise IncrementChanges & wait briefly for autoSaveLoop tick.
	store.IncrementChanges()
	time.Sleep(40 * time.Millisecond)

	// SearchWithFilter across HNSW and linear paths.
	hits, err := store.SearchWithFilter(ctx, []float32{1, 0, 0, 0}, SearchOptions{TopK: 5, Collection: "default"}, map[string]interface{}{"env": "prod", "tier": 1})
	if err != nil || len(hits) == 0 {
		t.Fatalf("SearchWithFilter: len=%d err=%v", len(hits), err)
	}

	if err := store.ClearByDocID(ctx, []string{"d1"}); err != nil {
		t.Fatalf("ClearByDocID: %v", err)
	}
	if err := store.DeleteByDocID(ctx, "d2"); err != nil {
		t.Fatalf("DeleteByDocID: %v", err)
	}
	if err := store.Clear(ctx); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	_ = store.Close()

	// Closed store error branches.
	if err := store.UpsertBatchWithAdapt(ctx, batch); err == nil {
		t.Errorf("expected closed error on UpsertBatchWithAdapt")
	}
	if err := store.DeleteByDocID(ctx, "d1"); err == nil {
		t.Errorf("expected closed error on DeleteByDocID")
	}
	if err := store.ClearByDocID(ctx, []string{"d1"}); err == nil {
		t.Errorf("expected closed error on ClearByDocID")
	}
	if err := store.Clear(ctx); err == nil {
		t.Errorf("expected closed error on Clear")
	}

	// 3. IVF index initialization, training, and searchWithIVF.
	ivfCfg := DefaultConfig()
	ivfCfg.Path = filepath.Join(t.TempDir(), "ivf_cov.db")
	ivfCfg.VectorDim = 4
	ivfCfg.IndexType = IndexTypeIVF
	ivfCfg.HNSW.Enabled = false
	ivfCfg.IVF = IVFConfig{
		Enabled:    true,
		NCentroids: 2,
		NProbe:     2,
	}
	ivfStore, err := NewWithConfig(ivfCfg)
	if err != nil {
		t.Fatalf("NewWithConfig IVF: %v", err)
	}
	defer func() { _ = ivfStore.Close() }()
	if err := ivfStore.Init(ctx); err != nil {
		t.Fatalf("Init IVF: %v", err)
	}
	for i, v := range [][]float32{
		{1, 0, 0, 0}, {0.9, 0.1, 0, 0}, {0.8, 0.2, 0, 0},
		{0, 1, 0, 0}, {0, 0.9, 0.1, 0}, {0, 0.8, 0.2, 0},
	} {
		if err := ivfStore.Upsert(ctx, &Embedding{
			ID:         string(rune('a' + i)),
			Collection: "default",
			Content:    "ivf item",
			Vector:     v,
		}); err != nil {
			t.Fatalf("IVF Upsert %d: %v", i, err)
		}
	}
	if err := ivfStore.TrainIndex(ctx, 2); err != nil {
		t.Fatalf("TrainIndex: %v", err)
	}
	if res, err := ivfStore.Search(ctx, []float32{1, 0, 0, 0}, SearchOptions{TopK: 3, Collection: "default"}); err != nil || len(res) == 0 {
		t.Fatalf("IVF Search: len=%d err=%v", len(res), err)
	}
}
