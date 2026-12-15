package core

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
)

func newTestCoreStore(t *testing.T, dim int, enableHNSW bool) *SQLiteStore {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "core_cov.db")
	cfg.VectorDim = dim
	cfg.HNSW.Enabled = enableHNSW
	store, err := NewWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	if err := store.Init(context.Background()); err != nil {
		_ = store.Close()
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestAdvancedFilterParsingBuildingAndSearch(t *testing.T) {
	// ParseFilterString across all supported operators and literal types.
	validExprs := []string{
		"(tag:'ai' OR tag:\"ml\") AND score>=0.8",
		"active=true AND archived!=false",
		"count>10 AND count<=100",
		"rank<5 AND kind:=doc AND scope:prod",
		"price BETWEEN 10 AND 50",
		"region IN ('us', 'eu', 'apac')",
	}
	for _, raw := range validExprs {
		expr, err := ParseFilterString(raw)
		if err != nil || expr == nil {
			t.Fatalf("ParseFilterString(%q): err=%v expr=%+v", raw, err, expr)
		}
		pIdx := 0
		sqlStr, params := BuildSQLFromFilter(expr, &pIdx)
		if sqlStr == "" || len(params) == 0 {
			t.Fatalf("BuildSQLFromFilter(%q): sql=%q params=%v", raw, sqlStr, params)
		}
	}
	for _, bad := range []string{
		"no_operator_here",
		"price BETWEEN 10",
		"region IN us,eu",
		"a=1 AND bad_rhs",
		"a=1 OR bad_rhs",
	} {
		if _, err := ParseFilterString(bad); err == nil {
			t.Errorf("expected ParseFilterString(%q) to fail", bad)
		}
	}

	// Nil and unknown operators in BuildSQLFromFilter.
	idx := 0
	if s, p := BuildSQLFromFilter(nil, &idx); s != "" || p != nil {
		t.Fatalf("expected empty for nil filter, got %q %v", s, p)
	}
	if s, _ := BuildSQLFromFilter(&FilterExpression{Operator: FilterREGEX}, &idx); s != "" {
		t.Fatalf("expected empty for unsupported SQL op, got %q", s)
	}

	// Fluent MetadataFilter builder covering every method.
	empty := NewMetadataFilter()
	if !empty.IsEmpty() {
		t.Fatalf("expected empty filter")
	}
	if s, _ := empty.BuildSQL(); s != "" {
		t.Fatalf("expected empty SQL from empty filter")
	}

	f1 := NewMetadataFilter().
		Equal("env", "prod").
		NotEqual("status", "deleted").
		GreaterThan("score", 10).
		LessThan("score", 100).
		GreaterThanOrEqual("tier", 1).
		LessThanOrEqual("tier", 5).
		Between("age", 18, 65).
		Like("name", "alp%").
		StringIn("region", "us", "eu").
		NotIn("tag", "spam")
	f2 := NewMetadataFilter().Equal("owner", "alice")
	combined := f1.And(nil).And(f2).Or(nil).Or(NewMetadataFilter().Equal("vip", true))
	if combined.IsEmpty() || combined.Build() == nil {
		t.Fatalf("expected non-empty combined filter")
	}
	if s, args := combined.ToSQL(); s == "" || len(args) == 0 {
		t.Fatalf("expected non-empty ToSQL output")
	}
	if (&MetadataFilter{}).And(f2).IsEmpty() || (&MetadataFilter{}).Or(f2).IsEmpty() {
		t.Fatalf("expected And/Or on empty receiver to adopt other")
	}

	// evaluateFilter / compareValues / toFloat64 thorough matrix.
	meta := map[string]interface{}{
		"score":   float64(85),
		"f32":     float32(3.5),
		"i":       int(7),
		"i64":     int64(42),
		"numstr":  "99.5",
		"label":   "alpha_beta",
		"missing": nil,
	}
	cases := []struct {
		expr *FilterExpression
		want bool
	}{
		{nil, true},
		{&FilterExpression{Operator: FilterEQ, Field: "score", Value: 85}, true},
		{&FilterExpression{Operator: FilterEQ, Field: "absent", Value: 1}, false},
		{&FilterExpression{Operator: FilterNE, Field: "score", Value: 10}, true},
		{&FilterExpression{Operator: FilterNE, Field: "absent", Value: 1}, true},
		{&FilterExpression{Operator: FilterGT, Field: "f32", Value: 2.0}, true},
		{&FilterExpression{Operator: FilterGTE, Field: "i", Value: 7}, true},
		{&FilterExpression{Operator: FilterLT, Field: "i64", Value: 100}, true},
		{&FilterExpression{Operator: FilterLTE, Field: "numstr", Value: 100.0}, true},
		{&FilterExpression{Operator: FilterGT, Field: "absent", Value: 0}, false},
		{&FilterExpression{Operator: FilterBETWEEN, Field: "score", Value: []interface{}{80, 90}}, true},
		{&FilterExpression{Operator: FilterBETWEEN, Field: "absent", Value: []interface{}{1, 2}}, false},
		{&FilterExpression{Operator: FilterIN, Field: "label", Value: []interface{}{"x", "alpha_beta"}}, true},
		{&FilterExpression{Operator: FilterIN, Field: "label", Value: []interface{}{"x", "y"}}, false},
		{&FilterExpression{Operator: FilterIN, Field: "absent", Value: []interface{}{"x"}}, false},
		{&FilterExpression{Operator: FilterLIKE, Field: "label", Value: "alpha_%"}, true},
		{&FilterExpression{Operator: FilterLIKE, Field: "absent", Value: "%"}, false},
		{&FilterExpression{Operator: FilterNOT, Children: []*FilterExpression{{Operator: FilterEQ, Field: "score", Value: 10}}}, true},
		{&FilterExpression{Operator: FilterNOT}, false},
		{&FilterExpression{Operator: FilterAND, Children: []*FilterExpression{
			{Operator: FilterGT, Field: "label", Value: "aaa"},
			{Operator: FilterGTE, Field: "label", Value: "alpha_beta"},
			{Operator: FilterLT, Field: "label", Value: "zzz"},
			{Operator: FilterLTE, Field: "label", Value: "alpha_beta"},
			{Operator: FilterNE, Field: "label", Value: "other"},
		}}, true},
		{&FilterExpression{Operator: FilterOR, Children: []*FilterExpression{
			{Operator: FilterEQ, Field: "label", Value: "nope"},
			{Operator: FilterEQ, Field: "label", Value: "alpha_beta"},
		}}, true},
		{&FilterExpression{Operator: FilterOR, Children: []*FilterExpression{
			{Operator: FilterEQ, Field: "label", Value: "nope"},
		}}, false},
		{&FilterExpression{Operator: FilterREGEX}, false},
	}
	for i, tc := range cases {
		if got := evaluateFilter(tc.expr, meta); got != tc.want {
			t.Errorf("case %d: evaluateFilter = %v, want %v", i, got, tc.want)
		}
	}
	if compareValues("a", "b", FilterREGEX) {
		t.Errorf("expected false for unknown compareValues op")
	}

	// End-to-end SearchWithAdvancedFilter (PreFilter + PostFilter + TopK + Collection).
	ctx := context.Background()
	store := newTestCoreStore(t, 4, false)
	if _, err := store.CreateCollection(ctx, "docs", 4); err != nil {
		t.Fatalf("CreateCollection docs: %v", err)
	}
	for _, emb := range []*Embedding{
		{ID: "d1", Collection: "docs", Content: "go", Vector: []float32{1, 0, 0, 0}, Metadata: map[string]string{"env": "prod", "score": "90", "name": "alpha_1"}},
		{ID: "d2", Collection: "docs", Content: "rust", Vector: []float32{0.9, 0.1, 0, 0}, Metadata: map[string]string{"env": "prod", "score": "40", "name": "beta_2"}},
		{ID: "d3", Collection: "docs", Content: "py", Vector: []float32{0.8, 0.2, 0, 0}, Metadata: map[string]string{"env": "dev", "score": "95", "name": "alpha_3"}},
	} {
		if err := store.Upsert(ctx, emb); err != nil {
			t.Fatalf("Upsert %s: %v", emb.ID, err)
		}
	}
	pre := NewMetadataFilter().Equal("env", "prod").Build()
	post := NewMetadataFilter().GreaterThan("score", 50).Like("name", "alpha_%").Build()
	res, err := store.SearchWithAdvancedFilter(ctx, []float32{1, 0, 0, 0}, AdvancedSearchOptions{
		SearchOptions: SearchOptions{Collection: "docs", TopK: 1},
		PreFilter:     pre,
		PostFilter:    post,
	})
	if err != nil || len(res) != 1 || res[0].ID != "d1" {
		t.Fatalf("SearchWithAdvancedFilter: err=%v res=%+v", err, res)
	}
	_ = store.Close()
	if _, err := store.SearchWithAdvancedFilter(ctx, []float32{1, 0, 0, 0}, AdvancedSearchOptions{}); err == nil {
		t.Fatalf("expected ErrStoreClosed after Close")
	}
}

func TestAdvancedSearchACLHybridNegativesAndDiversity(t *testing.T) {
	ctx := context.Background()
	store := newTestCoreStore(t, 4, false)
	if _, err := store.CreateCollection(ctx, "kb", 4); err != nil {
		t.Fatalf("CreateCollection kb: %v", err)
	}

	for _, emb := range []*Embedding{
		{ID: "pub", Collection: "kb", Content: "golang concurrency channels", Vector: []float32{1, 0, 0, 0}},
		{ID: "priv_a", Collection: "kb", Content: "team alpha secret roadmap", Vector: []float32{0.95, 0.05, 0, 0}, ACL: []string{"team-a"}},
		{ID: "priv_b", Collection: "kb", Content: "team beta billing report", Vector: []float32{0.2, 0.98, 0, 0}, ACL: []string{"team-b"}},
		{ID: "cjk", Collection: "kb", Content: "分布式图数据库引擎优化", Vector: []float32{0.1, 0.1, 0.98, 0}},
		{ID: "div1", Collection: "kb", Content: "vector indexing hnsw", Vector: []float32{0.99, 0.01, 0, 0}},
		{ID: "div2", Collection: "kb", Content: "graph traversal pagerank", Vector: []float32{0, 0, 0, 1}},
	} {
		if err := store.Upsert(ctx, emb); err != nil {
			t.Fatalf("Upsert %s: %v", emb.ID, err)
		}
	}

	// SearchWithACL: public-only vs team-a.
	pubHits, err := store.SearchWithACL(ctx, []float32{1, 0, 0, 0}, nil, SearchOptions{Collection: "kb", TopK: 10})
	if err != nil || len(pubHits) != 4 {
		t.Fatalf("SearchWithACL public: err=%v len=%d", err, len(pubHits))
	}
	teamAHits, err := store.SearchWithACL(ctx, []float32{1, 0, 0, 0}, []string{"team-a"}, SearchOptions{Collection: "kb", TopK: 10})
	if err != nil || len(teamAHits) != 5 {
		t.Fatalf("SearchWithACL team-a: err=%v len=%d", err, len(teamAHits))
	}

	// HybridSearch: vector + keyword, keyword-only, short substring, CJK.
	hyb, err := store.HybridSearch(ctx, []float32{1, 0, 0, 0}, "golang channels", HybridSearchOptions{
		SearchOptions: SearchOptions{Collection: "kb", TopK: 3},
	})
	if err != nil || len(hyb) == 0 || hyb[0].ID != "pub" {
		t.Fatalf("HybridSearch vector+text: err=%v hyb=%+v", err, hyb)
	}
	if _, err := store.HybridSearch(ctx, nil, "图数据库", HybridSearchOptions{
		SearchOptions: SearchOptions{Collection: "kb", TopK: 3},
	}); err != nil {
		t.Fatalf("HybridSearch CJK: %v", err)
	}
	if _, err := store.HybridSearch(ctx, nil, "go", HybridSearchOptions{
		SearchOptions: SearchOptions{Collection: "kb", TopK: 3},
	}); err != nil {
		t.Fatalf("HybridSearch short substring: %v", err)
	}

	// SearchWithNegatives.
	negHits, err := store.SearchWithNegatives(ctx, NegativeSearchOptions{
		PositiveVectors: [][]float32{{1, 0, 0, 0}},
		NegativeVectors: [][]float32{{0.2, 0.98, 0, 0}},
		SearchOptions:   SearchOptions{Collection: "kb", TopK: 3},
	})
	if err != nil || len(negHits) != 3 {
		t.Fatalf("SearchWithNegatives: err=%v len=%d", err, len(negHits))
	}

	// SearchWithDiversity across all methods.
	for _, method := range []DiversityMethod{DiversityMMR, DiversityDistance, DiversityRandom, DiversityDPP, ""} {
		divHits, err := store.SearchWithDiversity(ctx, []float32{1, 0, 0, 0}, DiversitySearchOptions{
			Method:        method,
			Lambda:        0.6,
			MinDistance:   0.05,
			SearchOptions: SearchOptions{Collection: "kb", TopK: 3},
		})
		if err != nil || len(divHits) == 0 {
			t.Fatalf("SearchWithDiversity(%q): err=%v len=%d", method, err, len(divHits))
		}
	}
	// Empty-candidate diversity edge cases.
	if len(store.diversifyMMR(nil, []float32{1, 0, 0, 0}, DiversitySearchOptions{})) != 0 {
		t.Fatalf("expected empty diversifyMMR")
	}
	if len(store.diversifyDistance(nil, DiversitySearchOptions{})) != 0 {
		t.Fatalf("expected empty diversifyDistance")
	}

	_ = store.Close()
	if _, err := store.SearchWithACL(ctx, []float32{1, 0, 0, 0}, nil, SearchOptions{}); err == nil {
		t.Errorf("expected closed error on SearchWithACL")
	}
	if _, err := store.HybridSearch(ctx, []float32{1, 0, 0, 0}, "x", HybridSearchOptions{}); err == nil {
		t.Errorf("expected closed error on HybridSearch")
	}
	if _, err := store.SearchWithNegatives(ctx, NegativeSearchOptions{}); err == nil {
		t.Errorf("expected closed error on SearchWithNegatives")
	}
	if _, err := store.SearchWithDiversity(ctx, []float32{1, 0, 0, 0}, DiversitySearchOptions{}); err == nil {
		t.Errorf("expected closed error on SearchWithDiversity")
	}
}

func TestMultiVectorCRUDAndAggregations(t *testing.T) {
	ctx := context.Background()
	store := newTestCoreStore(t, 4, true)
	for _, docID := range []string{"prod-1", "prod-2"} {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO documents (id, title, content) VALUES (?, ?, ?)`, docID, docID, docID); err != nil {
			t.Fatalf("seed document %s: %v", docID, err)
		}
	}

	e1 := &MultiVectorEntity{
		ID:      "prod-1",
		Content: "Wireless headphones",
		Metadata: map[string]interface{}{
			"brand": "acme",
		},
		Vectors: map[string][]float32{
			"title": {1, 0, 0, 0},
			"image": {0.8, 0.2, 0, 0},
		},
	}
	e2 := &MultiVectorEntity{
		ID:      "prod-2",
		Content: "Wired keyboard",
		Metadata: map[string]interface{}{
			"brand": "beta",
		},
		Vectors: map[string][]float32{
			"title": {0.1, 0.9, 0, 0},
			"image": {0.2, 0.8, 0, 0},
		},
	}
	if err := store.UpsertMultiVector(ctx, e1); err != nil {
		t.Fatalf("UpsertMultiVector e1: %v", err)
	}
	if err := store.UpsertMultiVector(ctx, e2); err != nil {
		t.Fatalf("UpsertMultiVector e2: %v", err)
	}

	got, err := store.GetMultiVectorEntity(ctx, "prod-1")
	if err != nil || len(got.Vectors) != 2 || got.Metadata["brand"] != "acme" {
		t.Fatalf("GetMultiVectorEntity: err=%v got=%+v", err, got)
	}
	if _, err := store.GetMultiVectorEntity(ctx, "missing"); err == nil {
		t.Fatalf("expected ErrNotFound for missing multi-vector entity")
	}

	qVecs := map[string][]float32{
		"title": {1, 0, 0, 0},
		"image": {0.9, 0.1, 0, 0},
		"extra": {0, 0, 1, 0},
	}
	for _, agg := range []AggregationMethod{AggregateMax, AggregateMin, AggregateSum, AggregateAverage, AggregateWeighted, ""} {
		res, err := store.SearchMultiVector(ctx, qVecs, MultiVectorSearchOptions{
			VectorFields:  []string{"title", "image"},
			FieldWeights:  map[string]float32{"title": 1.2, "image": 0.8},
			Aggregation:   agg,
			SearchOptions: SearchOptions{TopK: 1},
		})
		if err != nil || len(res) != 1 || res[0].ID != "prod-1" {
			t.Fatalf("SearchMultiVector(%q): err=%v res=%+v", agg, err, res)
		}
	}
	if store.aggregateScores(nil, AggregateMax) != 0 {
		t.Fatalf("expected 0 for empty aggregateScores")
	}

	if err := store.DeleteMultiVectorEntity(ctx, "prod-1"); err != nil {
		t.Fatalf("DeleteMultiVectorEntity: %v", err)
	}
	if _, err := store.GetMultiVectorEntity(ctx, "prod-1"); err == nil {
		t.Fatalf("expected prod-1 gone after delete")
	}

	_ = store.Close()
	if err := store.UpsertMultiVector(ctx, e2); err == nil {
		t.Errorf("expected closed error on UpsertMultiVector")
	}
	if _, err := store.SearchMultiVector(ctx, qVecs, MultiVectorSearchOptions{}); err == nil {
		t.Errorf("expected closed error on SearchMultiVector")
	}
	if _, err := store.GetMultiVectorEntity(ctx, "prod-2"); err == nil {
		t.Errorf("expected closed error on GetMultiVectorEntity")
	}
	if err := store.DeleteMultiVectorEntity(ctx, "prod-2"); err == nil {
		t.Errorf("expected closed error on DeleteMultiVectorEntity")
	}
}

func TestDimensionReportMismatchAndReconcile(t *testing.T) {
	ctx := context.Background()
	store := newTestCoreStore(t, 0, false)

	if _, err := store.CreateCollection(ctx, "col_a", 4); err != nil {
		t.Fatalf("CreateCollection col_a: %v", err)
	}
	if _, err := store.CreateCollection(ctx, "col_b", 4); err != nil {
		t.Fatalf("CreateCollection col_b: %v", err)
	}
	// Insert matching 4-d vector in col_a, then overwrite a2 with a stale 2-d vector to simulate model drift.
	if err := store.Upsert(ctx, &Embedding{ID: "a1", Collection: "col_a", Content: "good 4d", Vector: []float32{1, 0, 0, 0}, Metadata: map[string]string{"k": "v"}, ACL: []string{"u1"}}); err != nil {
		t.Fatalf("upsert a1: %v", err)
	}
	if err := store.Upsert(ctx, &Embedding{ID: "a2", Collection: "col_a", Content: "stale 2d", Vector: []float32{1, 0, 0, 0}, Metadata: map[string]string{"k": "v2"}}); err != nil {
		t.Fatalf("upsert a2: %v", err)
	}
	stale2d, err := encoding.EncodeVector([]float32{1, 0})
	if err != nil {
		t.Fatalf("encode 2d: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE embeddings SET vector = ? WHERE id = 'a2'`, stale2d); err != nil {
		t.Fatalf("backdate a2 vector: %v", err)
	}
	if err := store.Upsert(ctx, &Embedding{ID: "b1", Collection: "col_b", Content: "uniform 4d", Vector: []float32{0, 1, 0, 0}}); err != nil {
		t.Fatalf("upsert b1: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE collections SET dimensions = 8 WHERE name = 'col_b'`); err != nil {
		t.Fatalf("mark col_b declared=8: %v", err)
	}

	rep, err := store.DimensionReport(ctx)
	if err != nil {
		t.Fatalf("DimensionReport: %v", err)
	}
	if !rep.NeedsRepair() || rep.Mismatched != 2 || len(rep.Collections) != 2 {
		t.Fatalf("unexpected DimensionReport: %+v", rep)
	}
	if rep.Collections[0].RowsWithDim(4) != 1 || rep.Collections[0].RowsWithDim(99) != 0 {
		t.Fatalf("unexpected RowsWithDim on col_a: %+v", rep.Collections[0])
	}
	if vectorDimFromBytes(0) != 0 || vectorDimFromBytes(4) != 0 {
		t.Fatalf("expected 0 dim for <= header bytes")
	}

	if _, err := store.MismatchedEmbeddings(ctx, 0, 10); err == nil {
		t.Fatalf("expected error on wantDim=0")
	}
	stale, err := store.MismatchedEmbeddings(ctx, 4, 10)
	if err != nil || len(stale) != 1 || stale[0].ID != "a2" {
		t.Fatalf("MismatchedEmbeddings(4): err=%v stale=%+v", err, stale)
	}

	// ReconcileCollectionDimensions should update col_b (uniformly 4-d) from 8 -> 4, leaving mixed col_a untouched.
	if _, err := store.ReconcileCollectionDimensions(ctx, 0); err == nil {
		t.Fatalf("expected error on dim=0")
	}
	updated, err := store.ReconcileCollectionDimensions(ctx, 4)
	if err != nil || updated != 1 {
		t.Fatalf("ReconcileCollectionDimensions(4): err=%v updated=%d", err, updated)
	}
}

func TestChatSessionHistoryAndSemanticSearch(t *testing.T) {
	ctx := context.Background()
	store := newTestCoreStore(t, 4, false)

	if err := store.CreateSession(ctx, &Session{
		ID:       "sess-1",
		UserID:   "alice",
		Metadata: map[string]interface{}{"channel": "cli"},
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	gotSess, err := store.GetSession(ctx, "sess-1")
	if err != nil || gotSess.UserID != "alice" || gotSess.Metadata["channel"] != "cli" {
		t.Fatalf("GetSession: err=%v sess=%+v", err, gotSess)
	}
	if _, err := store.GetSession(ctx, "missing"); err == nil {
		t.Fatalf("expected ErrNotFound for missing session")
	}

	for _, m := range []*Message{
		{ID: "m1", SessionID: "sess-1", Role: "user", Content: "how does WAL work?", Vector: []float32{1, 0, 0, 0}, Metadata: map[string]interface{}{"turn": 1}},
		{ID: "m2", SessionID: "sess-1", Role: "assistant", Content: "WAL appends writes sequentially", Vector: []float32{0.95, 0.05, 0, 0}},
		{ID: "m3", SessionID: "sess-1", Role: "user", Content: "unrelated topic", Vector: []float32{0, 0, 1, 0}},
	} {
		if err := store.AddMessage(ctx, m); err != nil {
			t.Fatalf("AddMessage %s: %v", m.ID, err)
		}
	}

	hist, err := store.GetSessionHistory(ctx, "sess-1", 10)
	if err != nil || len(hist) != 3 {
		t.Fatalf("GetSessionHistory: err=%v len=%d", err, len(hist))
	}
	scored, err := store.SearchChatHistoryScored(ctx, []float32{1, 0, 0, 0}, "sess-1", 2)
	if err != nil || len(scored) != 2 || scored[0].Message.ID != "m1" {
		t.Fatalf("SearchChatHistoryScored: err=%v scored=%+v", err, scored)
	}
	plain, err := store.SearchChatHistory(ctx, []float32{1, 0, 0, 0}, "sess-1", 2)
	if err != nil || len(plain) != 2 {
		t.Fatalf("SearchChatHistory: err=%v len=%d", err, len(plain))
	}
	kwMsgs, err := store.KeywordSearchMessages(ctx, "WAL", "alice", "", 5)
	if err != nil || len(kwMsgs) == 0 {
		t.Fatalf("KeywordSearchMessages: err=%v len=%d", err, len(kwMsgs))
	}
	if _, err := store.KeywordSearchMessages(ctx, "WAL", "alice", "sess-other", 5); err != nil {
		t.Fatalf("KeywordSearchMessages excludeSession: %v", err)
	}
	userMsgs, err := store.SearchMessagesByUser(ctx, "alice", []float32{1, 0, 0, 0}, "", 5)
	if err != nil || len(userMsgs) == 0 {
		t.Fatalf("SearchMessagesByUser: err=%v len=%d", err, len(userMsgs))
	}
	if _, err := store.SearchMessagesByUser(ctx, "alice", []float32{1, 0, 0, 0}, "sess-other", 5); err != nil {
		t.Fatalf("SearchMessagesByUser excludeSession: %v", err)
	}

	_ = store.Close()
	if err := store.CreateSession(ctx, &Session{ID: "s2"}); err == nil {
		t.Errorf("expected closed error on CreateSession")
	}
	if err := store.AddMessage(ctx, &Message{ID: "m4", SessionID: "sess-1"}); err == nil {
		t.Errorf("expected closed error on AddMessage")
	}
}

func TestLoggerAndIndexExportImportCoverage(t *testing.T) {
	ctx := context.Background()
	levels := []LogLevel{LevelDebug, LevelInfo, LevelWarn, LevelError, LogLevel(99)}
	for _, lvl := range levels {
		if lvl.String() == "" {
			t.Errorf("empty String for level %d", lvl)
		}
	}

	var buf strings.Builder
	logger := NewLogger(&buf, LevelInfo).With("component", "core")
	logger.Debug("filtered-out", "k", "v")
	logger.Info("hello", "k", 1)
	logger.Warn("careful", "k", 2)
	logger.Error("failed", "err", "boom")
	out := buf.String()
	if strings.Contains(out, "filtered-out") {
		t.Errorf("debug message should be filtered below LevelInfo")
	}
	for _, want := range []string{"[INFO]", "[WARN]", "[ERROR]", "component=core", "hello", "careful", "failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in logger output %q", want, out)
		}
	}
	_ = NewStdLogger(LevelWarn)
	nop := NopLogger().With("a", "b")
	nop.Debug("x")
	nop.Info("x")
	nop.Warn("x")
	nop.Error("x")

	// ExportIndex / ImportIndex round-trip + ImportStats.String().
	store := newTestCoreStore(t, 4, true)
	if err := store.Upsert(ctx, &Embedding{ID: "idx-1", Collection: "default", Content: "alpha", Vector: []float32{1, 0, 0, 0}}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := store.Upsert(ctx, &Embedding{ID: "idx-2", Collection: "default", Content: "beta", Vector: []float32{0, 1, 0, 0}}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	idxPath := filepath.Join(t.TempDir(), "index.bin")
	if err := store.ExportIndex(ctx, idxPath); err != nil {
		t.Fatalf("ExportIndex: %v", err)
	}
	if err := store.ImportIndex(ctx, idxPath); err != nil {
		t.Fatalf("ImportIndex: %v", err)
	}
	if s := (&ImportStats{}).String(); s == "" {
		t.Errorf("unexpected empty ImportStats.String()")
	}
}
