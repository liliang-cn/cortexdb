package graph

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
)

func logTestVector(r *rand.Rand) []float32 {
	v := make([]float32, 4)
	for i := range v {
		v[i] = r.Float32() + 0.01
	}
	return v
}

func mustUpsertNode(t *testing.T, g *GraphStore, id string, vector []float32) {
	t.Helper()
	if err := g.UpsertNode(context.Background(), &GraphNode{ID: id, NodeType: "Doc", Content: id, Vector: vector}); err != nil {
		t.Fatalf("UpsertNode %s: %v", id, err)
	}
}

// requireIndexMatchesTable fails unless the index a search would use holds
// exactly the vectors of the table.
func requireIndexMatchesTable(t *testing.T, g *GraphStore, when string) *HNSWGraphIndex {
	t.Helper()
	ctx := context.Background()
	idx := g.ensureNodeHNSW(ctx, 4)
	if idx == nil {
		t.Fatalf("%s: no index", when)
	}
	rows, err := g.query(ctx, `SELECT id, vector FROM graph_nodes WHERE length(vector) > 4`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			t.Fatal(err)
		}
		want, err := encoding.DecodeVector(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := idx.index.Vector(id); !ok || !slices.Equal(got, want) {
			t.Fatalf("%s: index holds %v for %s, the table %v", when, got, id, want)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := idx.index.Count(); got != n {
		t.Fatalf("%s: index holds %d nodes, the table %d", when, got, n)
	}
	return idx
}

// A delete and a re-save commit nodes in the caller's transaction and sync
// afterwards. Each used to cost the next search a whole build.
func TestNodeHNSWIsNotRebuiltAfterATransactionalDelete(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "g.db"))
	defer func() { _ = store.Close() }()
	r := rand.New(rand.NewSource(1))
	for i := range 20 {
		mustUpsertNode(t, g, fmt.Sprintf("n:%d", i), logTestVector(r))
	}
	first := requireIndexMatchesTable(t, g, "after the build")

	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	upserts := []*GraphNode{{ID: "n:new", NodeType: "Doc", Content: "new", Vector: logTestVector(r)}, {ID: "n:none", NodeType: "Doc", Content: "none"}}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_nodes WHERE id IN ('n:3', 'n:4')`); err != nil {
		t.Fatal(err)
	}
	if res, err := g.ExecuteBatchTx(ctx, tx, &BatchGraphOperation{NodeUpserts: upserts}); err != nil || res.Err() != nil {
		t.Fatalf("ExecuteBatchTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	g.SyncDeletedNodeIDs(ctx, []string{"n:3", "n:4", "n:absent"})
	g.SyncUpsertedNodes(ctx, upserts)

	if requireIndexMatchesTable(t, g, "after the re-save") != first {
		t.Fatal("the index was rebuilt")
	}
}

// Writing a node that does not change used to pass another handle's insert off
// as this one's own, and hide it for good.
func TestNodeHNSWSeesAnotherHandlesWriteBehindAnUnchangedOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "g.db")
	storeA, a := openGraphOnPath(t, path)
	defer func() { _ = storeA.Close() }()
	storeB, b := openGraphOnPath(t, path)
	defer func() { _ = storeB.Close() }()
	mustUpsertNode(t, a, "n:keep", []float32{1, 0, 0, 0})
	requireIndexMatchesTable(t, a, "after the build")

	mustUpsertNode(t, b, "n:other", []float32{0, 1, 0, 0})
	mustUpsertNode(t, a, "n:keep", []float32{1, 0, 0, 0})
	requireIndexMatchesTable(t, a, "after both writes")
}

// Two handles writing at random, through paths that sync and paths that do not.
func TestNodeHNSWFollowsRandomWritesFromTwoHandles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "g.db")
	storeA, a := openGraphOnPath(t, path)
	defer func() { _ = storeA.Close() }()
	storeB, b := openGraphOnPath(t, path)
	defer func() { _ = storeB.Close() }()
	mustUpsertNode(t, a, "n:0", []float32{1, 0, 0, 0})
	firstA := requireIndexMatchesTable(t, a, "first")

	r := rand.New(rand.NewSource(7))
	for step := range 400 {
		g := []*GraphStore{a, b}[r.Intn(2)]
		id := fmt.Sprintf("n:%d", r.Intn(30))
		var err error
		switch r.Intn(6) {
		case 0, 1:
			mustUpsertNode(t, g, id, logTestVector(r))
		case 2: // loses its vector
			mustUpsertNode(t, g, id, nil)
		case 3: // a batch, which leaves the index to the next search
			_, err = g.UpsertNodesBatch(ctx, []*GraphNode{{ID: "batch:" + id, NodeType: "Doc", Vector: logTestVector(r)}})
		case 4:
			_, err = g.DeleteNodesBatch(ctx, []string{id, "batch:" + id})
		case 5: // renamed behind the store's back
			_, err = g.exec(ctx, `UPDATE OR IGNORE graph_nodes SET id = ? WHERE id = ?`, fmt.Sprintf("n:%d", r.Intn(30)), id)
		}
		if err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		if r.Intn(4) == 0 {
			if requireIndexMatchesTable(t, a, fmt.Sprintf("step %d", step)) != firstA {
				t.Fatalf("step %d: the index was rebuilt", step)
			}
		}
	}
	requireIndexMatchesTable(t, b, "the other handle")
}

// An index further behind than the log reaches is rebuilt, not half updated.
func TestNodeHNSWIsRebuiltWhenTheLogDoesNotReachBack(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "g.db"))
	defer func() { _ = store.Close() }()
	mustUpsertNode(t, g, "n:0", []float32{1, 0, 0, 0})
	first := requireIndexMatchesTable(t, g, "first")

	raw, err := encoding.EncodeVector([]float32{0, 1, 0, 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.exec(ctx, `
		WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i <= ?)
		INSERT INTO graph_nodes (id, vector, content, node_type) SELECT 'bulk:' || i, ?, '', 'Doc' FROM c`,
		nodeVectorLogSize, raw); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := g.queryRow(ctx, `SELECT COUNT(*) FROM `+nodeVectorLogTable).Scan(&kept); err != nil || kept != nodeVectorLogSize {
		t.Fatalf("the log keeps %d changes, want %d (%v)", kept, nodeVectorLogSize, err)
	}
	if requireIndexMatchesTable(t, g, "after the bulk insert") == first {
		t.Fatal("the index was not rebuilt")
	}
}

// Files written by earlier versions have triggers of the same names that count
// changes and do not log them.
func TestNodeHNSWReplacesTriggersThatDoNotLog(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "g.db")
	store, g := openGraphOnPath(t, path)
	for _, stmt := range []string{
		`CREATE TABLE ` + nodeVectorVersionTable + ` (id INTEGER PRIMARY KEY, version INTEGER NOT NULL)`,
		`INSERT INTO ` + nodeVectorVersionTable + ` (id, version) VALUES (1, 41)`,
		`CREATE TRIGGER graph_node_vector_version_ad AFTER DELETE ON graph_nodes BEGIN
			UPDATE ` + nodeVectorVersionTable + ` SET version = version + 1 WHERE id = 1;
		END`,
	} {
		if _, err := g.exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	mustUpsertNode(t, g, "n:1", []float32{1, 0, 0, 0})
	mustUpsertNode(t, g, "n:2", []float32{0, 1, 0, 0})
	first := requireIndexMatchesTable(t, g, "first")
	if err := g.DeleteNode(ctx, "n:1"); err != nil {
		t.Fatal(err)
	}
	if requireIndexMatchesTable(t, g, "after the delete") != first {
		t.Fatal("the index was rebuilt")
	}

	// Opening the file again leaves triggers that are already right alone.
	schemaVersion := func(g *GraphStore) (v int) {
		if err := g.queryRow(ctx, `PRAGMA schema_version`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	_ = store.Close()
	store, g = openGraphOnPath(t, path)
	defer func() { _ = store.Close() }()
	before := schemaVersion(g)
	requireIndexMatchesTable(t, g, "reopened")
	if after := schemaVersion(g); after != before {
		t.Fatalf("schema version went from %d to %d on a file that was up to date", before, after)
	}
}

// A search in a read transaction older than the index reads the table it sees,
// and leaves the index to the others.
func TestNodeHNSWIsNotUsedByAnOlderReadTransaction(t *testing.T) {
	ctx := context.Background()
	store, g := openGraphOnPath(t, filepath.Join(t.TempDir(), "g.db"))
	defer func() { _ = store.Close() }()
	mustUpsertNode(t, g, "n:1", []float32{1, 0, 0, 0})
	mustUpsertNode(t, g, "n:2", []float32{0, 1, 0, 0})
	requireIndexMatchesTable(t, g, "first")

	tx, err := g.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	inTx := WithReadTx(ctx, tx)
	if _, ok := g.readNodeVectorVersion(inTx); !ok { // takes the snapshot
		t.Fatal("no version")
	}
	if err := g.DeleteNode(ctx, "n:2"); err != nil {
		t.Fatal(err)
	}
	current := requireIndexMatchesTable(t, g, "after the delete")

	hits, err := g.HybridSearch(inTx, &HybridQuery{Vector: []float32{0, 1, 0, 0}, TopK: 1})
	if err != nil || len(hits) != 1 || hits[0].Node.ID != "n:2" {
		t.Fatalf("the transaction found %v (%v), want n:2, which it still sees", hits, err)
	}
	if requireIndexMatchesTable(t, g, "after the search") != current {
		t.Fatal("the older transaction replaced the index")
	}
}
