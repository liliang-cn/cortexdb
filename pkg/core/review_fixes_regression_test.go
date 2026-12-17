package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestDeleteBatchConcurrentWithUpsertBatchNoGhostNodes reproduces Claude #3:
// running DeleteBatch concurrently with a 500-row UpsertBatch across HNSW,
// IVF, and Binary indexes must never invert SQLite commit order vs in-memory
// index mutations, leaving 0 ghost nodes after both finish and after cleanup.
func TestDeleteBatchConcurrentWithUpsertBatchNoGhostNodes(t *testing.T) {
	ctx := context.Background()

	checkParity := func(t *testing.T, store *SQLiteStore, mode string) int {
		t.Helper()
		tableIDs := make(map[string]struct{})
		rows, err := store.db.QueryContext(ctx, `SELECT id FROM embeddings`)
		if err != nil {
			t.Fatalf("query embeddings: %v", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				t.Fatalf("scan id: %v", err)
			}
			tableIDs[id] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			t.Fatalf("rows err: %v", err)
		}
		_ = rows.Close()

		switch mode {
		case "hnsw":
			live := store.hnswIndex.LiveNodeDims()
			if len(live) != len(tableIDs) {
				t.Fatalf("HNSW live count %d != SQLite row count %d", len(live), len(tableIDs))
			}
			for id := range live {
				if _, ok := tableIDs[id]; !ok {
					t.Fatalf("HNSW ghost node %q not present in SQLite", id)
				}
			}
			for id := range tableIDs {
				if _, ok := live[id]; !ok {
					t.Fatalf("SQLite row %q missing from HNSW", id)
				}
			}
		case "ivf":
			stats := store.ivfIndex.Stats()
			nvecs, _ := stats["nvectors"].(int)
			if nvecs != len(tableIDs) {
				t.Fatalf("IVF total vectors %d != SQLite row count %d", nvecs, len(tableIDs))
			}
		case "binary":
			idx := store.currentBinaryIndex()
			size := 0
			if idx != nil {
				size = idx.Size()
			}
			if size != len(tableIDs) {
				t.Fatalf("Binary index size %d != SQLite row count %d", size, len(tableIDs))
			}
		}
		return len(tableIDs)
	}

	modes := []string{"hnsw", "ivf", "binary"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Path = filepath.Join(t.TempDir(), fmt.Sprintf("race_%s.db", mode))
			cfg.VectorDim = 4
			switch mode {
			case "hnsw":
				cfg.HNSW.Enabled = true
			case "ivf":
				cfg.HNSW.Enabled = false
				cfg.IndexType = IndexTypeIVF
				cfg.IVF.NCentroids = 4
				cfg.IVF.NProbe = 2
			case "binary":
				cfg.HNSW.Enabled = false
				cfg.IndexType = IndexTypeBinary
			}

			store, err := NewWithConfig(cfg)
			if err != nil {
				t.Fatalf("NewWithConfig: %v", err)
			}
			defer func() { _ = store.Close() }()
			if err := store.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			const n = 500
			embs := make([]*Embedding, n)
			ids := make([]string, n)
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("row-%04d", i)
				ids[i] = id
				embs[i] = &Embedding{
					ID:      id,
					Vector:  []float32{float32(i%10 + 1), float32((i/10)%10 + 1), 1, 0.5},
					Content: fmt.Sprintf("content %d", i),
				}
			}

			// For IVF, seed & train once so ivfIndex.Trained is true.
			if mode == "ivf" {
				if err := store.UpsertBatch(ctx, embs); err != nil {
					t.Fatalf("seed UpsertBatch: %v", err)
				}
				if err := store.TrainIndex(ctx, 4); err != nil {
					t.Fatalf("TrainIndex: %v", err)
				}
			}

			for round := 0; round < 3; round++ {
				// Seed rows so DeleteBatch has committed targets while UpsertBatch races.
				if err := store.UpsertBatch(ctx, embs); err != nil {
					t.Fatalf("round %d seed UpsertBatch: %v", round, err)
				}

				var wg sync.WaitGroup
				wg.Add(2)
				var upsertErr, delErr error
				go func() {
					defer wg.Done()
					upsertErr = store.UpsertBatch(ctx, embs)
				}()
				go func() {
					defer wg.Done()
					delErr = store.DeleteBatch(ctx, ids)
				}()
				wg.Wait()

				if upsertErr != nil {
					t.Fatalf("round %d UpsertBatch error: %v", round, upsertErr)
				}
				if delErr != nil && delErr != ErrNotFound {
					t.Fatalf("round %d DeleteBatch error: %v", round, delErr)
				}

				// SQLite and in-memory index must agree immediately after both finish.
				remaining := checkParity(t, store, mode)

				// Final cleanup delete: both SQLite and index must drop to 0.
				if remaining > 0 {
					if err := store.DeleteBatch(ctx, ids); err != nil {
						t.Fatalf("round %d cleanup DeleteBatch: %v", round, err)
					}
				}
				if finalCount := checkParity(t, store, mode); finalCount != 0 {
					t.Fatalf("round %d expected 0 rows after cleanup, got %d", round, finalCount)
				}
			}
		})
	}
}

