package cortexdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// chunkNodesWithVector counts the chunk nodes that carry a vector.
func chunkNodesWithVector(t *testing.T, db *DB) (with, all int) {
	t.Helper()
	if err := db.queryRow(context.Background(), `SELECT COALESCE(SUM(CASE WHEN length(vector) > 4 THEN 1 ELSE 0 END), 0), COUNT(*)
		FROM graph_nodes WHERE node_type = 'chunk'`).Scan(&with, &all); err != nil {
		t.Fatal(err)
	}
	return with, all
}

// A chunk's vector is its embedding row's; no way in writes it to the node too.
func TestAChunkNodeCarriesNoVector(t *testing.T) {
	ctx := context.Background()
	content := "Fail over to the standby before upgrading the primary."
	for name, write := range map[string]func(*DB) error{
		"knowledge_save": func(db *DB) error {
			_, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "d", Content: content})
			return err
		},
		"ingest_document": func(db *DB) error {
			_, err := db.GraphRAGTools().IngestDocument(ctx, ToolIngestDocumentRequest{DocumentID: "d", Content: content})
			return err
		},
		"InsertGraphDocument": func(db *DB) error {
			_, err := db.InsertGraphDocument(ctx, GraphRAGDocument{ID: "d", Content: content}, GraphRAGIngestOptions{})
			return err
		},
		"a chunk only a mention names": func(db *DB) error {
			_, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{Entities: []ToolEntityInput{{Name: "standby", ChunkIDs: []string{"chunk:d:000"}}}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := &modelEmbedder{name: "a", dim: 32}
			db := openBrain(t, filepath.Join(t.TempDir(), "brain.db"), WithEmbedder(m))
			if err := write(db); err != nil {
				t.Fatal(err)
			}
			if with, all := chunkNodesWithVector(t, db); all != 1 || with != 0 {
				t.Errorf("%d of %d chunk nodes carry a vector, want 0 of 1", with, all)
			}
			if row, err := db.store.GetByID(ctx, "chunk:d:000"); err == nil && len(row.Vector) != 32 {
				t.Errorf("the embedding row has %d numbers, want 32", len(row.Vector))
			}
		})
	}
}

// A brain written by an earlier release has the copies. Saving the document
// again, healing its chunk and switching the model each take them away.
func TestAnOldChunkNodeVectorGoes(t *testing.T) {
	ctx := context.Background()
	a := &modelEmbedder{name: "a", dim: 32}
	doc := KnowledgeSaveRequest{KnowledgeID: "d", Content: "Written before."}
	for name, step := range map[string]func(*DB) error{
		"save again": func(db *DB) error { _, err := db.SaveKnowledge(ctx, doc); return err },
		"heal": func(db *DB) error {
			db.embedder, db.embedderName = a, a.name
			_, err := db.healChunkVectors(ctx)
			return err
		},
		"switch": func(db *DB) error { _, err := db.SwitchEmbedder(ctx, "a", a, SwitchOptions{}); return err },
	} {
		t.Run(name, func(t *testing.T) {
			db := openBrain(t, filepath.Join(t.TempDir(), "brain.db"), WithVectorHealing(VectorHealOptions{Disabled: true}))
			if _, err := db.SaveKnowledge(ctx, doc); err != nil {
				t.Fatal(err)
			}
			if _, err := db.SQL().ExecContext(ctx, `UPDATE graph_nodes SET vector = (SELECT vector FROM embeddings WHERE embeddings.id = graph_nodes.id) WHERE node_type = 'chunk'`); err != nil {
				t.Fatal(err)
			}
			if with, _ := chunkNodesWithVector(t, db); with != 1 {
				t.Fatalf("the old copy is not in place: %d", with)
			}
			if err := step(db); err != nil {
				t.Fatal(err)
			}
			if with, all := chunkNodesWithVector(t, db); all != 1 || with != 0 {
				t.Errorf("%d of %d chunk nodes still carry a vector", with, all)
			}
		})
	}
}

