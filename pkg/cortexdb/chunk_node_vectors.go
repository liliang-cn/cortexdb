package cortexdb

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// chunkVectorsPerWrite is how many chunk nodes one transaction clears, so a
// large brain is not locked for the whole run and an interrupted run keeps
// what it did.
var chunkVectorsPerWrite = 500

// ChunkVectorReport says what ClearChunkNodeVectors found and did.
type ChunkVectorReport struct {
	// Copies counts the chunk nodes whose chunk has its own vector.
	Copies int `json:"copies"`
	// Cleared counts the copies removed; 0 on a dry run.
	Cleared int `json:"cleared"`
	// Kept counts the chunk nodes with a vector whose chunk has none in an
	// embedding row. They are never cleared.
	Kept   int  `json:"kept"`
	DryRun bool `json:"dry_run"`
}

// ClearChunkNodeVectors removes the vector earlier releases wrote to each
// chunk's graph node as well as to its embedding row. Only a node whose
// embedding row has a vector is cleared: search reads that row, so it answers
// as before. The two vectors are not compared: the row's is the one that
// counts, and vector_dimension_repair makes it again if its width is wrong.
// Running it again finds what is left.
//
// The database shrinks only when it is vacuumed (VACUUM FULL on PostgreSQL);
// until then the space is free for new rows.
func (db *DB) ClearChunkNodeVectors(ctx context.Context, opts GraphMaintenanceOptions) (*ChunkVectorReport, error) {
	report := &ChunkVectorReport{DryRun: opts.DryRun}
	var copies []string
	rows, err := db.query(ctx, chunkVectorCopiesQuery(db.Dialect().Kind()))
	if err != nil {
		return nil, fmt.Errorf("list chunk node vectors: %w", err)
	}
	err = eachRow(rows, func() error {
		var id string
		var stored bool
		if err := rows.Scan(&id, &stored); err != nil {
			return err
		}
		if stored {
			copies = append(copies, id)
		} else {
			report.Kept++
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list chunk node vectors: %w", err)
	}
	report.Copies = len(copies)
	if opts.DryRun {
		return report, nil
	}
	if opts.Limit > 0 && len(copies) > opts.Limit {
		copies = copies[:opts.Limit]
	}
	for ids := range slices.Chunk(copies, chunkVectorsPerWrite) {
		none := make(map[string][]float32, len(ids))
		for _, id := range ids {
			none[id] = nil
		}
		if err := db.inTx(ctx, func(tx *sql.Tx) error { return db.graph.SetNodeVectorsTx(ctx, tx, none) }); err != nil {
			return report, fmt.Errorf("clear chunk node vectors: %w", err)
		}
		db.graph.SyncDeletedNodeIDs(ctx, ids) // an index enabled in Go keeps what it is not told
		report.Cleared += len(ids)
	}
	return report, nil
}

// chunkVectorCopiesQuery lists the chunk nodes that carry a vector, and
// whether the chunk's embedding row has one. An encoded vector starts with
// four bytes of length, so one of four bytes is empty; in PostgreSQL the
// embedding column is a pgvector value, which is never empty.
func chunkVectorCopiesQuery(kind sqldialect.Kind) string {
	stored := `length(e.vector) > 4`
	if kind == sqldialect.Postgres {
		stored = `e.vector IS NOT NULL`
	}
	return `SELECT n.id, EXISTS (SELECT 1 FROM embeddings e WHERE e.id = n.id AND ` + stored + `)
		FROM graph_nodes n
		WHERE n.node_type = 'chunk' AND length(n.vector) > 4
		ORDER BY n.id`
}
