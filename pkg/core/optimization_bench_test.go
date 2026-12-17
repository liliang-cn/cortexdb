package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestWatchAfterFuncConcurrentCancelRace stresses queuedConn.watch (context.AfterFunc)
// with concurrent queries, writes, and tight context cancellations under -race.
func TestWatchAfterFuncConcurrentCancelRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watch_race.db")
	store, err := New(path, 4)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	if _, err := store.db.Exec(`CREATE TABLE watch_test (id INTEGER PRIMARY KEY, val TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				timeout := time.Duration((i%5)+1) * 200 * time.Microsecond
				qctx, cancel := context.WithTimeout(ctx, timeout)
				if i%3 == 0 {
					_, _ = store.db.ExecContext(qctx, `INSERT INTO watch_test(val) VALUES (?)`, fmt.Sprintf("w%d-%d", worker, i))
				} else {
					rows, err := store.db.QueryContext(qctx, `SELECT COUNT(*) FROM watch_test`)
					if err == nil {
						for rows.Next() {
							var n int
							_ = rows.Scan(&n)
						}
						_ = rows.Close()
					}
				}
				cancel()
			}
		}(g)
	}
	wg.Wait()

	// After all cancelled operations, a normal write and read must succeed cleanly
	// (no stray interrupt left on any pooled connection).
	if _, err := store.db.ExecContext(ctx, `INSERT INTO watch_test(val) VALUES ('final')`); err != nil {
		t.Fatalf("post-cancel write failed: %v", err)
	}
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watch_test WHERE val = 'final'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("post-cancel read = %d (%v), want 1", count, err)
	}
}

// TestNoRecursiveRLockUnderConcurrentWriter verifies that none of the optimized
// read/write paths recursively acquire s.mu.RLock(). In Go, if goroutine A holds
// RLock and tries to RLock again while goroutine B is waiting on Lock(), both
// deadlock permanently.
func TestNoRecursiveRLockUnderConcurrentWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rlock_deadlock.db")
	store, err := New(path, 4)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	if _, err := store.CreateCollection(ctx, "colA", 4); err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	stop := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
				// Acquires s.mu.Lock(); triggers immediate deadlock on any recursive RLock.
				store.SetAutoDimAdapt(StrictMode)
			}
		}
	}()

	done := make(chan error, 1)
	go func() {
		for i := 0; i < 20; i++ {
			id := fmt.Sprintf("emb-%d", i)
			if err := store.Upsert(ctx, &Embedding{
				ID:         id,
				Collection: "colA",
				Vector:     []float32{1, 0, 0, 0},
				Content:    "hello recursive rlock test",
				Metadata:   map[string]string{"k": "v"},
			}); err != nil {
				done <- fmt.Errorf("Upsert: %w", err)
				return
			}
			if err := store.UpsertBatch(ctx, []*Embedding{
				{ID: id + "-b1", Collection: "colA", Vector: []float32{0, 1, 0, 0}, Content: "batch content one"},
				{ID: id + "-b2", Collection: "colA", Vector: []float32{0, 0, 1, 0}, Content: "batch content two"},
			}); err != nil {
				done <- fmt.Errorf("UpsertBatch: %w", err)
				return
			}
			if _, err := store.HybridSearch(ctx, []float32{1, 0, 0, 0}, "hello", HybridSearchOptions{
				SearchOptions: SearchOptions{Collection: "colA", TopK: 5},
			}); err != nil {
				done <- fmt.Errorf("HybridSearch: %w", err)
				return
			}
			if _, err := store.SearchWithDiversity(ctx, []float32{1, 0, 0, 0}, DiversitySearchOptions{
				SearchOptions: SearchOptions{Collection: "colA", TopK: 3},
			}); err != nil {
				done <- fmt.Errorf("SearchWithDiversity: %w", err)
				return
			}
			if _, err := store.GetCollectionStats(ctx, "colA"); err != nil {
				done <- fmt.Errorf("GetCollectionStats: %w", err)
				return
			}
			var buf bytes.Buffer
			if _, err := store.Dump(ctx, &buf, DefaultDumpOptions()); err != nil {
				done <- fmt.Errorf("Dump: %w", err)
				return
			}
		}
		done <- nil
	}()

	select {
	case err := <-done:
		close(stop)
		writerWG.Wait()
		if err != nil {
			t.Fatalf("operation failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		close(stop)
		t.Fatal("deadlock detected under concurrent s.mu.Lock() writer (recursive RLock)")
	}
}

func TestUpsertBatchPreResolvesCollectionsAndPreservesErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "batch_col.db")
	store, err := New(path, 3)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	colA, err := store.CreateCollection(ctx, "alpha", 3)
	if err != nil {
		t.Fatalf("CreateCollection alpha: %v", err)
	}
	if _, err := store.CreateCollection(ctx, "beta", 3); err != nil {
		t.Fatalf("CreateCollection beta: %v", err)
	}

	batch := []*Embedding{
		{ID: "e1", Collection: "alpha", Vector: []float32{1, 0, 0}, Content: "a1"},
		{ID: "e2", Collection: "beta", Vector: []float32{0, 1, 0}, Content: "b1"},
		{ID: "e3", CollectionID: colA.ID, Vector: []float32{0, 0, 1}, Content: "a2"},
		{ID: "e4", Vector: []float32{1, 1, 0}, Content: "default1"},
	}
	if err := store.UpsertBatch(ctx, batch); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	got1, err := store.GetByID(ctx, "e1")
	if err != nil || got1.Collection != "alpha" {
		t.Fatalf("e1 collection = %q (%v), want alpha", got1.Collection, err)
	}
	got2, err := store.GetByID(ctx, "e2")
	if err != nil || got2.Collection != "beta" {
		t.Fatalf("e2 collection = %q (%v), want beta", got2.Collection, err)
	}
	got4, err := store.GetByID(ctx, "e4")
	if err != nil || got4.Collection != "default" {
		t.Fatalf("e4 collection = %q (%v), want default", got4.Collection, err)
	}

	// Missing collection should return an error naming the collection.
	err = store.UpsertBatch(ctx, []*Embedding{
		{ID: "e5", Collection: "alpha", Vector: []float32{1, 0, 0}, Content: "ok"},
		{ID: "e6", Collection: "missing_col", Vector: []float32{0, 1, 0}, Content: "bad"},
	})
	if err == nil || !strings.Contains(err.Error(), "missing_col") {
		t.Fatalf("UpsertBatch missing collection err = %v, want missing_col", err)
	}

	// UpsertBatchTx with pre-resolved collections.
	tx, err := store.GetDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	txBatch := []*Embedding{
		{ID: "t1", Collection: "alpha", Vector: []float32{1, 0, 0}, Content: "tx-a"},
		{ID: "t2", Collection: "beta", Vector: []float32{0, 1, 0}, Content: "tx-b"},
	}
	if err := store.UpsertBatchTx(ctx, tx, txBatch); err != nil {
		_ = tx.Rollback()
		t.Fatalf("UpsertBatchTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if got, err := store.GetByID(ctx, "t2"); err != nil || got.Collection != "beta" {
		t.Fatalf("t2 = %+v (%v), want collection beta", got, err)
	}
}

func TestBuildPgUpsertChunkSQL(t *testing.T) {
	rows := []pgUpsertRow{
		{id: "a", collectionID: 1, vector: "[1,0]", content: "c1", docID: nil, meta: nil, acl: nil},
		{id: "b", collectionID: 2, vector: "[0,1]", content: "c2", docID: "d1", meta: `{"k":"v"}`, acl: `["u1"]`},
	}
	sqlStr, args := buildPgUpsertChunkSQL(rows)
	if len(args) != 14 {
		t.Fatalf("len(args) = %d, want 14", len(args))
	}
	if !strings.Contains(sqlStr, "($1,$2,$3,$4,$5,$6,$7),($8,$9,$10,$11,$12,$13,$14)") {
		t.Fatalf("unexpected VALUES placeholders in SQL: %s", sqlStr)
	}
	if !strings.Contains(sqlStr, "ON CONFLICT (id) DO UPDATE SET") {
		t.Fatalf("missing ON CONFLICT clause: %s", sqlStr)
	}
}

func TestNewSQLiteIndexesExist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "indexes.db")
	store, err := New(path, 4)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	wantIndexes := []string{
		"idx_messages_session_id",
		"idx_messages_session_vector",
		"idx_documents_author_created",
		"idx_documents_created_at",
		"idx_embeddings_doc_created",
		"idx_embeddings_collection_id",
		"idx_collections_name",
	}

	rows, err := store.GetDB().QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index'`)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	defer rows.Close()
	have := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		have[name] = true
	}
	for _, idx := range wantIndexes {
		if !have[idx] {
			t.Errorf("expected index %q to exist in sqlite_master", idx)
		}
	}
}

func TestSearchMessagesByUserHeapAndCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat_user_search.db")
	store, err := New(path, 4)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	for _, sess := range []*Session{
		{ID: "s1", UserID: "alice"},
		{ID: "s2", UserID: "alice"},
		{ID: "s3", UserID: "bob"},
	} {
		if err := store.CreateSession(ctx, sess); err != nil {
			t.Fatalf("CreateSession %s: %v", sess.ID, err)
		}
	}

	msgs := []*Message{
		{ID: "m1", SessionID: "s1", Role: "user", Content: "exact match", Vector: []float32{1, 0, 0, 0}, Metadata: map[string]any{"tag": "top"}},
		{ID: "m2", SessionID: "s1", Role: "assistant", Content: "no vector", Vector: nil},
		{ID: "m3", SessionID: "s2", Role: "user", Content: "close match", Vector: []float32{0.9, 0.4359, 0, 0}, Metadata: map[string]any{"tag": "second"}},
		{ID: "m4", SessionID: "s2", Role: "user", Content: "orthogonal", Vector: []float32{0, 1, 0, 0}},
		{ID: "m5", SessionID: "s3", Role: "user", Content: "bob message", Vector: []float32{1, 0, 0, 0}},
	}
	for _, m := range msgs {
		if err := store.AddMessage(ctx, m); err != nil {
			t.Fatalf("AddMessage %s: %v", m.ID, err)
		}
	}

	query := []float32{1, 0, 0, 0}
	got, err := store.SearchMessagesByUser(ctx, "alice", query, "", 2)
	if err != nil {
		t.Fatalf("SearchMessagesByUser: %v", err)
	}
	if len(got) != 2 || got[0].ID != "m1" || got[1].ID != "m3" {
		t.Fatalf("got IDs = %v, want [m1 m3]", msgIDs(got))
	}
	if got[0].Metadata["tag"] != "top" || got[1].Metadata["tag"] != "second" {
		t.Errorf("metadata mismatch: %+v, %+v", got[0].Metadata, got[1].Metadata)
	}

	// Mutating a returned vector must not corrupt the internal vector cache.
	got[0].Vector[0] = -999
	gotAgain, err := store.SearchMessagesByUser(ctx, "alice", query, "", 2)
	if err != nil {
		t.Fatalf("SearchMessagesByUser (cached): %v", err)
	}
	if len(gotAgain) != 2 || gotAgain[0].ID != "m1" || gotAgain[0].Vector[0] != 1 {
		t.Fatalf("cache was mutated or order changed: %+v", gotAgain[0])
	}

	// Exclude session s1 -> should return s2 messages only.
	excl, err := store.SearchMessagesByUser(ctx, "alice", query, "s1", 5)
	if err != nil {
		t.Fatalf("SearchMessagesByUser exclude: %v", err)
	}
	if len(excl) != 2 || excl[0].ID != "m3" || excl[1].ID != "m4" {
		t.Fatalf("exclude s1 got %v, want [m3 m4]", msgIDs(excl))
	}

	// Adding a new better message invalidates cache via SQLite trigger.
	if err := store.AddMessage(ctx, &Message{
		ID:        "m6",
		SessionID: "s2",
		Role:      "user",
		Content:   "newer exact",
		Vector:    []float32{1, 0, 0, 0},
	}); err != nil {
		t.Fatalf("AddMessage m6: %v", err)
	}
	excl2, err := store.SearchMessagesByUser(ctx, "alice", query, "s1", 1)
	if err != nil {
		t.Fatalf("SearchMessagesByUser after insert: %v", err)
	}
	if len(excl2) != 1 || excl2[0].ID != "m6" {
		t.Fatalf("after insert got %v, want [m6]", msgIDs(excl2))
	}
}

