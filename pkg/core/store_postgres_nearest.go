package core

import (
	"context"
	"database/sql"
	"database/sql/driver"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/liliang-cn/cortexdb/v2/internal/pgscan"
)

// beginVectorScan opens the transaction a vector search runs in, with
// pgscan.SettingFor applied: an unfiltered search of up to 1000 rows widens
// the HNSW scan to its limit, a filtered search of up to 1000 rows enables
// hnsw.iterative_scan on pgvector >= 0.8 (or exact scan on older pgvector),
// and any uncapped or >1000 search is ranked exactly. The caller rolls it back
// once its rows are read.
func (s *PostgresStore) beginVectorScan(ctx context.Context, limit int, filtered bool) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, pgscan.SettingFor(limit, filtered, s.iterativeScan)); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// rowScanner abstracts *sql.Rows and pgx.Rows so callers share one scan path.
type rowScanner interface {
	Scan(dest ...any) error
}

// queryVectorRows executes a read-only vector query with the appropriate
// pgscan settings and invokes onRow for each returned row.
//
//   - When !pgscan.NeedsScanTx(limit, filtered) (unfiltered LIMIT <= 40), the
//     query runs directly on s.db in 1 round-trip.
//   - Otherwise, when the pool uses pgx/v5/stdlib, BEGIN READ ONLY +
//     pgscan.SettingFor + SELECT + ROLLBACK are pipelined in a single
//     pgx.Batch (1 network round-trip instead of 4).
//   - Non-pgx drivers fall back to beginVectorScan (*sql.Tx).
//
// Returning false from onRow stops iteration early (e.g. once a Go-side
// post-filter has collected TopK rows).
func (s *PostgresStore) queryVectorRows(
	ctx context.Context,
	limit int,
	filtered bool,
	query string,
	args []any,
	onRow func(rowScanner) (keepGoing bool, err error),
) error {
	if !pgscan.NeedsScanTx(limit, filtered) {
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			cont, err := onRow(rows)
			if err != nil {
				return err
			}
			if !cont {
				return nil
			}
		}
		return rows.Err()
	}

	// Fast path: pipeline BEGIN READ ONLY + SET LOCAL + SELECT + ROLLBACK in
	// one network round-trip over pgx/v5.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	usedPipeline := false
	var pipeErr error
	rawErr := conn.Raw(func(driverConn any) error {
		sc, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return nil
		}
		usedPipeline = true
		pgConn := sc.Conn()

		var batch pgx.Batch
		batch.Queue("BEGIN READ ONLY")
		batch.Queue(pgscan.SettingFor(limit, filtered, s.iterativeScan))
		batch.Queue(query, args...)
		batch.Queue("ROLLBACK")

		br := pgConn.SendBatch(ctx, &batch)
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			pipeErr = err
			return ensureCleanTx(ctx, pgConn)
		}
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			pipeErr = err
			return ensureCleanTx(ctx, pgConn)
		}
		pgRows, err := br.Query()
		if err != nil {
			_ = br.Close()
			pipeErr = err
			return ensureCleanTx(ctx, pgConn)
		}
		for pgRows.Next() {
			cont, err := onRow(pgRows)
			if err != nil {
				pgRows.Close()
				_ = br.Close()
				pipeErr = err
				return ensureCleanTx(ctx, pgConn)
			}
			if !cont {
				break
			}
		}
		if err := pgRows.Err(); err != nil {
			pgRows.Close()
			_ = br.Close()
			pipeErr = err
			return ensureCleanTx(ctx, pgConn)
		}
		pgRows.Close()
		// Consume the pipelined ROLLBACK result.
		_, rbErr := br.Exec()
		closeErr := br.Close()
		if rbErr != nil || closeErr != nil {
			return ensureCleanTx(ctx, pgConn)
		}
		return nil
	})
	if usedPipeline {
		if pipeErr != nil {
			return pipeErr
		}
		return rawErr
	}
	if rawErr != nil {
		return rawErr
	}

	// Fallback for non-pgx sql.DB drivers.
	tx, err := s.beginVectorScan(ctx, limit, filtered)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		cont, err := onRow(rows)
		if err != nil {
			return err
		}
		if !cont {
			return nil
		}
	}
	return rows.Err()
}

// ensureCleanTx ensures a pooled pgx connection is returned in idle state after
// an error mid-batch; if ROLLBACK fails, driver.ErrBadConn instructs
// database/sql to discard the connection rather than reuse it.
func ensureCleanTx(ctx context.Context, pgConn *pgx.Conn) error {
	if pgConn.PgConn().TxStatus() == 'I' {
		return nil
	}
	rbCtx := context.WithoutCancel(ctx)
	if _, err := pgConn.Exec(rbCtx, "ROLLBACK"); err != nil {
		return driver.ErrBadConn
	}
	return nil
}
