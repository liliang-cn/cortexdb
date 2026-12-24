package core

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/internal/pgtest"
)

func TestPostgresPgVectorLiteralPrecision(t *testing.T) {
	got := PgVectorLiteral([]float32{0.1, -0.2, 0.3, 1.5})
	want := "[0.1,-0.2,0.3,1.5]"
	if got != want {
		t.Fatalf("PgVectorLiteral = %q, want %q", got, want)
	}
}

func TestPostgresOwnedPoolClosesOnClose(t *testing.T) {
	dsn := pgtest.DSN(t, "owned_pool")
	if dsn == "" {
		t.Skip(pgtest.EnvDSN + " unset — PostgreSQL pool ownership is NOT covered by this run")
	}
	ctx := context.Background()

	// OpenBrainStore opens its own pool, so Close must shut it down.
	cfg := DefaultConfig()
	cfg.VectorDim = 4
	owned, err := OpenBrainStore(dsn, cfg)
	if err != nil {
		t.Fatalf("OpenBrainStore: %v", err)
	}
	if err := owned.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := owned.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := owned.GetDB().PingContext(ctx); err == nil {
		t.Fatal("OpenBrainStore.Close left its owned *sql.DB pool open")
	}

	// NewPostgresStore borrows a caller-owned pool, so Close must leave it open.
	callerDB := pgtest.Open(t, "caller_pool")
	borrowed := NewPostgresStore(callerDB, cfg)
	if err := borrowed.Init(ctx); err != nil {
		t.Fatalf("borrowed Init: %v", err)
	}
	if err := borrowed.Close(); err != nil {
		t.Fatalf("borrowed Close: %v", err)
	}
	if err := callerDB.PingContext(ctx); err != nil {
		t.Fatalf("NewPostgresStore.Close closed the caller's pool: %v", err)
	}
}

