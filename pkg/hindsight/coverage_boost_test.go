package hindsight

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestHindsightAccessorsPersistenceTemporalAndObserveCoverage(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "hs_cov.db")

	sys, err := New(&Config{DBPath: dbPath, VectorDim: 3})
	if err != nil {
		t.Fatalf("hindsight.New: %v", err)
	}
	if sys.DB() == nil || sys.Store() == nil || sys.Graph() == nil {
		t.Fatalf("expected non-nil DB/Store/Graph accessors")
	}

	bank := &Bank{
		ID:          "eng-bank",
		Name:        "Engineering",
		Description: "Engineering decisions and preferences",
		Disposition: &Disposition{Skepticism: 3, Literalism: 4, Empathy: 3},
	}
	if err := sys.CreateBank(ctx, bank); err != nil {
		t.Fatalf("CreateBank: %v", err)
	}
	if b, ok := sys.GetBank("eng-bank"); !ok || b.Name != "Engineering" {
		t.Fatalf("GetBank: ok=%v bank=%+v", ok, b)
	}
	if _, ok := sys.GetBank("missing-bank"); ok {
		t.Errorf("expected missing-bank not found")
	}

	now := time.Now().UTC()
	for i, m := range []*Memory{
		{ID: "h1", BankID: "eng-bank", Type: WorldMemory, Content: "User prefers SQLite WAL mode because it avoids write locks.", Vector: []float32{1, 0, 0}, Entities: []string{"SQLite"}, CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "h2", BankID: "eng-bank", Type: BankMemory, Content: "User prefers Go race detector because it catches data races early.", Vector: []float32{0.9, 0.1, 0}, Entities: []string{"Go"}, CreatedAt: now.Add(-1 * time.Hour)},
		{ID: "h3", BankID: "eng-bank", Type: OpinionMemory, Confidence: 0.85, Content: "SQLite WAL mode causes faster concurrent reads.", Vector: []float32{0.8, 0.2, 0}, Entities: []string{"SQLite"}, CreatedAt: now},
	} {
		if err := sys.Retain(ctx, m); err != nil {
			t.Fatalf("Retain %d: %v", i, err)
		}
	}

	start := now.Add(-3 * time.Hour)
	end := now.Add(time.Hour)
	recs, err := sys.Recall(ctx, &RecallRequest{
		BankID:      "eng-bank",
		Query:       "SQLite WAL mode",
		QueryVector: []float32{1, 0, 0},
		Strategy: &RecallStrategy{
			Temporal: &TemporalFilter{Start: &start, End: &end},
			Entity:   []string{"SQLite"},
			Memory:   true,
			Priming:  true,
			TopK:     5,
		},
		TopK: 5,
	})
	if err != nil || len(recs) == 0 {
		t.Fatalf("Recall all strategies: len=%d err=%v", len(recs), err)
	}

	if resp, err := sys.Observe(ctx, &ReflectRequest{
		BankID:      "eng-bank",
		Query:       "SQLite preferences",
		QueryVector: []float32{1, 0, 0},
		TopK:        5,
	}); err != nil || resp == nil {
		t.Fatalf("Observe: resp=%+v err=%v", resp, err)
	}
	if _, err := sys.GetObservations(ctx, "eng-bank"); err != nil {
		t.Fatalf("GetObservations: %v", err)
	}

	// Re-open to exercise loadPersistedBanks & nodeToBank.
	if err := sys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	sys2, err := New(&Config{DBPath: dbPath, VectorDim: 3})
	if err != nil {
		t.Fatalf("reopen hindsight.New: %v", err)
	}
	defer func() { _ = sys2.Close() }()
	if _, ok := sys2.GetBank("eng-bank"); !ok {
		t.Errorf("expected eng-bank to reload via loadPersistedBanks")
	}
}