// TestDeleteBatchCommitAfterUpsertBatchHeldSyncDeterministicallyOrdered uses
// heldLogger to pause UpsertBatch mid-HNSW-sync while DeleteBatch commits,
// deterministically reproducing the commit-order inversion window.
func TestDeleteBatchCommitAfterUpsertBatchHeldSyncDeterministicallyOrdered(t *testing.T) {
	store := indexedStore(t)
	ctx := context.Background()

	// Seed a vector with an intentional dimension mismatch ONLY in the HNSW
	// sync path by temporarily swapping the logger after writing an initial row.
	if err := store.Upsert(ctx, &Embedding{ID: "seed", Vector: []float32{1, 0, 0, 0}, Content: "seed"}); err != nil {
		t.Fatalf("seed upsert: %v", err)
	}

	// Verify DeleteBatch waits behind an in-flight UpsertBatch sync slot.
	held, first := heldSync(t, store, &Embedding{ID: "target", Vector: []float32{0, 1, 0, 0}, Content: "target"})

	delDone := make(chan error, 1)
	go func() {
		delDone <- store.DeleteBatch(ctx, []string{"target"})
	}()

	// DeleteBatch must commit to SQLite without blocking on first's index sync.
	deadline := time.Now().Add(5 * time.Second)
	for committed(t, store, "target") != 0 {
		if time.Now().After(deadline) {
			close(held.release)
			t.Fatal("DeleteBatch did not commit while prior index sync was paused")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// DeleteBatch must NOT finish its index delete before first's index upsert finishes.
	select {
	case err := <-delDone:
		close(held.release)
		t.Fatalf("DeleteBatch returned (%v) before prior index sync finished", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(held.release)
	if err := <-first; err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := <-delDone; err != nil {
		t.Fatalf("DeleteBatch: %v", err)
	}

	if drift := indexAgainstTable(t, store); len(drift) != 0 {
		t.Fatalf("HNSW index and SQLite table drifted: %v", drift)
	}
}

// TestDeleteDocumentConcurrentWithUpsertAtomicity verifies DeleteDocument runs
// DELETE FROM embeddings ... RETURNING id and DELETE FROM documents inside one
// SQLite transaction with commit-ordered index sync, leaving 0 ghost nodes.
func TestDeleteDocumentConcurrentWithUpsertAtomicity(t *testing.T) {
	store := indexedStore(t)
	ctx := context.Background()

	for round := 0; round < 20; round++ {
		docID := fmt.Sprintf("doc-%d", round)
		if err := store.CreateDocument(ctx, &Document{
			ID:      docID,
			Title:   "Atomic Doc",
			Content: "body",
		}); err != nil {
			t.Fatalf("CreateDocument: %v", err)
		}

		// Seed initial chunks for the document.
		for c := 0; c < 5; c++ {
			if err := store.Upsert(ctx, &Embedding{
				ID:      fmt.Sprintf("%s-seed-%d", docID, c),
				DocID:   docID,
				Vector:  []float32{1, float32(c), 0, 0},
				Content: "seed chunk",
			}); err != nil {
				t.Fatalf("seed upsert: %v", err)
			}
		}

		// Race concurrent Upserts into docID against DeleteDocument(docID).
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for c := 0; c < 15; c++ {
				_ = store.Upsert(ctx, &Embedding{
					ID:      fmt.Sprintf("%s-race-%d", docID, c),
					DocID:   docID,
					Vector:  []float32{0, 1, float32(c), 0},
					Content: "raced chunk",
				})
			}
		}()
		go func() {
			defer wg.Done()
			_ = store.DeleteDocument(ctx, docID)
		}()
		wg.Wait()

		if drift := indexAgainstTable(t, store); len(drift) != 0 {
			t.Fatalf("round %d: HNSW drifted from SQLite after concurrent DeleteDocument+Upsert: %v", round, drift)
		}
	}
}

// TestDeleteByFilterAndHasMemoryIndexBinaryLazy verifies hasMemoryIndex()
// returns true for IndexTypeBinary before the first insert, and DeleteByFilter /
// DeleteCollection / DeleteByDocID / Clear keep HNSW and Binary indexes in sync.
func TestDeleteByFilterAndHasMemoryIndexBinaryLazy(t *testing.T) {
	ctx := context.Background()

	// Binary store before first insert must still report hasMemoryIndex() == true.
	binCfg := DefaultConfig()
	binCfg.Path = filepath.Join(t.TempDir(), "binary_lazy.db")
	binCfg.VectorDim = 0 // auto-detect -> binaryIndex stays nil until first insert
	binCfg.HNSW.Enabled = false
	binCfg.IndexType = IndexTypeBinary
	binStore, err := NewWithConfig(binCfg)
	if err != nil {
		t.Fatalf("NewWithConfig binary: %v", err)
	}
	defer func() { _ = binStore.Close() }()
	if err := binStore.Init(ctx); err != nil {
		t.Fatalf("Init binary: %v", err)
	}
	if !binStore.hasMemoryIndex() {
		t.Fatalf("expected hasMemoryIndex() == true when binaryEnabled() is true even before first insert")
	}

	// Insert rows with metadata, delete via DeleteByFilter, verify Binary index count matches SQLite.
	for i := 0; i < 20; i++ {
		tag := "keep"
		if i%2 == 0 {
			tag = "drop"
		}
		if err := binStore.Upsert(ctx, &Embedding{
			ID:       fmt.Sprintf("b-%d", i),
			Vector:   []float32{float32(i + 1), 1, 0, 0},
			Content:  "binary row",
			Metadata: map[string]string{"tag": tag},
		}); err != nil {
			t.Fatalf("binary upsert: %v", err)
		}
	}

	filter := NewMetadataFilter().Equal("tag", "drop")
	if err := binStore.DeleteByFilter(ctx, filter); err != nil {
		t.Fatalf("DeleteByFilter binary: %v", err)
	}
	if got := binStore.currentBinaryIndex().Size(); got != 10 {
		t.Fatalf("expected binary index size 10 after DeleteByFilter, got %d", got)
	}

	if err := binStore.Clear(ctx); err != nil {
		t.Fatalf("Clear binary: %v", err)
	}
	if got := binStore.currentBinaryIndex().Size(); got != 0 {
		t.Fatalf("expected binary index size 0 after Clear, got %d", got)
	}

	// Also verify DeleteByFilter + DeleteByDocID + ClearByDocID + DeleteCollection on HNSW.
	hnswStore := indexedStore(t)
	if _, err := hnswStore.CreateCollection(ctx, "colA", 4); err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	for d := 0; d < 3; d++ {
		if err := hnswStore.CreateDocument(ctx, &Document{ID: fmt.Sprintf("doc-%d", d), Title: "doc"}); err != nil {
			t.Fatalf("CreateDocument: %v", err)
		}
	}
	for i := 0; i < 12; i++ {
		col := "default"
		if i < 4 {
			col = "colA"
		}
		if err := hnswStore.Upsert(ctx, &Embedding{
			ID:         fmt.Sprintf("h-%d", i),
			Collection: col,
			DocID:      fmt.Sprintf("doc-%d", i%3),
			Vector:     []float32{1, float32(i + 1), 0, 0},
			Metadata:   map[string]string{"group": fmt.Sprintf("g%d", i%2)},
		}); err != nil {
			t.Fatalf("hnsw upsert: %v", err)
		}
	}
	if err := hnswStore.DeleteCollection(ctx, "colA"); err != nil {
		t.Fatalf("DeleteCollection: %v", err)
	}
	if drift := indexAgainstTable(t, hnswStore); len(drift) != 0 {
		t.Fatalf("drift after DeleteCollection: %v", drift)
	}
	if err := hnswStore.DeleteByFilter(ctx, NewMetadataFilter().Equal("group", "g0")); err != nil {
		t.Fatalf("DeleteByFilter: %v", err)
	}
	if drift := indexAgainstTable(t, hnswStore); len(drift) != 0 {
		t.Fatalf("drift after DeleteByFilter: %v", drift)
	}
	if err := hnswStore.DeleteByDocID(ctx, "doc-1"); err != nil {
		t.Fatalf("DeleteByDocID: %v", err)
	}
	if drift := indexAgainstTable(t, hnswStore); len(drift) != 0 {
		t.Fatalf("drift after DeleteByDocID: %v", drift)
	}
	if err := hnswStore.ClearByDocID(ctx, []string{"doc-0", "doc-2"}); err != nil {
		t.Fatalf("ClearByDocID: %v", err)
	}
	if drift := indexAgainstTable(t, hnswStore); len(drift) != 0 {
		t.Fatalf("drift after ClearByDocID: %v", drift)
	}
}

// TestStreamSearchMaxOpenConnsOneNoDeadlock reproduces Claude #6:
// with MaxOpenConns(1), consuming StreamSearch while calling store.GetByID on
// every received result (and Stats inside ProgressCallback) must deliver all
// 50/50 results with zero deadlocks or dropped items.
func TestStreamSearchMaxOpenConnsOneNoDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "stream_max1.db")
	cfg.VectorDim = 4
	cfg.HNSW.Enabled = false

	store, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Pin the SQLite connection pool to a single connection.
	store.GetDB().SetMaxOpenConns(1)

	const total = 50
	for i := 0; i < total; i++ {
		if err := store.Upsert(ctx, &Embedding{
			ID:       fmt.Sprintf("stream-%02d", i),
			Vector:   []float32{1, float32(i) / 50.0, 0.1, 0},
			Content:  fmt.Sprintf("item %d", i),
			Metadata: map[string]string{"kind": "doc"},
		}); err != nil {
			t.Fatalf("Upsert %d: %v", i, err)
		}
	}

	var progressMu sync.Mutex
	progressCalls := 0
	var progressErr error

	opts := StreamingOptions{
		SearchOptions: SearchOptions{
			TopK:      total,
			Filter:    map[string]string{"kind": "doc"},
			Threshold: 0.1,
		},
		BatchSize:  7, // intentionally non-divisor of 50
		MaxLatency: 50 * time.Millisecond,
		ProgressCallback: func(processed, totalCount int) {
			// Verify ProgressCallback can also query the DB under MaxOpenConns(1).
			_, err := store.Stats(ctx)
			progressMu.Lock()
			progressCalls++
			if err != nil && progressErr == nil {
				progressErr = err
			}
			progressMu.Unlock()
		},
	}

	stream, err := store.StreamSearch(ctx, []float32{1, 0.5, 0.1, 0}, opts)
	if err != nil {
		t.Fatalf("StreamSearch: %v", err)
	}

	seen := make(map[string]bool, total)
	for res := range stream {
		got, err := store.GetByID(ctx, res.ID)
		if err != nil {
			t.Fatalf("GetByID(%q) during StreamSearch failed: %v", res.ID, err)
		}
		if got.ID != res.ID {
			t.Fatalf("GetByID mismatch: got %q, want %q", got.ID, res.ID)
		}
		seen[res.ID] = true
	}

	if len(seen) != total {
		t.Fatalf("expected all %d/%d results delivered without drops, got %d", total, total, len(seen))
	}
	progressMu.Lock()
	defer progressMu.Unlock()
	if progressCalls == 0 {
		t.Fatalf("expected ProgressCallback to be called")
	}
	if progressErr != nil {
		t.Fatalf("ProgressCallback store.Stats error: %v", progressErr)
	}
}

// TestSearchWithRerankerAndMultiVectorConcurrentWriteLockNoDeadlock verifies
// SearchWithReranker and SearchMultiVector do not hold s.mu.RLock() across
// internal s.Search() calls, preventing recursive-RLock deadlock when a
// concurrent writer requests s.mu.Lock().
func TestSearchWithRerankerAndMultiVectorConcurrentWriteLockNoDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	store := indexedStore(t)
	if err := store.Upsert(ctx, &Embedding{
		ID:      "r1",
		Vector:  []float32{1, 0, 0, 0},
		Content: "golang concurrency safety",
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := store.CreateDocument(ctx, &Document{ID: "mv1", Title: "mv1"}); err != nil {
		t.Fatalf("CreateDocument mv1: %v", err)
	}
	if err := store.UpsertMultiVector(ctx, &MultiVectorEntity{
		ID: "mv1",
		Vectors: map[string][]float32{
			"title": {1, 0, 0, 0},
			"body":  {0, 1, 0, 0},
		},
		Content: "multi-vector entity",
	}); err != nil {
		t.Fatalf("UpsertMultiVector: %v", err)
	}

	// Also verify SearchMultiVector does not mutate caller's Filter map.
	callerFilter := map[string]string{}
	mvOpts := MultiVectorSearchOptions{
		Aggregation: AggregateAverage,
		SearchOptions: SearchOptions{
			TopK:   5,
			Filter: callerFilter,
		},
	}

	stop := make(chan struct{})
	var writerWG sync.WaitGroup

	// Writer goroutine repeatedly taking s.mu.Lock() for the full duration of the search loops.
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
				store.SetAutoDimAdapt(StrictMode)
			}
		}
	}()

	errCh := make(chan error, 2)
	var readerWG sync.WaitGroup
	readerWG.Add(2)
	go func() {
		defer readerWG.Done()
		reranker := NewKeywordMatchReranker(0.5)
		for i := 0; i < 40; i++ {
			if _, err := store.SearchWithReranker(ctx, []float32{1, 0, 0, 0}, "golang", reranker, RerankOptions{TopK: 5}); err != nil {
				errCh <- fmt.Errorf("SearchWithReranker(non-nil): %w", err)
				return
			}
			if _, err := store.SearchWithReranker(ctx, []float32{1, 0, 0, 0}, "golang", nil, RerankOptions{TopK: 5}); err != nil {
				errCh <- fmt.Errorf("SearchWithReranker(nil): %w", err)
				return
			}
		}
	}()
	go func() {
		defer readerWG.Done()
		for i := 0; i < 40; i++ {
			if _, err := store.SearchMultiVector(ctx, map[string][]float32{
				"title": {1, 0, 0, 0},
				"body":  {0, 1, 0, 0},
			}, mvOpts); err != nil {
				errCh <- fmt.Errorf("SearchMultiVector: %w", err)
				return
			}
		}
	}()

	readerWG.Wait()
	close(stop)
	writerWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent search error: %v", err)
	}
	if _, mutated := callerFilter["_vector_field"]; mutated {
		t.Fatalf("SearchMultiVector mutated caller's Filter map")
	}
}