func TestPostgresHalfvecIndexes3072Dims(t *testing.T) {
	db := pgtest.Open(t, "halfvec_3072")
	if db == nil {
		t.Skip(pgtest.EnvDSN + " unset — PostgreSQL halfvec indexing is NOT covered by this run")
	}
	db.SetMaxOpenConns(1)
	ctx := context.Background()

	const dim = 3072
	cfg := DefaultConfig()
	cfg.VectorDim = dim
	cfg.IndexType = IndexTypeHNSW
	store := NewPostgresStore(db, cfg)
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if ok, why := store.Indexed(); !ok {
		t.Fatalf("3072d store should be indexed via halfvec, got why=%q", why)
	}
	if !store.halfvec {
		t.Fatal("expected store.halfvec == true for 3072d")
	}

	for _, idxName := range []string{"idx_embeddings_vec_hv", "idx_messages_vec_hv"} {
		var indexdef string
		err := db.QueryRowContext(ctx, `
			SELECT indexdef FROM pg_indexes
			WHERE schemaname = current_schema() AND indexname = $1`, idxName).Scan(&indexdef)
		if err != nil {
			t.Fatalf("expected index %s to exist: %v", idxName, err)
		}
		if !strings.Contains(indexdef, "halfvec_cosine_ops") {
			t.Errorf("%s indexdef = %q, want halfvec_cosine_ops", idxName, indexdef)
		}
	}

	vecs := pgLowRankUnitVectors(60, dim, 16, 77)
	embs := make([]*Embedding, len(vecs))
	for i, v := range vecs {
		embs[i] = &Embedding{
			ID:       fmt.Sprintf("hv%02d", i),
			Vector:   v,
			Content:  fmt.Sprintf("item %d", i),
			Metadata: map[string]string{"bucket": fmt.Sprintf("b%d", i%3)},
			ACL:      []string{fmt.Sprintf("u%d", i%2)},
		}
	}
	if err := store.UpsertBatch(ctx, embs); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if err := store.CreateSession(ctx, &Session{ID: "mem:hv"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 20; i++ {
		if err := store.AddMessage(ctx, &Message{
			ID:        fmt.Sprintf("mhv%02d", i),
			SessionID: "mem:hv",
			Role:      "memory",
			Content:   fmt.Sprintf("mem %d", i),
			Vector:    vecs[i],
		}); err != nil {
			t.Fatalf("AddMessage %d: %v", i, err)
		}
	}

	if _, err := db.ExecContext(ctx, "SET enable_sort = off"); err != nil {
		t.Fatal(err)
	}
	before := pgTableIndexScans(t, store, "embeddings", "idx_embeddings_vec_hv")
	hits, err := store.Search(ctx, vecs[5], SearchOptions{TopK: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 5 || hits[0].ID != "hv05" {
		t.Fatalf("Search top hit = %+v, want hv05", hits)
	}
	if math.Abs(hits[0].Score-1.0) > 1e-5 {
		t.Fatalf("self-match score = %f, want ~1.0 (exact float32 rescore)", hits[0].Score)
	}
	if after := pgTableIndexScans(t, store, "embeddings", "idx_embeddings_vec_hv"); after <= before {
		t.Errorf("idx_embeddings_vec_hv scan count did not increase (%d -> %d)", before, after)
	}

	aclHits, err := store.SearchWithACL(ctx, vecs[5], []string{"u1"}, SearchOptions{TopK: 3})
	if err != nil {
		t.Fatalf("SearchWithACL: %v", err)
	}
	if len(aclHits) != 3 || aclHits[0].ID != "hv05" {
		t.Fatalf("SearchWithACL top hit = %+v, want hv05", aclHits)
	}

	advHits, err := store.SearchWithAdvancedFilter(ctx, vecs[6], AdvancedSearchOptions{
		SearchOptions: SearchOptions{TopK: 3},
		PreFilter:     &FilterExpression{Operator: FilterEQ, Field: "bucket", Value: "b0"},
	})
	if err != nil {
		t.Fatalf("SearchWithAdvancedFilter: %v", err)
	}
	if len(advHits) != 3 || advHits[0].ID != "hv06" {
		t.Fatalf("SearchWithAdvancedFilter top hit = %+v, want hv06", advHits)
	}

	facetHits, _, err := store.SearchWithFacets(ctx, vecs[6], FacetedSearchOptions{
		SearchOptions: SearchOptions{TopK: 3},
		Facets:        map[string]FacetFilter{"bucket": {Type: FilterTypeEquals, Values: []any{"b0"}}},
	})
	if err != nil {
		t.Fatalf("SearchWithFacets: %v", err)
	}
	if len(facetHits) != 3 || facetHits[0].ID != "hv06" {
		t.Fatalf("SearchWithFacets top hit = %+v, want hv06", facetHits)
	}

	msgBefore := pgTableIndexScans(t, store, "messages", "idx_messages_vec_hv")
	msgHits, err := store.SearchChatHistoryScored(ctx, vecs[3], "mem:hv", 5)
	if err != nil {
		t.Fatalf("SearchChatHistoryScored: %v", err)
	}
	if len(msgHits) != 5 || msgHits[0].Message.ID != "mhv03" {
		t.Fatalf("SearchChatHistoryScored top hit = %+v, want mhv03", msgHits)
	}
	if msgAfter := pgTableIndexScans(t, store, "messages", "idx_messages_vec_hv"); msgAfter <= msgBefore {
		t.Errorf("idx_messages_vec_hv scan count did not increase (%d -> %d)", msgBefore, msgAfter)
	}
}

func TestPostgresIndexTypeFlatAndHNSWParams(t *testing.T) {
	dbFlat := pgtest.Open(t, "core_flat")
	if dbFlat == nil {
		t.Skip(pgtest.EnvDSN + " unset — PostgreSQL index config is NOT covered by this run")
	}
	ctx := context.Background()

	flatCfg := DefaultConfig()
	flatCfg.VectorDim = 8
	flatCfg.IndexType = IndexTypeFlat
	flat := NewPostgresStore(dbFlat, flatCfg)
	if err := flat.Init(ctx); err != nil {
		t.Fatalf("flat Init: %v", err)
	}
	if ok, _ := flat.Indexed(); ok {
		t.Fatal("IndexTypeFlat must report Indexed() == false")
	}
	var cnt int
	if err := dbFlat.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pg_indexes
		WHERE schemaname = current_schema() AND indexname LIKE 'idx_embeddings_vec%'`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("IndexTypeFlat built %d vector indexes, want 0", cnt)
	}

	dbHNSW := pgtest.Open(t, "core_hnsw_params")
	hnswCfg := DefaultConfig()
	hnswCfg.VectorDim = 8
	hnswCfg.IndexType = IndexTypeHNSW
	hnswCfg.HNSW = HNSWConfig{Enabled: true, M: 24, EfConstruction: 96}
	hnsw := NewPostgresStore(dbHNSW, hnswCfg)
	if err := hnsw.Init(ctx); err != nil {
		t.Fatalf("hnsw Init: %v", err)
	}
	if ok, why := hnsw.Indexed(); !ok {
		t.Fatalf("hnsw Indexed() = false (%q), want true", why)
	}
	var indexdef string
	if err := dbHNSW.QueryRowContext(ctx, `
		SELECT indexdef FROM pg_indexes
		WHERE schemaname = current_schema() AND indexname = 'idx_embeddings_vec'`).Scan(&indexdef); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(indexdef, "m='24'") || !strings.Contains(indexdef, "ef_construction='96'") {
		t.Errorf("idx_embeddings_vec indexdef = %q, want m='24' and ef_construction='96'", indexdef)
	}
}

func TestPostgresUpsertBatchWithAdaptConcurrent(t *testing.T) {
	db := pgtest.Open(t, "core_adapt_race")
	if db == nil {
		t.Skip(pgtest.EnvDSN + " unset — PostgreSQL concurrent adapt is NOT covered by this run")
	}
	ctx := context.Background()
	cfg := DefaultConfig()
	cfg.VectorDim = 0
	cfg.AutoDimAdapt = AutoPad
	s := NewPostgresStore(db, cfg)
	if err := s.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if err := s.UpsertBatchWithAdapt(ctx, []*Embedding{{
					ID:      fmt.Sprintf("w%d-%d", worker, i),
					Vector:  []float32{1, 0, 0, 0},
					Content: "x",
				}}); err != nil {
					errs <- err
					return
				}
				_ = s.Config()
				_, _ = s.Stats(ctx)
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent UpsertBatchWithAdapt: %v", err)
	}
	if got := s.Config().VectorDim; got != 4 {
		t.Fatalf("VectorDim = %d, want 4", got)
	}
}
