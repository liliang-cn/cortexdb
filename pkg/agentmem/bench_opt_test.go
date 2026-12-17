package agentmem

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func BenchmarkAgentMemSearchAndList(b *testing.B) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(b.TempDir(), "bench_agentmem.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	store, err := New(db)
	if err != nil {
		b.Fatal(err)
	}

	scope := Scope{Type: ScopeUser, ID: "bench-user"}
	now := time.Now().UTC()
	for i := 0; i < 200; i++ {
		m := &Memory{
			ID:          fmt.Sprintf("am-%04d", i),
			Scope:       scope,
			Type:        TypeFact,
			Content:     fmt.Sprintf("Deployment cluster %d uses failover quorum checkpoints and DRBD sync", i),
			Importance:  0.8,
			Tags:        []string{"ops", "cluster", fmt.Sprintf("node-%d", i%10)},
			Keywords:    []string{"failover", "quorum", "drbd"},
			EvidenceIDs: []string{fmt.Sprintf("ev-%d", i)},
			RevisionHistory: []Revision{
				{At: now, By: "agent", Summary: "initial capture"},
			},
		}
		if err := store.Save(ctx, m); err != nil {
			b.Fatal(err)
		}
	}

	b.Run("SearchByScopeTop20", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hits, err := store.SearchByScope(ctx, "failover quorum checkpoints", []Scope{scope}, SearchOptions{TopK: 20})
			if err != nil {
				b.Fatal(err)
			}
			if len(hits) != 20 || len(hits[0].Memory.Tags) != 3 || len(hits[0].Memory.RevisionHistory) != 1 {
				b.Fatalf("unexpected search hits: len=%d", len(hits))
			}
		}
	})

	b.Run("ListTop50", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			list, total, err := store.List(ctx, 50, 0)
			if err != nil {
				b.Fatal(err)
			}
			if total != 200 || len(list) != 50 || len(list[0].Tags) != 3 {
				b.Fatalf("unexpected list result: len=%d total=%d", len(list), total)
			}
		}
	})
}