func msgIDs(msgs []*Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.ID
	}
	return out
}

func TestSearchLinearTwoPhaseLargeTopKAndGetDocumentsByType(t *testing.T) {
	path := filepath.Join(t.TempDir(), "linear_twophase.db")
	cfg := DefaultConfig()
	cfg.Path = path
	cfg.VectorDim = 4
	cfg.HNSW.Enabled = false
	store, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Insert 600 rows (> 500 chunk boundary) with mixed metadata including nil/empty.
	batch := make([]*Embedding, 600)
	for i := range batch {
		angle := float64(i) * math.Pi / 1200.0
		var meta map[string]string
		if i%100 == 0 {
			meta = map[string]string{"type": "special"}
		} else if i%3 == 0 {
			meta = map[string]string{"type": "other"}
		}
		batch[i] = &Embedding{
			ID:       fmt.Sprintf("v-%04d", i),
			Vector:   []float32{float32(math.Cos(angle)), float32(math.Sin(angle)), 0, 0},
			Content:  fmt.Sprintf("doc %d", i),
			Metadata: meta,
		}
	}
	if err := store.UpsertBatch(ctx, batch); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	// Corrupt one row's metadata JSON to verify GetDocumentsByType doesn't fail with malformed JSON.
	if _, err := store.GetDB().ExecContext(ctx, `UPDATE embeddings SET metadata = '{not-json' WHERE id = 'v-0001'`); err != nil {
		t.Fatalf("corrupt metadata: %v", err)
	}

	specials, err := store.GetDocumentsByType(ctx, "special")
	if err != nil {
		t.Fatalf("GetDocumentsByType: %v", err)
	}
	if len(specials) != 6 {
		t.Fatalf("GetDocumentsByType(special) len = %d, want 6", len(specials))
	}

	// TopK = 550 exercises chunked fetchEmbeddingsByIDs (> 500).
	res, err := store.Search(ctx, []float32{1, 0, 0, 0}, SearchOptions{TopK: 550})
	if err != nil {
		t.Fatalf("Search TopK=550: %v", err)
	}
	if len(res) != 550 {
		t.Fatalf("len(res) = %d, want 550", len(res))
	}
	if res[0].ID != "v-0000" {
		t.Errorf("top hit = %s, want v-0000", res[0].ID)
	}
	for i := 1; i < len(res); i++ {
		if res[i].Score > res[i-1].Score+1e-6 {
			t.Fatalf("results not descending at %d: %f > %f", i, res[i].Score, res[i-1].Score)
		}
	}
}

