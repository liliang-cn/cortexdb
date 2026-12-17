package cortexdb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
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

// memoryStatsByTrigrams counts term document frequencies for a memory bucket
// through messages_fts_cjk when every pattern qualifies and none is overly
// common, avoiding a full bucket scan.
func (db *DB) memoryStatsByTrigrams(ctx context.Context, bucketID string, patterns []string) (memoryBucketStats, bool, error) {
	return db.memoryStatsByTrigramsWithMeta(ctx, bucketID, patterns, true)
}

func (db *DB) memoryStatsByTrigramsWithMeta(ctx context.Context, bucketID string, patterns []string, needMeta bool) (memoryBucketStats, bool, error) {
	if d := db.Dialect(); (d != nil && d.Kind() == sqldialect.Postgres) || !trigramCountable(patterns) {
		return memoryBucketStats{}, false, nil
	}
	var held, rows int64
	if err := db.queryRow(ctx, `SELECT (SELECT count(*) FROM messages_fts_cjk_docsize), (SELECT count(*) FROM messages)`).Scan(&held, &rows); err != nil || held != rows {
		return memoryBucketStats{}, false, nil
	}
	limit := max(rows/trigramCommonShare, trigramCommonFloor)
	probeCols := make([]string, 0, len(patterns))
	probeArgs := make([]any, 0, 2*len(patterns))
	for _, p := range patterns {
		probeCols = append(probeCols, `(SELECT count(*) FROM (SELECT rowid FROM messages_fts_cjk WHERE content LIKE ? LIMIT ?))`)
		probeArgs = append(probeArgs, "%"+p+"%", limit)
	}
	probeCounts := make([]int64, len(probeCols))
	probeDest := make([]any, len(probeCounts))
	for i := range probeCounts {
		probeDest[i] = &probeCounts[i]
	}
	if err := db.queryRow(ctx, "SELECT "+strings.Join(probeCols, ", "), probeArgs...).Scan(probeDest...); err != nil {
		return memoryBucketStats{}, false, fmt.Errorf("probe memory term frequencies: %w", err)
	}
	for _, c := range probeCounts {
		if c >= limit {
			return memoryBucketStats{}, false, nil
		}
	}

	defer observability.Time(ctx, "memory-df-trigram")()

	var columns []string
	var args []any
	var n int64
	var avgLen float64
	counts := make([]int64, len(patterns))
	dest := make([]any, 0, len(patterns)+2)
	if needMeta {
		columns = append(columns,
			`(SELECT COUNT(*) FROM messages WHERE session_id = ?)`,
			`(SELECT COALESCE(AVG(LENGTH(content)), 0) FROM messages WHERE session_id = ?)`,
		)
		args = append(args, bucketID, bucketID)
		dest = append(dest, &n, &avgLen)
	}
	for i, p := range patterns {
		columns = append(columns, `(SELECT COUNT(*) FROM messages m WHERE m.session_id = ? AND m.rowid IN (SELECT rowid FROM messages_fts_cjk WHERE content LIKE ?))`)
		args = append(args, bucketID, "%"+p+"%")
		dest = append(dest, &counts[i])
	}
	if err := db.queryRow(ctx, "SELECT "+strings.Join(columns, ", "), args...).Scan(dest...); err != nil {
		return memoryBucketStats{}, false, fmt.Errorf("count memory term frequencies: %w", err)
	}
	stats := memoryBucketStats{n: int(n), avgLen: avgLen, df: make(map[string]int, len(patterns))}
	for i, p := range patterns {
		stats.df[p] = int(counts[i])
	}
	return stats, true, nil
}