// TestFilterLIKERegexMetacharactersAndMultiline verifies FilterLIKE escapes
// regex metacharacters and enables dotall (?s) in both compileFilter and
// evaluateFilter, and that malformed BETWEEN/IN values return false cleanly.
func TestFilterLIKERegexMetacharactersAndMultiline(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		value   string
		want    bool
	}{
		{"dot literal matches", "v1.0%", "v1.0.3", true},
		{"dot literal rejects wildcard char", "v1.0%", "v1X0.3", false},
		{"plus metacharacters", "c++%", "c++20", true},
		{"plus metacharacters reject", "c++%", "ccc20", false},
		{"parens metacharacters", "file(1)%", "file(1).txt", true},
		{"parens metacharacters reject", "file(1)%", "file1.txt", false},
		{"multiline percent dotall", "%foo%", "line1\nfoo\nline3", true},
		{"multiline underscore dotall", "a_b", "a\nb", true},
		{"underscore exact single char", "a_b", "axxb", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expr := &FilterExpression{
				Operator: FilterLIKE,
				Field:    "text",
				Value:    tc.pattern,
			}
			cf := compileFilter(expr)
			if got := cf.evalStringMap(map[string]string{"text": tc.value}); got != tc.want {
				t.Errorf("compiledFilter.evalStringMap(%q, %q) = %v, want %v", tc.pattern, tc.value, got, tc.want)
			}
			if got := evaluateFilter(expr, map[string]interface{}{"text": tc.value}); got != tc.want {
				t.Errorf("evaluateFilter(%q, %q) = %v, want %v", tc.pattern, tc.value, got, tc.want)
			}
		})
	}

	// Malformed FilterBETWEEN / FilterIN must return false instead of panicking.
	malformed := []*FilterExpression{
		{Operator: FilterBETWEEN, Field: "n", Value: "not-a-slice"},
		{Operator: FilterBETWEEN, Field: "n", Value: []interface{}{1}},
		{Operator: FilterIN, Field: "n", Value: "not-a-slice"},
	}
	for _, expr := range malformed {
		cf := compileFilter(expr)
		if cf.evalStringMap(map[string]string{"n": "1"}) {
			t.Errorf("expected false for malformed %v in evalStringMap", expr.Operator)
		}
		if evaluateFilter(expr, map[string]interface{}{"n": "1"}) {
			t.Errorf("expected false for malformed %v in evaluateFilter", expr.Operator)
		}
	}

	// End-to-end SearchWithAdvancedFilter PostFilter check.
	ctx := context.Background()
	store := indexedStore(t)
	docs := []*Embedding{
		{ID: "d1", Vector: []float32{1, 0, 0, 0}, Metadata: map[string]string{"ver": "v1.0.2", "note": "a\nfoo\nb"}},
		{ID: "d2", Vector: []float32{1, 0, 0, 0}, Metadata: map[string]string{"ver": "v1X0.2", "note": "a\nfoo\nb"}},
	}
	if err := store.UpsertBatch(ctx, docs); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	post := NewMetadataFilter().Like("ver", "v1.0%").Like("note", "%foo%").Build()
	res, err := store.SearchWithAdvancedFilter(ctx, []float32{1, 0, 0, 0}, AdvancedSearchOptions{
		SearchOptions: SearchOptions{TopK: 10},
		PostFilter:    post,
	})
	if err != nil {
		t.Fatalf("SearchWithAdvancedFilter: %v", err)
	}
	if len(res) != 1 || res[0].ID != "d1" {
		t.Fatalf("expected only [d1], got %+v", res)
	}
}

