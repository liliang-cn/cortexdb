package cortexdb

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

// A store filled without an embedder holds placeholder vectors of another
// width. Reopened with the embedder, a repair has to rewrite them, whatever
// the vector index.
func TestARepairRewritesPlaceholderVectorsUnderEachIndex(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index core.IndexType
	}{{"hnsw", core.IndexTypeHNSW}, {"binary", core.IndexTypeBinary}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "repair.db")
			embedder := &fixedDimEmbedder{dim: 8}

			seed, err := Open(DefaultConfig(path), WithEmbedder(embedder))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			seedRow(t, seed, "old-1", "legacy", "first placeholder chunk", 32)
			seedRow(t, seed, "old-2", "legacy", "second placeholder chunk", 32)
			if err := seed.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}

			config := DefaultConfig(path)
			config.IndexType = tc.index
			db, err := Open(config, WithEmbedder(embedder))
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			got, err := db.ReembedMismatchedVectors(ctx, ReembedOptions{})
			if err != nil {
				t.Fatalf("re-embed: %v", err)
			}
			if got.Reembedded != 2 || got.Failed != 0 {
				t.Fatalf("re-embedded %d rows with %d failures, want 2/0 (%v)", got.Reembedded, got.Failed, got.Errors)
			}
			after, err := db.ReembedMismatchedVectors(ctx, ReembedOptions{DryRun: true})
			if err != nil || after.Candidates != 0 {
				t.Fatalf("%d rows still mismatched after the repair (%v)", after.Candidates, err)
			}
		})
	}
}