// A vector that cannot be read is as good as none: a chunk node loses it, and
// a decision's node is embedded again.
func TestAModelSwitchReplacesUnreadableNodeVectors(t *testing.T) {
	ctx := context.Background()
	a := &modelEmbedder{name: "a", dim: 32}
	db := openBrain(t, filepath.Join(t.TempDir(), "brain.db"), WithVectorHealing(VectorHealOptions{Disabled: true}))
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "d", Content: "Written before."}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO graph_nodes (id, node_type, content, vector) VALUES ('decision:tabs', '` + DecisionNodeType + `', 'Use tabs', x'')`,
		`UPDATE graph_nodes SET vector = x'0900000001' WHERE node_type = 'chunk' OR id = 'decision:tabs'`,
	} {
		if _, err := db.SQL().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SwitchEmbedder(ctx, "a", a, SwitchOptions{}); err != nil {
		t.Fatal(err)
	}
	if with, all := chunkNodesWithVector(t, db); all != 1 || with != 0 {
		t.Errorf("%d of %d chunk nodes still carry a vector", with, all)
	}
	node, err := db.graph.GetNode(ctx, "decision:tabs")
	if err != nil || len(node.Vector) != a.dim {
		t.Errorf("the decision was not embedded again: %+v, %v", node, err)
	}
}

// copyChunkVectors puts back what an earlier release wrote: each chunk's
// vector on its node too, and in the searchable table on PostgreSQL.
func copyChunkVectors(t *testing.T, db *DB, vectors map[string][]float32) {
	t.Helper()
	if err := db.inTx(context.Background(), func(tx *sql.Tx) error {
		return db.graph.SetNodeVectorsTx(context.Background(), tx, vectors)
	}); err != nil {
		t.Fatal(err)
	}
}

func nodesWithVector(t *testing.T, db *DB) []string {
	t.Helper()
	rows, err := db.query(context.Background(), `SELECT id FROM graph_nodes WHERE length(vector) > 4 ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err := eachRow(rows, func() error {
		var id string
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

// Clearing takes the copies and nothing else: a document's node keeps its
// vector, and so does a chunk node whose vector is stored nowhere else.
func TestClearChunkNodeVectorsParity(t *testing.T) {
	for engine, open := range map[string]func(*testing.T) *DB{
		"sqlite": func(t *testing.T) *DB {
			cfg := DefaultConfig(filepath.Join(t.TempDir(), "brain.db"))
			cfg.Dimensions = 4
			db, err := Open(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			return db
		},
		"postgres": func(t *testing.T) *DB { return openPostgresBrain(t, 4) },
	} {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			db := open(t)
			defer func(n int) { chunkVectorsPerWrite = n }(chunkVectorsPerWrite)
			chunkVectorsPerWrite = 2

			vectors := map[string][]float32{}
			for _, id := range []string{"a", "b", "c", "d", "e"} {
				if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: id, Content: "Notes on the standby " + id}); err != nil {
					t.Fatal(err)
				}
				row, err := db.store.GetByID(ctx, "chunk:"+id+":000")
				if err != nil {
					t.Fatal(err)
				}
				vectors[row.ID] = row.Vector
			}
			putVectorNode(t, db, "chunk:own:000", "chunk", 1, 0, 0, 0)
			rest := nodesWithVector(t, db)
			copyChunkVectors(t, db, vectors)
			all := nodesWithVector(t, db)
			if len(all) != len(rest)+5 {
				t.Fatalf("the copies are not in place: %v", all)
			}
			search := func() string {
				got, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{Query: "standby", TopK: 5})
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, r := range got.Results {
					ids = append(ids, r.KnowledgeID)
				}
				return strings.Join(ids, " ")
			}
			before := search()
			if err := db.graph.EnableHNSWIndex(4); err != nil {
				t.Fatal(err)
			}

			for _, step := range []struct {
				name string
				opts GraphMaintenanceOptions
				want ChunkVectorReport
				left int
			}{
				{"dry run", GraphMaintenanceOptions{DryRun: true}, ChunkVectorReport{Copies: 5, Kept: 1, DryRun: true}, 5},
				{"limit", GraphMaintenanceOptions{Limit: 1}, ChunkVectorReport{Copies: 5, Cleared: 1, Kept: 1}, 4},
				{"the rest", GraphMaintenanceOptions{}, ChunkVectorReport{Copies: 4, Cleared: 4, Kept: 1}, 0},
				{"again", GraphMaintenanceOptions{}, ChunkVectorReport{Kept: 1}, 0},
			} {
				got, err := db.ClearChunkNodeVectors(ctx, step.opts)
				if err != nil || *got != step.want {
					t.Fatalf("%s: %+v, %v, want %+v", step.name, got, err, step.want)
				}
				if left := len(nodesWithVector(t, db)) - len(rest); left != step.left {
					t.Fatalf("%s: %d copies left, want %d", step.name, left, step.left)
				}
			}
			if got := nodesWithVector(t, db); !slices.Equal(got, rest) {
				t.Errorf("nodes with a vector: %v, want %v", got, rest)
			}
			if hits, err := db.graph.HNSWSearch(ctx, vectors["chunk:a:000"], 20, 0); err != nil {
				t.Error(err)
			} else if slices.ContainsFunc(hits, func(h *graph.HybridResult) bool { return vectors[h.Node.ID] != nil }) {
				t.Error("the index enabled before the clear still finds a cleared chunk")
			}
			if after := search(); after != before || before == "" {
				t.Errorf("search answers %q, before %q", after, before)
			}
			if engine == "postgres" {
				var mirrored int
				if err := db.queryRow(ctx, `SELECT COUNT(*) FROM graph_node_vectors WHERE node_id LIKE 'chunk:%'`).Scan(&mirrored); err != nil || mirrored != 1 {
					t.Errorf("%d chunk nodes in the searchable table, %v, want 1", mirrored, err)
				}
			}
		})
	}
}