func TestDeleteBatchMultiChunkAndDeleteByFilterReturningWithHNSW(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delete_hnsw.db")
	cfg := DefaultConfig()
	cfg.Path = path
	cfg.VectorDim = 4
	cfg.HNSW.Enabled = true
	store, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Insert 600 items (> 500 chunk boundary for DeleteBatch tx)
	batch := make([]*Embedding, 600)
	ids := make([]string, 0, 520)
	for i := range batch {
		group := "keep"
		if i >= 520 && i < 560 {
			group = "purge"
		}
		batch[i] = &Embedding{
			ID:       fmt.Sprintf("d-%04d", i),
			Vector:   []float32{1, float32(i) / 600.0, 0, 0},
			Content:  fmt.Sprintf("item %d", i),
			Metadata: map[string]string{"group": group},
		}
		if i < 520 {
			ids = append(ids, batch[i].ID)
		}
	}
	if err := store.UpsertBatch(ctx, batch); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	if err := store.DeleteBatch(ctx, ids); err != nil {
		t.Fatalf("DeleteBatch: %v", err)
	}
	if err := store.DeleteByFilter(ctx, NewMetadataFilter().Equal("group", "purge")); err != nil {
		t.Fatalf("DeleteByFilter: %v", err)
	}

	stats, err := store.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Count != 40 {
		t.Fatalf("remaining count = %d, want 40", stats.Count)
	}

	// Verify HNSW search returns only remaining rows (none of the deleted IDs).
	res, err := store.Search(ctx, []float32{1, 0.99, 0, 0}, SearchOptions{TopK: 50})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res) != 40 {
		t.Fatalf("Search returned %d rows, want 40", len(res))
	}
	for _, r := range res {
		if r.Metadata["group"] != "keep" {
			t.Errorf("unexpected deleted row returned: %s (%v)", r.ID, r.Metadata)
		}
	}
}

func TestDumpStreamingJSONValidOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dump_stream.db")
	store, err := New(path, 3)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Empty dump produces valid JSON.
	var emptyBuf bytes.Buffer
	emptyStats, err := store.Dump(ctx, &emptyBuf, DefaultDumpOptions())
	if err != nil {
		t.Fatalf("Dump empty: %v", err)
	}
	if emptyStats.TotalEmbeddings != 0 {
		t.Fatalf("empty stats = %d, want 0", emptyStats.TotalEmbeddings)
	}
	var parsedEmpty struct {
		Metadata   ExportMetadata `json:"metadata"`
		Embeddings []*Embedding   `json:"embeddings"`
	}
	if err := json.Unmarshal(emptyBuf.Bytes(), &parsedEmpty); err != nil {
		t.Fatalf("invalid empty JSON: %v\n%s", err, emptyBuf.String())
	}

	// Populate and dump with IncludeVectors=false and true.
	if err := store.UpsertBatch(ctx, []*Embedding{
		{ID: "a", Vector: []float32{1, 0, 0}, Content: "one", Metadata: map[string]string{"k": "1"}},
		{ID: "b", Vector: []float32{0, 1, 0}, Content: "two", Metadata: map[string]string{"k": "2"}},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	var noVecBuf bytes.Buffer
	opts := DefaultDumpOptions()
	opts.IncludeVectors = false
	stats, err := store.Dump(ctx, &noVecBuf, opts)
	if err != nil {
		t.Fatalf("Dump without vectors: %v", err)
	}
	if stats.TotalEmbeddings != 2 {
		t.Fatalf("stats = %d, want 2", stats.TotalEmbeddings)
	}
	var parsed struct {
		Metadata   ExportMetadata `json:"metadata"`
		Embeddings []*Embedding   `json:"embeddings"`
	}
	if err := json.Unmarshal(noVecBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, noVecBuf.String())
	}
	if parsed.Metadata.Count != 2 || len(parsed.Embeddings) != 2 {
		t.Fatalf("parsed count=%d len=%d, want 2", parsed.Metadata.Count, len(parsed.Embeddings))
	}
	if len(parsed.Embeddings[0].Vector) != 0 {
		t.Errorf("expected nil/empty vector when IncludeVectors=false, got %v", parsed.Embeddings[0].Vector)
	}
}

