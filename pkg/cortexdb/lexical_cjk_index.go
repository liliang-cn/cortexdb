package cortexdb

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// Contentless FTS5 CJK 2-gram inverted indexes for messages and chunks.
//
// SQLite's trigram tokenizer cannot index 2-character CJK words, so CJK
// lexical queries previously fell back to up to 32 `content LIKE '%xx%'`
// clauses over the whole table. These companion FTS5 tables store space-
// separated CJK bigrams per row (using default unicode61), maintained via
// lightweight pending tables + triggers on SQLite (same file-visible pattern
// as graph_node_folds in graph_node_names.go). Rows without CJK runs occupy
// no space in the FTS5 index. PostgreSQL and read-only SQLite stores fall
// back to the existing LIKE scan cleanly.

const (
	cjkBigramStateTable = "cjk_bi_index_state"
	cjkBigramBatch      = 1000
)

type cjkBigramSpec struct {
	name    string
	source  string
	pending string
	fts     string
	trigAI  string
	trigAU  string
	trigAD  string
}

var (
	cjkSpecMessages = cjkBigramSpec{
		name:    "messages",
		source:  "messages",
		pending: "messages_cjk_bi_pending",
		fts:     "messages_cjk_bi_fts",
		trigAI:  "messages_cjk_bi_ai",
		trigAU:  "messages_cjk_bi_au",
		trigAD:  "messages_cjk_bi_ad",
	}
	cjkSpecChunks = cjkBigramSpec{
		name:    "chunks",
		source:  "embeddings",
		pending: "chunks_cjk_bi_pending",
		fts:     "chunks_cjk_bi_fts",
		trigAI:  "chunks_cjk_bi_ai",
		trigAU:  "chunks_cjk_bi_au",
		trigAD:  "chunks_cjk_bi_ad",
	}
)

// ftsPendingGate decouples lock-free steady-state probes from init/drain locking
// so concurrent readers never serialize once the index is initialized and clean.
type ftsPendingGate struct {
	ready atomic.Bool
	mu    sync.Mutex
}

type cjkBigramRuntime struct {
	messages ftsPendingGate
	chunks   ftsPendingGate
	docTitle ftsPendingGate
}

func (db *DB) ensureFTSPendingReady(ctx context.Context, gate *ftsPendingGate, pendingTable string, initFn func(context.Context) error, drainFn func(context.Context) (int, error), batchSize int) bool {
	if !gate.ready.Load() {
		gate.mu.Lock()
		if !gate.ready.Load() {
			if err := initFn(ctx); err != nil {
				gate.mu.Unlock()
				return false
			}
			gate.ready.Store(true)
		}
		gate.mu.Unlock()
	}

	// Lock-free fast read-only probe: avoid taking the drain mutex or opening
	// a write transaction on steady-state reads.
	var probe int64
	err := db.queryRow(ctx, `SELECT rid FROM `+pendingTable+` LIMIT 1`).Scan(&probe)
	if err == sql.ErrNoRows {
		return true
	}
	if err != nil {
		return false
	}

	gate.mu.Lock()
	defer gate.mu.Unlock()
	// Re-probe under lock in case another goroutine finished draining.
	err = db.queryRow(ctx, `SELECT rid FROM `+pendingTable+` LIMIT 1`).Scan(&probe)
	if err == sql.ErrNoRows {
		return true
	}
	if err != nil {
		return false
	}

	for {
		n, err := drainFn(ctx)
		if err != nil {
			return false
		}
		if n < batchSize {
			return true
		}
	}
}

func (db *DB) cjkBigramIndexReady(ctx context.Context, spec cjkBigramSpec) bool {
	if d := db.Dialect(); d != nil && d.Kind() == sqldialect.Postgres {
		return false
	}
	gate := &db.cjkBigrams.chunks
	if spec.name == "messages" {
		gate = &db.cjkBigrams.messages
	}
	return db.ensureFTSPendingReady(
		ctx,
		gate,
		spec.pending,
		func(ctx context.Context) error { return db.initCJKBigramIndex(ctx, spec) },
		func(ctx context.Context) (int, error) { return db.drainCJKBigramPending(ctx, spec) },
		cjkBigramBatch,
	)
}

