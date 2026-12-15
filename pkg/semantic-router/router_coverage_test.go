package semanticrouter

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

type stubEmbedder struct {
	dim       int
	failBatch bool
	failEmbed bool
}

func (e *stubEmbedder) Dimensions() int { return e.dim }

func (e *stubEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if e.failEmbed {
		return nil, errors.New("embed failed")
	}
	v := make([]float32, e.dim)
	if len(text) > 0 {
		v[int(text[0])%e.dim] = 1.0
	} else {
		v[0] = 1.0
	}
	return v, nil
}

func (e *stubEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if e.failBatch {
		return nil, errors.New("batch unsupported")
	}
	out := make([][]float32, len(texts))
	for i, s := range texts {
		v, err := e.Embed(ctx, s)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func TestRouterStorePersistenceAndOptionsCoverage(t *testing.T) {
	ctx := context.Background()
	emb := &stubEmbedder{dim: 4}

	// Constructor validation & options.
	if _, err := NewRouter(nil); err == nil {
		t.Errorf("expected error for nil embedder")
	}
	if _, err := NewRouterWithStore(nil, emb); err == nil {
		t.Errorf("expected error for nil store")
	}
	if _, err := NewRouterWithStore(&core.SQLiteStore{}, nil); err == nil {
		t.Errorf("expected error for nil embedder with store")
	}

	store, err := core.New(filepath.Join(t.TempDir(), "routes.db"), 4)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Init(ctx); err != nil {
		t.Fatalf("store.Init: %v", err)
	}

	r, err := NewRouterWithStore(
		store,
		emb,
		WithThreshold(0.5),
		WithSimilarityFunc(core.CosineSimilarity),
		WithTopK(3),
		WithCacheEmbeddings(false),
	)
	if err != nil {
		t.Fatalf("NewRouterWithStore: %v", err)
	}

	if err := r.Add(&Route{Name: "billing", Utterances: []string{"billing invoice", "billing refund"}}); err != nil {
		t.Fatalf("Add billing: %v", err)
	}
	if err := r.AddBatch([]*Route{
		{Name: "support", Utterances: []string{"support ticket"}},
		{Name: "sales", Utterances: []string{"sales demo"}},
	}); err != nil {
		t.Fatalf("AddBatch: %v", err)
	}
	// Duplicate / invalid AddBatch cases.
	if err := r.AddBatch([]*Route{nil}); err == nil {
		t.Errorf("expected nil route error")
	}
	if err := r.AddBatch([]*Route{{Name: "", Utterances: []string{"x"}}}); err == nil {
		t.Errorf("expected empty name error")
	}
	if err := r.AddBatch([]*Route{{Name: "empty"}}); err == nil {
		t.Errorf("expected empty utterances error")
	}
	if err := r.AddBatch([]*Route{{Name: "billing", Utterances: []string{"x"}}}); err == nil {
		t.Errorf("expected duplicate name error")
	}

	// Route + RouteBatch + Stats + Get + List.
	res, err := r.Route(ctx, "billing question")
	if err != nil || !res.Matched || res.RouteName != "billing" {
		t.Fatalf("Route billing: res=%+v err=%v", res, err)
	}
	batchRes, err := r.RouteBatch(ctx, []string{"billing question", ""})
	if err != nil || len(batchRes) != 2 {
		t.Fatalf("RouteBatch: len=%d err=%v", len(batchRes), err)
	}
	if r.Get("billing") == nil || r.Get("missing") != nil || len(r.List()) != 3 {
		t.Fatalf("unexpected Get/List: %v", r.List())
	}
	if stats := r.Stats(); stats["has_persistent_store"] != true || stats["route_count"] != 3 {
		t.Fatalf("unexpected Stats: %+v", stats)
	}

	// Reload routes from store into a brand-new RouterWithStore.
	r2, err := NewRouterWithStore(store, emb)
	if err != nil || len(r2.List()) == 0 {
		t.Fatalf("reload NewRouterWithStore: len=%d err=%v", len(r2.List()), err)
	}

	// Remove persisted route + missing route.
	if err := r.Remove("sales"); err != nil {
		t.Fatalf("Remove sales: %v", err)
	}
	if err := r.Remove("missing"); err == nil {
		t.Errorf("expected error removing missing route")
	}

	// Batch embedder fallback to single Embed + CacheEmbeddings=false path.
	fallbackEmb := &stubEmbedder{dim: 4, failBatch: true}
	r3, err := NewRouter(fallbackEmb, WithCacheEmbeddings(false))
	if err != nil {
		t.Fatalf("NewRouter fallback: %v", err)
	}
	_ = r3.Add(&Route{Name: "alpha", Utterances: []string{"alpha query"}})
	if res, err := r3.Route(ctx, "alpha query"); err != nil || !res.Matched {
		t.Fatalf("fallback Route: res=%+v err=%v", res, err)
	}
}
