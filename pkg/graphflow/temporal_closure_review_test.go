package graphflow

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestExplicitTemporalSupersedeRaisesSupportingMemoryForReview(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "temporal_review.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	t0 := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)

	// Save a memory asserting an open temporal relation (no ontology needed).
	if _, err := db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID: "mem-beijing",
		Scope:    cortexdb.MemoryScopeGlobal,
		Content:  "Leo lives in Beijing.",
		Entities: []cortexdb.ToolEntityInput{
			{Name: "Leo", Type: "Person"},
			{Name: "Beijing", Type: "City"},
		},
		Relations: []cortexdb.ToolRelationInput{
			{
				From:      "Leo",
				To:        "Beijing",
				Type:      "lives_in",
				ValidFrom: t0.Format(time.RFC3339),
			},
		},
	}); err != nil {
		t.Fatalf("SaveMemory: %v", err)
	}

	// Explicitly supersede the open fact via SaveTemporalFact (Supersede: true).
	if err := SaveTemporalFact(ctx, db, TemporalFact{
		From:      "Leo",
		To:        "Vienna",
		Type:      "lives_in",
		ValidFrom: &t1,
		Supersede: true,
	}); err != nil {
		t.Fatalf("SaveTemporalFact: %v", err)
	}

	recs, err := db.NeedsAttention(ctx, 20)
	if err != nil {
		t.Fatalf("NeedsAttention: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("NeedsAttention count = %d, want 1 (%+v)", len(recs), recs)
	}
	r := recs[0]
	if r.Source != "memory:mem-beijing" || r.Grade != cortexdb.GradeHeld || r.State != cortexdb.StateNeedsReviewEdgeClosed {
		t.Fatalf("unexpected review record: %+v", r)
	}
	for _, want := range []string{"Beijing", "Vienna", "explicit supersede"} {
		if !strings.Contains(r.Why, want) {
			t.Errorf("review Why = %q, want substring %q", r.Why, want)
		}
	}
}
