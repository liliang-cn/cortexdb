package core

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

const (
	// upsertRowsMax and upsertRowsMaxBytes bound one multi-row chunk write.
	upsertRowsMax      = 200
	upsertRowsMaxBytes = 4 << 20

	upsertEmbeddingRow = "(?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)"
)

// embeddingRow is the bound values of one chunk, in upsertEmbeddingSQL's order.
type embeddingRow struct {
	args  [7]any
	bytes int
}

// upsertEmbeddingRows writes rows with as few statements as it can.
//
// SQLite flushes a full-text index at every statement of a transaction, since
// the insert triggers give each one a savepoint: a document written one chunk
// per statement left one index segment per chunk in both chunks_fts and
// chunks_fts_cjk, and merging those cost more than the rest of the write. Many
// rows in one statement leave one segment.
//
// The rows are applied in order, so an id given twice ends as its last row, as
// with one statement each. A statement that fails is undone whole and its rows
// are written singly, which names the row at fault: the error is of the form
// "failed to insert embedding at index %d".
func upsertEmbeddingRows(ctx context.Context, tx *sql.Tx, rows []embeddingRow) error {
	for start := 0; start < len(rows); {
		end, size := start, 0
		for end < len(rows) && end-start < upsertRowsMax && (end == start || size+rows[end].bytes <= upsertRowsMaxBytes) {
			size += rows[end].bytes
			end++
		}
		if err := upsertEmbeddingStatement(ctx, tx, rows[start:end]); err != nil {
			for i := start; i < end; i++ {
				if err := upsertEmbeddingStatement(ctx, tx, rows[i:i+1]); err != nil {
					return fmt.Errorf("failed to insert embedding at index %d: %w", i, err)
				}
			}
		}
		start = end
	}
	return nil
}

func upsertEmbeddingStatement(ctx context.Context, tx *sql.Tx, rows []embeddingRow) error {
	query := upsertEmbeddingSQL
	if len(rows) > 1 {
		query = strings.Replace(query, upsertEmbeddingRow, upsertEmbeddingRow+strings.Repeat(", "+upsertEmbeddingRow, len(rows)-1), 1)
	}
	args := make([]any, 0, len(rows)*len(embeddingRow{}.args))
	for i := range rows {
		args = append(args, rows[i].args[:]...)
	}
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}
