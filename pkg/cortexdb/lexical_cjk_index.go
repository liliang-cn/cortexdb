package cortexdb

import (
	"context"
	"database/sql"
	"strings"
	"sync"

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

type cjkBigramRuntime struct {
	mu            sync.Mutex
	msgReady      bool
	chunksReady   bool
	docTitleReady bool
}

func (db *DB) cjkBigramIndexReady(ctx context.Context, spec cjkBigramSpec) bool {
	if d := db.Dialect(); d != nil && d.Kind() == sqldialect.Postgres {
		return false
	}
	rt := &db.cjkBigrams
	rt.mu.Lock()
	defer rt.mu.Unlock()

	isReady := (spec.name == "messages" && rt.msgReady) || (spec.name == "chunks" && rt.chunksReady)
	if !isReady {
		if err := db.initCJKBigramIndex(ctx, spec); err != nil {
			return false
		}
		if spec.name == "messages" {
			rt.msgReady = true
		} else {
			rt.chunksReady = true
		}
	}

	// Fast read-only probe: avoid opening a write transaction on steady-state reads.
	var probe int64
	err := db.queryRow(ctx, `SELECT rid FROM `+spec.pending+` LIMIT 1`).Scan(&probe)
	if err == sql.ErrNoRows {
		return true
	}
	if err != nil {
		return false
	}

	for {
		n, err := db.drainCJKBigramPending(ctx, spec)
		if err != nil {
			return false
		}
		if n < cjkBigramBatch {
			return true
		}
	}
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
		for _, r := range batch {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+spec.fts+` WHERE rowid = ?`, r.rid); err != nil {
				return err
			}
			if bg := cjkContentBigrams(r.content); bg != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO `+spec.fts+`(rowid, bigrams) VALUES (?, ?)`, r.rid, bg); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+spec.pending+` WHERE rid = ?`, r.rid); err != nil {
				return err
			}
		}
		return nil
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
