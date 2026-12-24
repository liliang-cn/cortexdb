package core

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/internal/pgtest"
)

// TestPostgresVectorQuantifiedSuite measures latency (P50/P95/avg), Recall@K,
// HNSW index utilization (idx_scan), result completeness, and connection-pool
// cleanup on a live PostgreSQL + pgvector instance.
//
// Opt-in via CORTEXDB_TEST_POSTGRES and CORTEXDB_PG_BENCH=1 so normal test
// runs stay fast.
func TestPostgresVectorQuantifiedSuite(t *testing.T) {
	if os.Getenv("CORTEXDB_PG_BENCH") == "" {
		t.Skip("CORTEXDB_PG_BENCH unset — skipping quantified PG vector benchmark")
	}
	if os.Getenv(pgtest.EnvDSN) == "" {
		t.Skip(pgtest.EnvDSN + " unset — skipping quantified PG vector benchmark")
	}

	t.Run("Embeddings_20k_384d", runBenchEmbeddings20k384d)
	t.Run("Messages_20k_384d", runBenchMessages20k384d)
	t.Run("HighDim_5k_3072d", runBenchHighDim5k3072d)
	t.Run("ConnPool_CloseLeak", runBenchConnPoolClose)
}

func pgLowRankUnitVectors(n, dim, latent int, seed uint64) [][]float32 {
	rng := rand.New(rand.NewPCG(seed, 42))
	lift := make([][]float64, dim)
	for d := range lift {
		lift[d] = make([]float64, latent)
		for j := range lift[d] {
			lift[d][j] = rng.NormFloat64()
		}
	}
	centers := make([][]float64, 60)
	for c := range centers {
		centers[c] = make([]float64, latent)
		for j := range centers[c] {
			centers[c][j] = rng.NormFloat64() / math.Sqrt(float64(j+1))
		}
	}
	out := make([][]float32, n)
	for i := range out {
		c := centers[rng.IntN(len(centers))]
		v := make([]float32, dim)
		var norm float64
		for d := range v {
			x := rng.NormFloat64() * 0.15
			for j, w := range lift[d] {
				x += w * (c[j] + rng.NormFloat64()*0.4/math.Sqrt(float64(j+1)))
			}
			v[d] = float32(x)
			norm += float64(v[d]) * float64(v[d])
		}
		inv := float32(1.0 / math.Sqrt(norm))
		for d := range v {
			v[d] *= inv
		}
		out[i] = v
	}
	return out
}

func pgExactTopK(vecs [][]float32, ids []string, keep []bool, q []float32, k int) []string {
	type item struct {
		id string
		s  float64
	}
	hits := make([]item, 0, len(vecs))
	for i, v := range vecs {
		if keep != nil && !keep[i] {
			continue
		}
		var dot float64
		for d := range v {
			dot += float64(q[d]) * float64(v[d])
		}
		hits = append(hits, item{id: ids[i], s: dot})
	}
	sort.Slice(hits, func(a, b int) bool {
		if hits[a].s != hits[b].s {
			return hits[a].s > hits[b].s
		}
		return hits[a].id < hits[b].id
	})
	if k > len(hits) {
		k = len(hits)
	}
	out := make([]string, k)
	for i := 0; i < k; i++ {
		out[i] = hits[i].id
	}
	return out
}

func pgRecallAtK(got []string, want []string) float64 {
	if len(want) == 0 {
		return 1.0
	}
	set := make(map[string]struct{}, len(want))
	for _, id := range want {
		set[id] = struct{}{}
	}
	hit := 0
	for _, id := range got {
		if _, ok := set[id]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(want))
}