// A run stopped in its second transaction keeps the first, and says so.
func TestClearChunkNodeVectorsKeepsWhatAnInterruptedRunDid(t *testing.T) {
	ctx := context.Background()
	defer func(n int) { chunkVectorsPerWrite = n }(chunkVectorsPerWrite)
	chunkVectorsPerWrite = 1
	db := openBrain(t, filepath.Join(t.TempDir(), "brain.db"))
	copies := map[string][]float32{}
	for _, id := range []string{"a", "b", "c"} {
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: id, Content: "Notes on " + id}); err != nil {
			t.Fatal(err)
		}
		copies["chunk:"+id+":000"] = []float32{1, 0}
	}
	copyChunkVectors(t, db, copies)
	if _, err := db.SQL().ExecContext(ctx, `CREATE TRIGGER stop BEFORE UPDATE OF vector ON graph_nodes WHEN OLD.id = 'chunk:b:000' BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	report, err := db.ClearChunkNodeVectors(ctx, GraphMaintenanceOptions{})
	if err == nil || report == nil || *report != (ChunkVectorReport{Copies: 3, Cleared: 1}) {
		t.Fatalf("%+v, %v, want one of three cleared and an error", report, err)
	}
	if with, _ := chunkNodesWithVector(t, db); with != 2 {
		t.Errorf("%d copies left, want 2", with)
	}
}

// An embedding row with an empty vector is not a second home for the node's.
func TestClearChunkNodeVectorsKeepsTheOnlyVector(t *testing.T) {
	ctx := context.Background()
	db := openBrain(t, filepath.Join(t.TempDir(), "brain.db"))
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "d", Content: "Written before."}); err != nil {
		t.Fatal(err)
	}
	copyChunkVectors(t, db, map[string][]float32{"chunk:d:000": {1, 0}})
	if _, err := db.SQL().ExecContext(ctx, `UPDATE embeddings SET vector = x'00000000'`); err != nil {
		t.Fatal(err)
	}
	got, err := db.ClearChunkNodeVectors(ctx, GraphMaintenanceOptions{})
	if err != nil || *got != (ChunkVectorReport{Kept: 1}) {
		t.Fatalf("%+v, %v, want one kept", got, err)
	}
}

func TestClearChunkNodeVectorsReportsItsFailures(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct{ sql, want string }{
		"no embeddings":     {`ALTER TABLE embeddings RENAME COLUMN vector TO vector_hidden`, "list chunk node vectors"},
		"an unreadable id":  {`INSERT INTO graph_nodes (id, node_type, content, vector) VALUES (NULL, 'chunk', '', x'010000000000803f')`, "list chunk node vectors"},
		"a refused write":   {`CREATE TRIGGER no_clear BEFORE UPDATE OF vector ON graph_nodes BEGIN SELECT RAISE(ABORT, 'blocked'); END`, "blocked"},
		"a closed database": {"", "list chunk node vectors"},
	} {
		t.Run(name, func(t *testing.T) {
			db := openBrain(t, filepath.Join(t.TempDir(), "brain.db"))
			if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "d", Content: "Written before."}); err != nil {
				t.Fatal(err)
			}
			copyChunkVectors(t, db, map[string][]float32{"chunk:d:000": {1, 0}})
			dropChangeLogTriggers(t, db, "graph_nodes")
			if c.sql == "" {
				_ = db.Close()
			} else if _, err := db.SQL().ExecContext(ctx, c.sql); err != nil {
				t.Fatal(err)
			}
			report, err := db.ClearChunkNodeVectors(ctx, GraphMaintenanceOptions{})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if report != nil && report.Cleared != 0 {
				t.Errorf("%d reported cleared by a write that failed", report.Cleared)
			}
		})
	}
}

// pgvector has no length(vector), so the PostgreSQL query must not ask for it.
func TestChunkVectorCopiesQueryPerEngine(t *testing.T) {
	if q := chunkVectorCopiesQuery(sqldialect.Postgres); strings.Contains(q, "length(e.vector)") || !strings.Contains(q, "e.vector IS NOT NULL") {
		t.Errorf("PostgreSQL: %s", q)
	}
	if q := chunkVectorCopiesQuery(sqldialect.SQLite); !strings.Contains(q, "length(e.vector) > 4") {
		t.Errorf("SQLite: %s", q)
	}
}
