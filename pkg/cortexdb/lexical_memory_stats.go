package cortexdb

import (
	"context"
	"database/sql"
	"fmt"
	"sync"

	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// File-versioned document-frequency cache and trigram-indexed DF counter for
// memory buckets (mirrors lexical_rarity_cache.go + lexical_rarity_trigram.go
// for embeddings/chunks).
//
// Without this cache, every lexical memory recall scanned the entire memory
// bucket with `SUM(CASE WHEN content LIKE ...)` even when no message changed.
// Staleness is read from SQLite via MAX(rowid) + a trigger-maintained counter
// on DELETE / UPDATE OF content, session_id so writes from other processes
// invalidate cleanly. On PostgreSQL or read-only SQLite, falls back to the
// existing scan without error.

const (
	memoryStatsVersionTable = "messages_content_version"
	memoryStatsCacheTerms   = 4096
)

var memoryStatsSchema = []string{
	`CREATE TABLE IF NOT EXISTS ` + memoryStatsVersionTable + ` (id INTEGER PRIMARY KEY, version INTEGER NOT NULL)`,
	`INSERT OR IGNORE INTO ` + memoryStatsVersionTable + ` (id, version) VALUES (1, 0)`,
	`CREATE TRIGGER IF NOT EXISTS messages_content_version_ad AFTER DELETE ON messages BEGIN
		UPDATE ` + memoryStatsVersionTable + ` SET version = version + 1 WHERE id = 1;
	END`,
	`CREATE TRIGGER IF NOT EXISTS messages_content_version_au AFTER UPDATE OF content, session_id ON messages BEGIN
		UPDATE ` + memoryStatsVersionTable + ` SET version = version + 1 WHERE id = 1;
	END`,
}

type memoryStatsCache struct {
	mu      sync.Mutex
	ready   bool
	buckets map[string]*cachedMemoryStats
}

type cachedMemoryStats struct {
	version, maxRowID int64
	hasMeta           bool
	n                 int
	avgLen            float64
	df                map[string]int
}

func (db *DB) memoryStatsCacheReady(ctx context.Context) bool {
	c := &db.memoryStats
	c.mu.Lock()
	defer c.mu.Unlock()
	if d := db.Dialect(); !c.ready && (d == nil || d.Kind() != sqldialect.Postgres) {
		c.ready = db.inTx(ctx, func(tx *sql.Tx) error {
			for _, stmt := range memoryStatsSchema {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			return nil
		}) == nil
		c.buckets = map[string]*cachedMemoryStats{}
	}
	return c.ready
}

func (db *DB) cachedMemoryStatsFor(ctx context.Context, bucketID string, patterns []string, count func(missing []string, needMeta bool) (memoryBucketStats, error)) (memoryBucketStats, error) {
	if !db.memoryStatsCacheReady(ctx) {
		return count(patterns, true)
	}
	var version, maxRowID int64
	if err := db.queryRow(ctx, `SELECT (SELECT version FROM `+memoryStatsVersionTable+` WHERE id = 1), (SELECT COALESCE(MAX(rowid), 0) FROM messages WHERE session_id = ?)`, bucketID).Scan(&version, &maxRowID); err != nil {
		return memoryBucketStats{}, fmt.Errorf("memory counts: read version: %w", err)
	}

	c := &db.memoryStats
	c.mu.Lock()
	set := c.buckets[bucketID]
	if set == nil || set.version != version || set.maxRowID != maxRowID || len(set.df) > memoryStatsCacheTerms {
		set = &cachedMemoryStats{version: version, maxRowID: maxRowID, df: map[string]int{}}
		c.buckets[bucketID] = set
	}
	var missing []string
	for _, p := range patterns {
		if _, ok := set.df[p]; !ok {
			missing = append(missing, p)
		}
	}
	haveMeta := set.hasMeta
	knownN, knownAvgLen := set.n, set.avgLen
	if haveMeta && len(missing) == 0 {
		stats := memoryBucketStats{n: knownN, avgLen: knownAvgLen, df: make(map[string]int, len(patterns))}
		for _, p := range patterns {
			stats.df[p] = set.df[p]
		}
		c.mu.Unlock()
		defer observability.Time(ctx, "memory-df-cache")()
		return stats, nil
	}
	c.mu.Unlock()

	counted, err := count(missing, !haveMeta)
	if err != nil {
		return memoryBucketStats{}, err
	}
	if haveMeta {
		counted.n = knownN
		counted.avgLen = knownAvgLen
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.buckets[bucketID] == set {
		if !haveMeta {
			set.hasMeta = true
			set.n = counted.n
			set.avgLen = counted.avgLen
		}
		for _, p := range missing {
			set.df[p] = counted.df[p]
		}
	}
	stats := memoryBucketStats{n: counted.n, avgLen: counted.avgLen, df: make(map[string]int, len(patterns))}
	for _, p := range patterns {
		if v, ok := counted.df[p]; ok {
			stats.df[p] = v
		} else {
			stats.df[p] = set.df[p]
		}
	}
	return stats, nil
}

// memoryStatsByIndex is chunkStatsByIndex for one memory bucket. The bucket's
// size and mean length are measured too when needMeta is set.
func (db *DB) memoryStatsByIndex(ctx context.Context, bucketID string, patterns []string, needMeta bool) (memoryBucketStats, bool, error) {
	if _, rest := db.indexCountable(ctx, memoryTextIndexes, patterns); len(patterns) == 0 || len(rest) > 0 {
		return memoryBucketStats{}, false, nil
	}
	var held, rows int64
	if err := db.queryRow(ctx, `SELECT (SELECT count(*) FROM messages_fts_cjk_docsize), (SELECT count(*) FROM messages)`).Scan(&held, &rows); err != nil || held != rows {
		return memoryBucketStats{}, false, nil
	}
	if common, err := db.commonLikePattern(ctx, memoryTextIndexes, patterns, rows); err != nil || common {
		return memoryBucketStats{}, false, err
	}
	defer observability.Time(ctx, "memory-df-trigram")()

	var n int64
	var avgLen float64
	if needMeta {
		if err := db.queryRow(ctx, `SELECT COUNT(*), COALESCE(AVG(LENGTH(content)), 0) FROM messages WHERE session_id = ?`, bucketID).Scan(&n, &avgLen); err != nil {
			return memoryBucketStats{}, false, fmt.Errorf("measure memories: %w", err)
		}
	}
	columns := make([]string, 0, len(patterns))
	args := make([]any, 0, 2*len(patterns))
	for _, p := range patterns {
		query, arg, _ := memoryTextIndexes.rowsHolding(p)
		columns = append(columns, `(SELECT COUNT(*) FROM messages m WHERE +m.session_id = ? AND m.rowid IN (`+query+`))`)
		args = append(args, bucketID, arg)
	}
	df, err := db.countColumns(ctx, patterns, columns, args)
	if err != nil {
		return memoryBucketStats{}, false, err
	}
	return memoryBucketStats{n: int(n), avgLen: avgLen, df: df}, true, nil
}
