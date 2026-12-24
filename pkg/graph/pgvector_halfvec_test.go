package graph

import (
	"context"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/internal/pgscan"
	"github.com/liliang-cn/cortexdb/v2/internal/pgtest"
)

// A table too wide for a float index is searched through the halfvec one. The
// query has to repeat the index's expression exactly: if the two drift apart,
// the answers stay right and every search becomes a sequential scan, so this
// checks that the index was read and not only what came back.
func TestANearestNeighbourSearchUsesTheHalfvecIndex(t *testing.T) {
	db := pgtest.Open(t, "graph_halfvec_search")
	if db == nil {
		t.Skip(pgtest.EnvDSN + " is unset — the halfvec graph search is NOT covered by this run")
	}
	ctx := context.Background()
	// One connection, so the planner setting below reaches the search and the
	// statistics it leaves behind can be flushed from the session that made them.
	db.SetMaxOpenConns(1)

	const dims, count = 3072, 30
	g := openMirror(t, db, dims)
	if v := pgscan.ExtensionVersion(ctx, db); !pgscan.SupportsHalfvec(v) {
		t.Skipf("pgvector %s has no halfvec", v)
	}
	if !g.vecCap.Indexed || !g.vecCap.Halfvec {
		t.Fatalf("Indexed = %v, Halfvec = %v, want both (reason: %q)", g.vecCap.Indexed, g.vecCap.Halfvec, g.vecCap.Reason)
	}
	nodes := wideNodes("n", count, dims, 1)
	if _, err := g.UpsertNodesBatch(ctx, nodes); err != nil {
		t.Fatal(err)
	}
	// A table this small would otherwise be read sequentially whatever the query.
	if _, err := db.ExecContext(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}

	indexScans := func() (n int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT idx_scan FROM pg_stat_user_indexes
			WHERE schemaname = current_schema() AND indexrelname = 'idx_graph_node_vectors_hv'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 5 is within pgvector's default ef_search and runs as a plain query; the
	// larger limit runs in a transaction that raises it.
	for _, limit := range []int{5, pgscan.DefaultEfSearch + 1} {
		before := indexScans()
		for _, n := range nodes {
			ids, err := g.pgNearestIDs(ctx, n.Vector, limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(ids) != min(limit, count) || ids[0] != n.ID {
				t.Fatalf("limit %d, nearest to %s: %v; want %d ids, itself first", limit, n.ID, ids, min(limit, count))
			}
		}
		if after := indexScans(); after-before < len(nodes) {
			t.Errorf("limit %d: %d searches made %d scans of the halfvec index", limit, len(nodes), after-before)
		}
	}
}