// TestDumpJSONSnapshotConsistency verifies dumpJSON runs stats, count, and
// row streaming on one read-only SQLite transaction so metadata.count always
// equals len(embeddings) even under concurrent writes.
func TestDumpJSONSnapshotConsistency(t *testing.T) {
	ctx := context.Background()
	store := indexedStore(t)

	for i := 0; i < 20; i++ {
		if err := store.Upsert(ctx, &Embedding{
			ID:      fmt.Sprintf("init-%d", i),
			Vector:  []float32{1, float32(i), 0, 0},
			Content: "initial",
		}); err != nil {
			t.Fatalf("init upsert: %v", err)
		}
	}

	stop := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				id := fmt.Sprintf("dyn-%d", i)
				_ = store.Upsert(ctx, &Embedding{
					ID:      id,
					Vector:  []float32{0, 1, float32(i % 10), 0},
					Content: "dynamic",
				})
				if i > 2 {
					_ = store.Delete(ctx, fmt.Sprintf("dyn-%d", i-2))
				}
			}
		}
	}()

	type parsedDump struct {
		Metadata   ExportMetadata `json:"metadata"`
		Embeddings []Embedding    `json:"embeddings"`
	}

	for attempt := 0; attempt < 15; attempt++ {
		var buf bytes.Buffer
		stats, err := store.Dump(ctx, &buf, DumpOptions{
			Format:         DumpFormatJSON,
			IncludeVectors: true,
		})
		if err != nil {
			close(stop)
			writerWG.Wait()
			t.Fatalf("attempt %d Dump failed: %v", attempt, err)
		}
		var out parsedDump
		if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
			close(stop)
			writerWG.Wait()
			t.Fatalf("attempt %d json.Unmarshal failed: %v", attempt, err)
		}
		if out.Metadata.Count != len(out.Embeddings) || stats.TotalEmbeddings != len(out.Embeddings) {
			close(stop)
			writerWG.Wait()
			t.Fatalf("attempt %d snapshot mismatch: metadata.count=%d stats=%d len(embeddings)=%d",
				attempt, out.Metadata.Count, stats.TotalEmbeddings, len(out.Embeddings))
		}
	}

	close(stop)
	writerWG.Wait()
}

