package cortexdb

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// The keyword floor's document frequencies, counted through the text indexes.
//
// scanCorpusStats reads every chunk of the searched collection with one LIKE
// per term: on a collection of 270,000 chunks that is most of a
// knowledge_search. The indexes CortexDB keeps over the same rows know the
// answer, so each term is counted there when one of them can:
//
//   - A term of three characters or more, by the trigram index
//     (chunks_fts_cjk). Asked with MATCH, the term is a phrase of consecutive
//     trigrams, which is the term as a substring, and is counted without
//     reading a chunk: on 100,000 chunks, 9 ms for a word in 75,000 of them.
//     Asked with LIKE, SQLite reads the text of every row it finds to check
//     it (140 ms). MATCH ignores the case of every letter and LIKE that of
//     ASCII letters only, so a term with a cased letter outside ASCII
//     ("größe") is asked with LIKE, to count the rows the scan would.
//   - Two CJK characters, by the bigram index (lexical_cjk_index.go).
//
// The rest, a word of one or two letters ("AI"), is scanned for, and so is
// every term when the trigram index does not hold every chunk.

// A term asked with LIKE that more than one chunk in trigramCommonShare (and
// more than trigramCommonFloor) holds is counted by the scan: past a few
// percent of the store, reading the text of each row costs more than it.
const (
	trigramCommonShare = 40
	trigramCommonFloor = 1000
)

// textIndexes names the text indexes over a table's content column.
type textIndexes struct {
	trigram string
	bigram  cjkBigramSpec
}

var (
	chunkTextIndexes  = textIndexes{trigram: "chunks_fts_cjk", bigram: cjkSpecChunks}
	memoryTextIndexes = textIndexes{trigram: "messages_fts_cjk", bigram: cjkSpecMessages}
)

// rowsHolding is a query for the rowids of the rows whose content holds
// pattern, and its argument. ok is false when no index can tell.
func (x textIndexes) rowsHolding(pattern string) (query, arg string, ok bool) {
	switch {
	case isCJKBigram(pattern):
		return `SELECT rowid FROM ` + x.bigram.fts + ` WHERE ` + x.bigram.fts + ` MATCH ?`, `"` + pattern + `"`, true
	case !trigramPattern(pattern):
		return "", "", false
	case matchFoldsLikeLIKE(pattern):
		return `SELECT rowid FROM ` + x.trigram + ` WHERE ` + x.trigram + ` MATCH ?`, `"` + strings.ReplaceAll(pattern, `"`, `""`) + `"`, true
	default:
		return `SELECT rowid FROM ` + x.trigram + ` WHERE content LIKE ?`, "%" + pattern + "%", true
	}
}

// trigramPattern reports whether the trigram index can look a pattern up: it
// has three characters, and no LIKE wildcard, which would need an ESCAPE
// clause that keeps SQLite off the index.
func trigramPattern(p string) bool {
	return utf8.RuneCountInString(p) >= 3 && !strings.ContainsAny(p, "%_\\\x00")
}

// isCJKBigram reports whether the bigram index holds p as one word.
func isCJKBigram(p string) bool {
	n := 0
	for _, r := range p {
		if !isCJKRune(r) || !unicode.IsLetter(r) {
			return false
		}
		n++
	}
	return n == 2
}

// matchFoldsLikeLIKE reports whether MATCH and LIKE treat the case of p's
// letters alike: each is ASCII, or has no case.
func matchFoldsLikeLIKE(p string) bool {
	for _, r := range p {
		if r >= utf8.RuneSelf && unicode.SimpleFold(r) != r {
			return false
		}
	}
	return true
}

// indexCountable parts the patterns an index can count from the rest. Bigrams
// are among the first only once their index is ready, which this sees to.
func (db *DB) indexCountable(ctx context.Context, x textIndexes, patterns []string) (indexed, rest []string) {
	if d := db.Dialect(); d != nil && d.Kind() == sqldialect.Postgres {
		return nil, patterns
	}
	bigramsAsked, bigrams := false, false
	for _, p := range patterns {
		_, _, ok := x.rowsHolding(p)
		if ok && isCJKBigram(p) {
			if !bigramsAsked {
				bigramsAsked, bigrams = true, db.cjkBigramIndexReady(ctx, x.bigram)
			}
			ok = bigrams
		}
		if ok {
			indexed = append(indexed, p)
		} else {
			rest = append(rest, p)
		}
	}
	return indexed, rest
}

// commonLikePattern reports whether a pattern that has to be asked with LIKE
// is too common to be.
func (db *DB) commonLikePattern(ctx context.Context, x textIndexes, patterns []string, rows int64) (bool, error) {
	var asked []string
	for _, p := range patterns {
		if !isCJKBigram(p) && !matchFoldsLikeLIKE(p) {
			asked = append(asked, p)
		}
	}
	if len(asked) == 0 {
		return false, nil
	}
	return db.anyTrigramPatternCommon(ctx, x.trigram, asked, max(rows/trigramCommonShare, trigramCommonFloor))
}

