// Package pgscan chooses how far a PostgreSQL vector search may lean on a
// pgvector HNSW index, for pkg/core and pkg/graph alike.
package pgscan

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// MaxEfSearch is the largest hnsw.ef_search pgvector accepts.
const MaxEfSearch = 1000

// DefaultEfSearch is pgvector's built-in default hnsw.ef_search.
const DefaultEfSearch = 40

// QueryRower is the subset of *sql.DB / *sql.Tx needed to query pg_extension.
type QueryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ExtensionVersion returns the installed version string of the pgvector
// extension (e.g. "0.8.6"), or "" if it cannot be read.
func ExtensionVersion(ctx context.Context, q QueryRower) string {
	var v string
	if err := q.QueryRowContext(ctx, `SELECT extversion FROM pg_extension WHERE extname = 'vector'`).Scan(&v); err != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

// parseMajorMinor extracts major and minor integers from a version like
// "0.8.6" or "0.8.0-rc1".
func parseMajorMinor(version string) (major, minor int, ok bool) {
	parts := strings.Split(strings.TrimSpace(version), ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minPart := parts[1]
	if i := strings.IndexAny(minPart, "-+"); i >= 0 {
		minPart = minPart[:i]
	}
	min, err := strconv.Atoi(minPart)
	if err != nil {
		return 0, 0, false
	}
	return maj, min, true
}

// SupportsIterativeScan reports whether the installed pgvector extension
// supports hnsw.iterative_scan (introduced in pgvector 0.8.0).
func SupportsIterativeScan(version string) bool {
	maj, min, ok := parseMajorMinor(version)
	return ok && (maj > 0 || min >= 8)
}

// SupportsHalfvec reports whether the installed pgvector extension supports
// the halfvec type and HNSW halfvec_cosine_ops (introduced in pgvector 0.7.0).
func SupportsHalfvec(version string) bool {
	maj, min, ok := parseMajorMinor(version)
	return ok && (maj > 0 || min >= 7)
}

// NeedsScanTx reports whether a vector search needs a dedicated transaction to
// adjust session-local planner / HNSW settings.
//
// An unfiltered search whose LIMIT is within pgvector's default hnsw.ef_search
// (40) already satisfies ef_search >= limit (and preserves any wider operator
// setting), so skipping the BEGIN / set_config / ROLLBACK wrapper avoids three
// extra round-trips on the most common TopK<=40 path.
func NeedsScanTx(limit int, filtered bool) bool {
	return filtered || limit <= 0 || limit > DefaultEfSearch
}

// Setting is the conservative statement (pgvector < 0.8) a vector search runs,
// in its own transaction, before a query ordered by distance.
func Setting(limit int, filtered bool) string {
	return SettingFor(limit, filtered, false)
}

// SettingFor returns the transaction-local SQL statement to configure HNSW
// scanning for a query with the given limit (0 for uncapped) and filter flag.
//
//   - Uncapped searches (limit <= 0) or limits beyond MaxEfSearch (1000) force
//     an exact scan via `SET LOCAL enable_indexscan = off`.
//   - Filtered searches with 0 < limit <= MaxEfSearch:
//     - On pgvector >= 0.8 (iterativeScan == true): enable
//       `hnsw.iterative_scan = strict_order` alongside `hnsw.ef_search` in a
//       single round-trip so pgvector keeps scanning past ef_search until
//       `limit` matching rows are found (while leaving B-tree / GIN index
//       scans enabled for highly selective filters).
//     - On older pgvector (iterativeScan == false): fall back to
//       `SET LOCAL enable_indexscan = off` so post-filtering cannot truncate
//       results.
//   - Unfiltered searches with 0 < limit <= MaxEfSearch widen `hnsw.ef_search`
//     to at least `max(limit, 40)` while preserving any wider operator setting.
func SettingFor(limit int, filtered bool, iterativeScan bool) string {
	if limit <= 0 || limit > MaxEfSearch {
		return "SET LOCAL enable_indexscan = off"
	}
	efExpr := fmt.Sprintf(
		"set_config('hnsw.ef_search', GREATEST(COALESCE(NULLIF(current_setting('hnsw.ef_search', true), ''), '40')::int, %d)::text, true)",
		max(limit, DefaultEfSearch))
	if filtered {
		if !iterativeScan {
			return "SET LOCAL enable_indexscan = off"
		}
		return "SELECT " + efExpr + ", set_config('hnsw.iterative_scan', 'strict_order', true)"
	}
	return "SELECT " + efExpr
}
