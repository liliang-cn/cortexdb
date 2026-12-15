package graphflow

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

type seqJSONGen struct {
	replies []string
	idx     int
	failAt  int
}

func (g *seqJSONGen) GenerateJSON(_ context.Context, _, _ string) ([]byte, error) {
	i := g.idx
	g.idx++
	if g.failAt >= 0 && i == g.failAt {
		return nil, errors.New("llm error")
	}
	if i >= len(g.replies) {
		return []byte(`{"enough":true,"answer":"final synthesized answer"}`), nil
	}
	return []byte(g.replies[i]), nil
}

func TestMultiHopSearchCoverage(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "mh.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, _ = db.SaveKnowledge(ctx, cortexdb.KnowledgeSaveRequest{
		KnowledgeID: "k-team",
		Title:       "Ownership",
		Content:     "checkout-service is owned by Platform Team. Platform Team is led by Alice.",
	})

	// Validation error branches.
	if _, err := MultiHopSearch(ctx, nil, "q", MultiHopOptions{LLM: &seqJSONGen{failAt: -1}}); err == nil {
		t.Errorf("expected nil db error")
	}
	if _, err := MultiHopSearch(ctx, db, "q", MultiHopOptions{}); err == nil {
		t.Errorf("expected nil LLM error")
	}
	if _, err := MultiHopSearch(ctx, db, "   ", MultiHopOptions{LLM: &seqJSONGen{failAt: -1}}); err == nil {
		t.Errorf("expected empty query error")
	}

	// 2-hop search where hop 1 requests follow-up and hop 2 leaves answer blank -> triggers reduceMultiHop.
	gen := &seqJSONGen{
		failAt: -1,
		replies: []string{
			`{"enough":false,"next_query":"Platform Team lead"}`,
			`{"enough":true,"answer":""}`,
			`{"answer":"Alice leads Platform Team which owns checkout-service."}`,
		},
	}
	res, err := MultiHopSearch(ctx, db, "Who leads the team that owns checkout-service?", MultiHopOptions{
		LLM:        gen,
		MaxHops:    3,
		TopKPerHop: 5,
	})
	if err != nil || res.Hops != 2 || res.Answer == "" {
		t.Fatalf("MultiHopSearch 2-hop: res=%+v err=%v", res, err)
	}

	// Loop guard (repeated query stops loop).
	loopGen := &seqJSONGen{
		failAt: -1,
		replies: []string{
			`{"enough":false,"next_query":"checkout-service"}`,
			`{"answer":"Loop guard stopped cleanly."}`,
		},
	}
	res2, err := MultiHopSearch(ctx, db, "checkout-service", MultiHopOptions{LLM: loopGen})
	if err != nil || res2.Hops != 1 {
		t.Fatalf("MultiHopSearch loop guard: res=%+v err=%v", res2, err)
	}
}