func TestSearchWithAdvancedFilterPrecompiledLIKE(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adv_filter_like.db")
	store, err := New(path, 3)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.UpsertBatch(ctx, []*Embedding{
		{ID: "1", Vector: []float32{1, 0, 0}, Content: "a", Metadata: map[string]string{"tag": "alpha_1", "score": "10"}},
		{ID: "2", Vector: []float32{0.9, 0.1, 0}, Content: "b", Metadata: map[string]string{"tag": "beta_2", "score": "20"}},
		{ID: "3", Vector: []float32{0.8, 0.2, 0}, Content: "c", Metadata: map[string]string{"tag": "alpha_99", "score": "30"}},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	res, err := store.SearchWithAdvancedFilter(ctx, []float32{1, 0, 0}, AdvancedSearchOptions{
		SearchOptions: SearchOptions{TopK: 10},
		PostFilter: &FilterExpression{
			Operator: FilterAND,
			Children: []*FilterExpression{
				{Operator: FilterLIKE, Field: "tag", Value: "alpha_%"},
				{Operator: FilterGTE, Field: "score", Value: 15},
			},
		},
	})
	if err != nil {
		t.Fatalf("SearchWithAdvancedFilter: %v", err)
	}
	if len(res) != 1 || res[0].ID != "3" {
		t.Fatalf("got %+v, want single match ID=3", res)
	}
}

func TestDeleteBatchNonExistentRollsBackCleanly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delete_notfound.db")
	store, err := New(path, 3)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.DeleteBatch(ctx, []string{"nope-1", "nope-2"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteBatch(missing) = %v, want ErrNotFound", err)
	}
}

// --- Targeted Benchmarks -----------------------------------------------------

func BenchmarkUpsertBatch(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench_upsert_batch.db")
	cfg := DefaultConfig()
	cfg.Path = path
	cfg.VectorDim = 128
	cfg.HNSW.Enabled = false

	store, err := NewWithConfig(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		b.Fatal(err)
	}
	if _, err := store.CreateCollection(ctx, "bench_col", 128); err != nil {
		b.Fatal(err)
	}

	const batchSize = 200
	batch := make([]*Embedding, batchSize)
	for i := range batch {
		vec := make([]float32, 128)
		for j := range vec {
			vec[j] = float32((i+j)%100) / 100.0
		}
		batch[i] = &Embedding{
			ID:         fmt.Sprintf("b-%d", i),
			Collection: "bench_col",
			Vector:     vec,
			Content:    fmt.Sprintf("benchmark batch content %d", i),
			Metadata:   map[string]string{"idx": fmt.Sprintf("%d", i)},
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.UpsertBatch(ctx, batch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSearchMessagesByUser(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench_search_msgs_user.db")
	store, err := New(path, 128)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		b.Fatal(err)
	}

	const sessions = 5
	const msgsPerSession = 400
	for s := 0; s < sessions; s++ {
		sid := fmt.Sprintf("sess-%d", s)
		if err := store.CreateSession(ctx, &Session{ID: sid, UserID: "alice"}); err != nil {
			b.Fatal(err)
		}
		for m := 0; m < msgsPerSession; m++ {
			vec := make([]float32, 128)
			for j := range vec {
				vec[j] = float32(((s*msgsPerSession+m)+j)%97+1) / 97.0
			}
			if err := store.AddMessage(ctx, &Message{
				ID:        fmt.Sprintf("msg-%d-%d", s, m),
				SessionID: sid,
				Role:      "user",
				Content:   fmt.Sprintf("conversation memory %d-%d", s, m),
				Vector:    vec,
				Metadata:  map[string]any{"turn": m},
			}); err != nil {
				b.Fatal(err)
			}
		}
	}

	query := make([]float32, 128)
	for i := range query {
		query[i] = float32(i%10+1) / 10.0
	}

	// Warm vector cache once (mirrors steady-state production recall).
	if _, err := store.SearchMessagesByUser(ctx, "alice", query, "sess-0", 10); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := store.SearchMessagesByUser(ctx, "alice", query, "sess-0", 10)
		if err != nil || len(res) != 10 {
			b.Fatalf("SearchMessagesByUser: len=%d err=%v", len(res), err)
		}
	}
}

func BenchmarkDeleteBatch(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench_delete_batch.db")
	cfg := DefaultConfig()
	cfg.Path = path
	cfg.VectorDim = 64
	cfg.HNSW.Enabled = false

	store, err := NewWithConfig(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	if err := store.Init(ctx); err != nil {
		b.Fatal(err)
	}

	const batchSize = 1000
	embs := make([]*Embedding, batchSize)
	ids := make([]string, batchSize)
	for i := range embs {
		vec := make([]float32, 64)
		vec[i%64] = 1.0
		id := fmt.Sprintf("del-%d", i)
		ids[i] = id
		embs[i] = &Embedding{
			ID:      id,
			Vector:  vec,
			Content: fmt.Sprintf("delete bench %d", i),
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := store.UpsertBatch(ctx, embs); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if err := store.DeleteBatch(ctx, ids); err != nil {
			b.Fatal(err)
		}
	}
}