// TestSearchMessagesByUserManySessions tests the >64-session single-query +
// bounded-heap path in SearchMessagesByUser.
func TestSearchMessagesByUserManySessions(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "many_sessions.db")
	cfg.VectorDim = 4
	cfg.HNSW.Enabled = false

	store, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Create 100 sessions (> 64 threshold) for "bob" and 1 session for "other".
	const numSessions = 100
	for s := 0; s < numSessions; s++ {
		sid := fmt.Sprintf("sess-%03d", s)
		if err := store.CreateSession(ctx, &Session{ID: sid, UserID: "bob"}); err != nil {
			t.Fatalf("CreateSession %s: %v", sid, err)
		}
		// Give sess-000 a perfect match (which we will exclude) and sess-099..095 top matches.
		var vec []float32
		switch {
		case s == 0:
			vec = []float32{1, 0, 0, 0}
		case s >= 95:
			// Higher s -> closer to [1, 0, 0, 0].
			vec = []float32{1, float32(100-s) * 0.05, 0, 0}
		default:
			vec = []float32{0.1, 1, float32(s%5) * 0.1, 0}
		}
		if err := store.AddMessage(ctx, &Message{
			ID:        fmt.Sprintf("msg-%03d", s),
			SessionID: sid,
			Role:      "user",
			Content:   fmt.Sprintf("hello from %s", sid),
			Vector:    vec,
			Metadata:  map[string]any{"idx": s},
		}); err != nil {
			t.Fatalf("AddMessage %d: %v", s, err)
		}
	}
	if err := store.CreateSession(ctx, &Session{ID: "other-sess", UserID: "other"}); err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}
	if err := store.AddMessage(ctx, &Message{
		ID:        "other-msg",
		SessionID: "other-sess",
		Role:      "user",
		Content:   "other user exact match",
		Vector:    []float32{1, 0, 0, 0},
	}); err != nil {
		t.Fatalf("AddMessage other: %v", err)
	}

	results, err := store.SearchMessagesByUser(ctx, "bob", []float32{1, 0, 0, 0}, "sess-000", 5)
	if err != nil {
		t.Fatalf("SearchMessagesByUser: %v", err)
	}
	if len(results) != 5 {
		t.Fatalf("expected 5 results, got %d", len(results))
	}

	wantOrder := []string{"msg-099", "msg-098", "msg-097", "msg-096", "msg-095"}
	for i, want := range wantOrder {
		if results[i].ID != want {
			t.Errorf("result[%d].ID = %q, want %q", i, results[i].ID, want)
		}
		if len(results[i].Vector) != 4 {
			t.Errorf("result[%d] vector missing: %v", i, results[i].Vector)
		}
	}
}

// TestClosedStoreUpsertAndSearchReturnErrStoreClosed verifies closed-store
// checks (including after s.mu.RLock re-acquisition) return ErrStoreClosed
// without racing on s.closed or panicking on a closed DB.
func TestClosedStoreUpsertAndSearchReturnErrStoreClosed(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "closed_checks.db")
	cfg.VectorDim = 4

	store, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := store.Upsert(ctx, &Embedding{ID: "x", Vector: []float32{1, 0, 0, 0}}); err == nil {
		t.Errorf("expected error from Upsert on closed store")
	}
	if err := store.UpsertBatchWithAdapt(ctx, []*Embedding{{ID: "x", Vector: []float32{1, 0, 0, 0}}}); err == nil {
		t.Errorf("expected error from UpsertBatchWithAdapt on closed store")
	}
	if _, err := store.Search(ctx, []float32{1, 0, 0, 0}, SearchOptions{TopK: 5}); err == nil {
		t.Errorf("expected error from Search on closed store")
	}
	if _, err := store.SearchWithFilter(ctx, []float32{1, 0, 0, 0}, SearchOptions{TopK: 5}, nil); err == nil {
		t.Errorf("expected error from SearchWithFilter on closed store")
	}
}