func pgPercentiles(durs []time.Duration) (p50, p95, avg float64) {
	if len(durs) == 0 {
		return 0, 0, 0
	}
	sorted := append([]time.Duration(nil), durs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var sum float64
	for _, d := range sorted {
		sum += float64(d) / float64(time.Millisecond)
	}
	p50 = float64(sorted[len(sorted)/2]) / float64(time.Millisecond)
	p95Idx := int(math.Ceil(float64(len(sorted))*0.95)) - 1
	if p95Idx >= len(sorted) {
		p95Idx = len(sorted) - 1
	}
	p95 = float64(sorted[p95Idx]) / float64(time.Millisecond)
	avg = sum / float64(len(sorted))
	return p50, p95, avg
}

func pgTableIndexScans(t *testing.T, s *PostgresStore, table string, prefix string) int64 {
	t.Helper()
	ctx := context.Background()
	_, _ = s.db.ExecContext(ctx, "SELECT pg_stat_force_next_flush()")
	var n int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(idx_scan), 0)
		FROM pg_stat_user_indexes
		WHERE schemaname = current_schema()
		  AND relname = $1
		  AND indexrelname LIKE $2`, table, prefix+"%").Scan(&n); err != nil {
		t.Fatalf("read idx_scan: %v", err)
	}
	return n
}

func runBenchEmbeddings20k384d(t *testing.T) {
	const (
		nRows    = 20000
		dim      = 384
		nQueries = 30
	)
	db := pgtest.Open(t, "bench_emb_20k")
	db.SetMaxOpenConns(1) // ensure pg_stat_force_next_flush sees every scan on this connection
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.VectorDim = dim
	cfg.IndexType = IndexTypeHNSW
	store := NewPostgresStore(db, cfg)
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	indexed, why := store.Indexed()
	t.Logf("Embeddings store (20k x %dd): indexed=%v why=%q", dim, indexed, why)

	for _, c := range []string{"common", "rare", "tiny"} {
		if _, err := store.CreateCollection(ctx, c, dim); err != nil {
			t.Fatalf("CreateCollection(%s): %v", c, err)
		}
	}

	all := pgLowRankUnitVectors(nRows+nQueries, dim, 24, 101)
	vecs := all[:nRows]
	queries := all[nRows:]

	ids := make([]string, nRows)
	keepCommon := make([]bool, nRows)
	keepRare := make([]bool, nRows)
	keepTiny := make([]bool, nRows)
	keepMetaRare := make([]bool, nRows)

	batch := make([]*Embedding, 0, 1000)
	t0 := time.Now()
	for i := 0; i < nRows; i++ {
		id := fmt.Sprintf("e%05d", i)
		ids[i] = id
		coll := "default"
		switch {
		case i < 10000:
			coll = "common"
			keepCommon[i] = true
		case i < 11000:
			coll = "rare"
			keepRare[i] = true
		case i < 11100:
			coll = "tiny"
			keepTiny[i] = true
		}
		meta := map[string]string{"tier": "common"}
		acl := []string{"common"}
		if i%20 == 0 {
			meta["tier"] = "rare"
			acl = []string{"rare"}
			keepMetaRare[i] = true
		}
		batch = append(batch, &Embedding{
			ID:         id,
			Collection: coll,
			Vector:     vecs[i],
			Content:    "doc content " + id,
			Metadata:   meta,
			ACL:        acl,
		})
		if len(batch) == 1000 {
			if err := store.UpsertBatch(ctx, batch); err != nil {
				t.Fatalf("UpsertBatch at %d: %v", i, err)
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := store.UpsertBatch(ctx, batch); err != nil {
			t.Fatalf("UpsertBatch tail: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, "ANALYZE embeddings"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	t.Logf("Seeded %d x %dd + HNSW built in %s", nRows, dim, time.Since(t0).Round(time.Millisecond))

	type benchCase struct {
		name string
		k    int
		keep []bool
		run  func(q []float32) ([]ScoredEmbedding, error)
	}
	cases := []benchCase{
		{
			name: "unfiltered_top10", k: 10, keep: nil,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.Search(ctx, q, SearchOptions{TopK: 10})
			},
		},
		{
			name: "unfiltered_top50", k: 50, keep: nil,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.Search(ctx, q, SearchOptions{TopK: 50})
			},
		},
		{
			name: "coll_common_50pct_top10", k: 10, keep: keepCommon,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.Search(ctx, q, SearchOptions{TopK: 10, Collection: "common"})
			},
		},
		{
			name: "coll_rare_5pct_top10", k: 10, keep: keepRare,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.Search(ctx, q, SearchOptions{TopK: 10, Collection: "rare"})
			},
		},
		{
			name: "coll_rare_5pct_top50", k: 50, keep: keepRare,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.Search(ctx, q, SearchOptions{TopK: 50, Collection: "rare"})
			},
		},
		{
			name: "coll_tiny_0.5pct_top10", k: 10, keep: keepTiny,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.Search(ctx, q, SearchOptions{TopK: 10, Collection: "tiny"})
			},
		},
		{
			name: "meta_rare_5pct_top10", k: 10, keep: keepMetaRare,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.Search(ctx, q, SearchOptions{TopK: 10, Filter: map[string]string{"tier": "rare"}})
			},
		},
		{
			name: "acl_rare_5pct_top10", k: 10, keep: keepMetaRare,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.SearchWithACL(ctx, q, []string{"rare"}, SearchOptions{TopK: 10})
			},
		},
		{
			name: "prefilter_rare_5pct_top10", k: 10, keep: keepMetaRare,
			run: func(q []float32) ([]ScoredEmbedding, error) {
				return store.SearchWithAdvancedFilter(ctx, q, AdvancedSearchOptions{
					SearchOptions: SearchOptions{TopK: 10},
					PreFilter:     &FilterExpression{Operator: FilterEQ, Field: "tier", Value: "rare"},
				})
			},
		},
	}

	t.Logf("%-28s | %7s | %7s | %7s | %8s | %8s | %8s", "CASE", "P50(ms)", "P95(ms)", "AVG(ms)", "IDX_SCAN", "COUNT", "RECALL@K")
	for _, tc := range cases {
		// Warm up 2 queries
		for w := 0; w < 2; w++ {
			if _, err := tc.run(queries[w]); err != nil {
				t.Fatalf("%s warmup: %v", tc.name, err)
			}
		}
		beforeScans := pgTableIndexScans(t, store, "embeddings", "idx_embeddings_vec")
		durs := make([]time.Duration, 0, nQueries)
		var recallSum float64
		totalCount := 0
		for _, q := range queries {
			want := pgExactTopK(vecs, ids, tc.keep, q, tc.k)
			start := time.Now()
			res, err := tc.run(q)
			durs = append(durs, time.Since(start))
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			got := make([]string, len(res))
			for i, r := range res {
				got[i] = r.ID
			}
			totalCount += len(got)
			recallSum += pgRecallAtK(got, want)
		}
		afterScans := pgTableIndexScans(t, store, "embeddings", "idx_embeddings_vec")
		p50, p95, avg := pgPercentiles(durs)
		t.Logf("%-28s | %7.2f | %7.2f | %7.2f | %8d | %5.1f/%-2d | %7.2f%%",
			tc.name, p50, p95, avg, afterScans-beforeScans, float64(totalCount)/float64(nQueries), tc.k,
			100.0*recallSum/float64(nQueries))
	}
}

func runBenchMessages20k384d(t *testing.T) {
	const (
		nMsgs    = 20000
		dim      = 384
		nQueries = 30
	)
	db := pgtest.Open(t, "bench_msg_20k")
	db.SetMaxOpenConns(1)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.VectorDim = dim
	cfg.IndexType = IndexTypeHNSW
	store := NewPostgresStore(db, cfg)
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	sessions := []string{"memory:global:default", "memory:proj:alpha", "memory:proj:beta", "memory:small:1"}
	for _, sid := range sessions {
		if err := store.CreateSession(ctx, &Session{ID: sid, UserID: "bench"}); err != nil {
			t.Fatalf("CreateSession(%s): %v", sid, err)
		}
	}

	all := pgLowRankUnitVectors(nMsgs+nQueries, dim, 24, 202)
	vecs := all[:nMsgs]
	queries := all[nMsgs:]
	ids := make([]string, nMsgs)
	keepGlobal := make([]bool, nMsgs)
	keepSmall := make([]bool, nMsgs)

	t0 := time.Now()
	const msgChunk = 500
	for start := 0; start < nMsgs; start += msgChunk {
		end := min(start+msgChunk, nMsgs)
		var b strings.Builder
		b.WriteString(`INSERT INTO messages (id, session_id, role, content, vector, metadata, created_at) VALUES `)
		args := make([]any, 0, (end-start)*4)
		for i := start; i < end; i++ {
			id := fmt.Sprintf("m%05d", i)
			ids[i] = id
			sid := "memory:proj:alpha"
			switch {
			case i < 10000:
				sid = "memory:global:default"
				keepGlobal[i] = true
			case i < 10500:
				sid = "memory:small:1"
				keepSmall[i] = true
			case i < 15000:
				sid = "memory:proj:beta"
			}
			if i > start {
				b.WriteByte(',')
			}
			base := (i - start) * 4
			fmt.Fprintf(&b, "($%d,$%d,'memory',$%d,$%d,'{}'::jsonb,CURRENT_TIMESTAMP)", base+1, base+2, base+3, base+4)
			args = append(args, id, sid, "memory content "+id, PgVectorLiteral(vecs[i]))
		}
		if _, err := db.ExecContext(ctx, b.String(), args...); err != nil {
			t.Fatalf("insert msgs [%d:%d]: %v", start, end, err)
		}
	}
	if _, err := db.ExecContext(ctx, "ANALYZE messages"); err != nil {
		t.Fatalf("ANALYZE messages: %v", err)
	}
	t.Logf("Seeded %d messages x %dd in %s", nMsgs, dim, time.Since(t0).Round(time.Millisecond))

	t.Logf("%-28s | %7s | %7s | %7s | %8s | %8s | %8s", "CASE", "P50(ms)", "P95(ms)", "AVG(ms)", "IDX_SCAN", "COUNT", "RECALL@K")
	for _, tc := range []struct {
		name string
		sid  string
		keep []bool
		k    int
	}{
		{"mem_global_10k_top10", "memory:global:default", keepGlobal, 10},
		{"mem_global_10k_top50", "memory:global:default", keepGlobal, 50},
		{"mem_small_500_top10", "memory:small:1", keepSmall, 10},
	} {
		for w := 0; w < 2; w++ {
			if _, err := store.SearchChatHistoryScored(ctx, queries[w], tc.sid, tc.k); err != nil {
				t.Fatalf("%s warmup: %v", tc.name, err)
			}
		}
		beforeScans := pgTableIndexScans(t, store, "messages", "idx_messages_vec")
		durs := make([]time.Duration, 0, nQueries)
		var recallSum float64
		totalCount := 0
		for _, q := range queries {
			want := pgExactTopK(vecs, ids, tc.keep, q, tc.k)
			start := time.Now()
			res, err := store.SearchChatHistoryScored(ctx, q, tc.sid, tc.k)
			durs = append(durs, time.Since(start))
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			got := make([]string, len(res))
			for i, r := range res {
				got[i] = r.Message.ID
			}
			totalCount += len(got)
			recallSum += pgRecallAtK(got, want)
		}
		afterScans := pgTableIndexScans(t, store, "messages", "idx_messages_vec")
		p50, p95, avg := pgPercentiles(durs)
		t.Logf("%-28s | %7.2f | %7.2f | %7.2f | %8d | %5.1f/%-2d | %7.2f%%",
			tc.name, p50, p95, avg, afterScans-beforeScans, float64(totalCount)/float64(nQueries), tc.k,
			100.0*recallSum/float64(nQueries))
	}
}

func runBenchHighDim5k3072d(t *testing.T) {
	const (
		nRows    = 5000
		dim      = 3072
		nQueries = 20
	)
	db := pgtest.Open(t, "bench_hi_3072")
	db.SetMaxOpenConns(1)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.VectorDim = dim
	cfg.IndexType = IndexTypeHNSW
	store := NewPostgresStore(db, cfg)
	if err := store.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	indexed, why := store.Indexed()
	t.Logf("HighDim store (5k x %dd): indexed=%v why=%q", dim, indexed, why)

	if _, err := store.CreateCollection(ctx, "rare", dim); err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	// Bulk-load before building the 3072d HNSW graph (standard pgvector
	// bulk-load pattern), then rebuild via store.buildVectorIndex so we test
	// the exact index Init builds without waiting 7+ minutes on single-row
	// incremental HNSW inserts on a VM.
	if indexed {
		_, _ = db.ExecContext(ctx, "DROP INDEX IF EXISTS idx_embeddings_vec_hv")
		_, _ = db.ExecContext(ctx, "SET maintenance_work_mem = '512MB'")
	}

	all := pgLowRankUnitVectors(nRows+nQueries, dim, 32, 303)
	vecs := all[:nRows]
	queries := all[nRows:]
	ids := make([]string, nRows)
	keepRare := make([]bool, nRows)

	t0 := time.Now()
	batch := make([]*Embedding, 0, 250)
	for i := 0; i < nRows; i++ {
		id := fmt.Sprintf("h%05d", i)
		ids[i] = id
		coll := "default"
		if i%20 == 0 {
			coll = "rare"
			keepRare[i] = true
		}
		batch = append(batch, &Embedding{
			ID:         id,
			Collection: coll,
			Vector:     vecs[i],
			Content:    "highdim " + id,
		})
		if len(batch) == 250 {
			if err := store.UpsertBatch(ctx, batch); err != nil {
				t.Fatalf("UpsertBatch at %d: %v", i, err)
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := store.UpsertBatch(ctx, batch); err != nil {
			t.Fatalf("UpsertBatch tail: %v", err)
		}
	}
	seedDur := time.Since(t0)
	tIdx := time.Now()
	if indexed {
		if err := store.buildVectorIndex(ctx); err != nil {
			t.Fatalf("buildVectorIndex: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, "ANALYZE embeddings"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	t.Logf("Seeded %d x %dd in %s, HNSW index built in %s", nRows, dim, seedDur.Round(time.Millisecond), time.Since(tIdx).Round(time.Millisecond))

	t.Logf("%-28s | %7s | %7s | %7s | %8s | %8s | %8s", "CASE", "P50(ms)", "P95(ms)", "AVG(ms)", "IDX_SCAN", "COUNT", "RECALL@K")
	for _, tc := range []struct {
		name string
		opts SearchOptions
		keep []bool
	}{
		{"3072d_unfiltered_top10", SearchOptions{TopK: 10}, nil},
		{"3072d_coll_rare_5pct_top10", SearchOptions{TopK: 10, Collection: "rare"}, keepRare},
	} {
		for w := 0; w < 2; w++ {
			if _, err := store.Search(ctx, queries[w], tc.opts); err != nil {
				t.Fatalf("%s warmup: %v", tc.name, err)
			}
		}
		beforeScans := pgTableIndexScans(t, store, "embeddings", "idx_embeddings_vec")
		durs := make([]time.Duration, 0, nQueries)
		var recallSum float64
		totalCount := 0
		for _, q := range queries {
			want := pgExactTopK(vecs, ids, tc.keep, q, tc.opts.TopK)
			start := time.Now()
			res, err := store.Search(ctx, q, tc.opts)
			durs = append(durs, time.Since(start))
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			got := make([]string, len(res))
			for i, r := range res {
				got[i] = r.ID
			}
			totalCount += len(got)
			recallSum += pgRecallAtK(got, want)
		}
		afterScans := pgTableIndexScans(t, store, "embeddings", "idx_embeddings_vec")
		p50, p95, avg := pgPercentiles(durs)
		t.Logf("%-28s | %7.2f | %7.2f | %7.2f | %8d | %5.1f/%-2d | %7.2f%%",
			tc.name, p50, p95, avg, afterScans-beforeScans, float64(totalCount)/float64(nQueries), tc.opts.TopK,
			100.0*recallSum/float64(nQueries))
	}
}

func runBenchConnPoolClose(t *testing.T) {
	dsn := pgtest.DSN(t, "bench_pool")
	ctx := context.Background()
	const n = 10
	stillOpen := 0
	var leaked []*PostgresStore
	for i := 0; i < n; i++ {
		cfg := DefaultConfig()
		cfg.VectorDim = 4
		bs, err := OpenBrainStore(dsn, cfg)
		if err != nil {
			t.Fatalf("OpenBrainStore %d: %v", i, err)
		}
		if err := bs.Init(ctx); err != nil {
			t.Fatalf("Init %d: %v", i, err)
		}
		if _, err := bs.Stats(ctx); err != nil {
			t.Fatalf("Stats %d: %v", i, err)
		}
		if err := bs.Close(); err != nil {
			t.Fatalf("Close %d: %v", i, err)
		}
		if err := bs.GetDB().PingContext(ctx); err == nil {
			stillOpen++
			if ps, ok := bs.(*PostgresStore); ok {
				leaked = append(leaked, ps)
			}
		}
	}
	t.Logf("OpenBrainStore + Close() x %d: pools still open after Close() = %d/%d", n, stillOpen, n)
	for _, ps := range leaked {
		_ = ps.db.Close()
	}
}