// anyTrigramPatternCommon reports whether a pattern matches limit rows of the
// trigram index or more. Each probe stops at limit, so a common term costs
// no more than limit rows of the index.
func (db *DB) anyTrigramPatternCommon(ctx context.Context, index string, patterns []string, limit int64) (bool, error) {
	columns := make([]string, 0, len(patterns))
	args := make([]any, 0, 2*len(patterns))
	for _, p := range patterns {
		columns = append(columns, `(SELECT count(*) FROM (SELECT rowid FROM `+index+` WHERE content LIKE ? LIMIT ?))`)
		args = append(args, "%"+p+"%", limit)
	}
	counts := make([]int64, len(columns))
	dest := make([]any, len(counts))
	for i := range counts {
		dest[i] = &counts[i]
	}
	if err := db.queryRow(ctx, "SELECT "+strings.Join(columns, ", "), args...).Scan(dest...); err != nil {
		return false, fmt.Errorf("probe term frequencies: %w", err)
	}
	for _, c := range counts {
		if c >= limit {
			return true, nil
		}
	}
	return false, nil
}

// chunkCountInCollection counts the chunks of a collection among the rows an
// index names. It checks each in the collection index, without reading the
// chunk.
func chunkCountInCollection(rowsHolding string) string {
	return `SELECT COUNT(*) FROM (` + rowsHolding + `) f WHERE EXISTS (SELECT 1 FROM embeddings e WHERE e.collection_id = (SELECT id FROM collections WHERE name = ?) AND e.rowid = f.rowid)`
}

// chunkStatsByIndex counts the chunks of collection (every chunk when it is
// empty) and those holding each pattern, through the text indexes. It reports
// false, and counts nothing, when the scan has to count instead: for patterns
// no index can count (see indexCountable), and when the trigram index does not
// hold every chunk, as in a store without it or one whose index was emptied.
func (db *DB) chunkStatsByIndex(ctx context.Context, collection string, patterns []string) (corpusStats, bool, error) {
	if _, rest := db.indexCountable(ctx, chunkTextIndexes, patterns); len(patterns) == 0 || len(rest) > 0 {
		return corpusStats{}, false, nil
	}
	var held, rows int64
	if err := db.queryRow(ctx, `SELECT (SELECT count(*) FROM chunks_fts_cjk_docsize), (SELECT count(*) FROM embeddings)`).Scan(&held, &rows); err != nil || held != rows {
		return corpusStats{}, false, nil
	}
	if common, err := db.commonLikePattern(ctx, chunkTextIndexes, patterns, rows); err != nil || common {
		return corpusStats{}, false, err
	}
	defer observability.Time(ctx, "df-trigram")()

	n := rows
	if collection != "" {
		if err := db.queryRow(ctx, `SELECT COUNT(*) FROM embeddings e JOIN collections c ON c.id = e.collection_id WHERE c.name = ?`, collection).Scan(&n); err != nil {
			return corpusStats{}, false, fmt.Errorf("count term frequencies: %w", err)
		}
	}
	columns := make([]string, 0, len(patterns))
	args := make([]any, 0, 2*len(patterns))
	for _, p := range patterns {
		query, arg, _ := chunkTextIndexes.rowsHolding(p)
		args = append(args, arg)
		if n == rows { // the collection is the whole store
			query = `SELECT COUNT(*) FROM (` + query + `)`
		} else {
			query = chunkCountInCollection(query)
			args = append(args, collection)
		}
		columns = append(columns, "("+query+")")
	}
	df, err := db.countColumns(ctx, patterns, columns, args)
	if err != nil {
		return corpusStats{}, false, err
	}
	return corpusStats{n: int(n), df: df}, true, nil
}

// countColumns runs one count per pattern in one statement.
func (db *DB) countColumns(ctx context.Context, patterns, columns []string, args []any) (map[string]int, error) {
	counts := make([]int64, len(columns))
	dest := make([]any, len(counts))
	for i := range counts {
		dest[i] = &counts[i]
	}
	if err := db.queryRow(ctx, "SELECT "+strings.Join(columns, ", "), args...).Scan(dest...); err != nil {
		return nil, fmt.Errorf("count term frequencies: %w", err)
	}
	df := make(map[string]int, len(patterns))
	for i, p := range patterns {
		df[p] = int(counts[i])
	}
	return df, nil
}

// countByIndexThenScan counts what an index can count there, and scans for the
// rest. A scan for two short words costs a fraction of one for a question.
func (db *DB) countByIndexThenScan(ctx context.Context, x textIndexes, patterns []string, byIndex func([]string) (corpusStats, bool, error), scan func([]string) (corpusStats, error)) (corpusStats, error) {
	indexed, rest := db.indexCountable(ctx, x, patterns)
	if len(indexed) == 0 {
		return scan(patterns)
	}
	stats, ok, err := byIndex(indexed)
	if err != nil {
		return corpusStats{}, err
	}
	if !ok {
		return scan(patterns)
	}
	if len(rest) == 0 {
		return stats, nil
	}
	scanned, err := scan(rest)
	if err != nil {
		return corpusStats{}, err
	}
	for p, n := range stats.df {
		scanned.df[p] = n
	}
	return scanned, nil
}