func deletePendingRIDsTx(ctx context.Context, tx *sql.Tx, pendingTable string, rids []int64) error {
	if len(rids) == 0 {
		return nil
	}
	const chunkSize = 900
	for start := 0; start < len(rids); start += chunkSize {
		end := min(start+chunkSize, len(rids))
		batch := rids[start:end]
		placeholders := strings.TrimRight(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, len(batch))
		for i, rid := range batch {
			args[i] = rid
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+pendingTable+` WHERE rid IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) initCJKBigramIndex(ctx context.Context, spec cjkBigramSpec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS ` + cjkBigramStateTable + ` (name TEXT PRIMARY KEY, seeded INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS ` + spec.pending + ` (rid INTEGER PRIMARY KEY)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS ` + spec.fts + ` USING fts5(bigrams, content='', contentless_delete=1)`,
		`CREATE TRIGGER IF NOT EXISTS ` + spec.trigAI + ` AFTER INSERT ON ` + spec.source + ` BEGIN
			INSERT INTO ` + spec.pending + `(rid) VALUES (new.rowid) ON CONFLICT(rid) DO NOTHING;
		END`,
		`CREATE TRIGGER IF NOT EXISTS ` + spec.trigAU + ` AFTER UPDATE OF content ON ` + spec.source + `
			WHEN old.content IS NOT new.content BEGIN
			INSERT INTO ` + spec.pending + `(rid) VALUES (new.rowid) ON CONFLICT(rid) DO NOTHING;
		END`,
		`CREATE TRIGGER IF NOT EXISTS ` + spec.trigAD + ` AFTER DELETE ON ` + spec.source + ` BEGIN
			DELETE FROM ` + spec.fts + ` WHERE rowid = old.rowid;
			DELETE FROM ` + spec.pending + ` WHERE rid = old.rowid;
		END`,
	}
	return db.inTx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		var seeded int
		err := tx.QueryRowContext(ctx, `SELECT seeded FROM `+cjkBigramStateTable+` WHERE name = ?`, spec.name).Scan(&seeded)
		if err == sql.ErrNoRows || seeded == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO `+spec.pending+`(rid) SELECT rowid FROM `+spec.source); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO `+cjkBigramStateTable+`(name, seeded) VALUES (?, 1)`, spec.name); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		return nil
	})
}

func (db *DB) drainCJKBigramPending(ctx context.Context, spec cjkBigramSpec) (int, error) {
	type pendingRow struct {
		rid     int64
		content string
	}
	var count int
	err := db.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT p.rid, COALESCE(s.content, '') FROM `+spec.pending+` p LEFT JOIN `+spec.source+` s ON s.rowid = p.rid LIMIT ?`,
			cjkBigramBatch)
		if err != nil {
			return err
		}
		batch := make([]pendingRow, 0, 64)
		for rows.Next() {
			var r pendingRow
			if err := rows.Scan(&r.rid, &r.content); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		count = len(batch)
		if count == 0 {
			return nil
		}
		delStmt, err := tx.PrepareContext(ctx, `DELETE FROM `+spec.fts+` WHERE rowid = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = delStmt.Close() }()
		insStmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.fts+`(rowid, bigrams) VALUES (?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = insStmt.Close() }()

		rids := make([]int64, len(batch))
		for i, r := range batch {
			rids[i] = r.rid
			if _, err := delStmt.ExecContext(ctx, r.rid); err != nil {
				return err
			}
			if bg := cjkContentBigrams(r.content); bg != "" {
				if _, err := insStmt.ExecContext(ctx, r.rid, bg); err != nil {
					return err
				}
			}
		}
		return deletePendingRIDsTx(ctx, tx, spec.pending, rids)
	})
	return count, err
}

// cjkContentBigrams extracts every unique overlapping 2-character CJK bigram
// from content as a space-separated string suitable for FTS5 unicode61.
// Returns "" when content has no contiguous CJK run of length >= 2.
func cjkContentBigrams(content string) string {
	var run []rune
	var b strings.Builder
	var seen map[string]struct{}

	flush := func() {
		if len(run) >= 2 {
			if seen == nil {
				seen = make(map[string]struct{}, 32)
			}
			for i := 0; i+1 < len(run); i++ {
				bg := string(run[i : i+2])
				if _, ok := seen[bg]; ok {
					continue
				}
				seen[bg] = struct{}{}
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(bg)
			}
		}
		run = run[:0]
	}

	for _, r := range content {
		if isCJKRune(r) {
			run = append(run, r)
		} else {
			flush()
		}
	}
	flush()
	return b.String()
}

// cjkFTSMatchQuery builds an FTS5 OR query over 2-character CJK bigrams.
func cjkFTSMatchQuery(terms []string) string {
	parts := make([]string, 0, len(terms))
	for _, t := range terms {
		if t == "" {
			continue
		}
		parts = append(parts, `"`+strings.ReplaceAll(t, `"`, `""`)+`"`)
	}
	return strings.Join(parts, " OR ")
}
