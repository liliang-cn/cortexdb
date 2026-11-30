package core

import (
	"encoding/json"
	"strings"
)

// SQLiteScopedFTSRanking uses the existing FTS5 index for both candidate matching
// and phrase occurrences. FTS5's built-in bm25() always uses whole-index
// statistics, even under a WHERE clause. Compute BM25 on the admitted rows,
// normalizing by character length (the unit used by the CJK ranker).
// highlight inserts two bytes per matched span. Subtracting the original byte
// length also works when the source contains the marker, or non-ASCII text.
func SQLiteScopedFTSRanking(ids, query, match string) (string, []any) {
	var terms []string
	for _, term := range indexableTerms(query) {
		// Uppercase operators in an FTS expression connect its phrases.
		if term == "OR" || term == "AND" || term == "NOT" {
			continue
		}
		terms = append(terms, `"`+term+`"`)
	}
	encoded, _ := json.Marshal(terms)
	sql := `WITH corpus AS MATERIALIZED (
     SELECT e.rowid AS rid, length(e.content) AS size FROM embeddings e
     JOIN json_each(?) eligible ON e.id=eligible.value
 ), stats AS (SELECT COUNT(*) AS n, AVG(size) AS avgsize FROM corpus),
 occurrences AS MATERIALIZED (
     SELECT f.rowid AS rid, t.key AS term,
       (length(CAST(highlight(FTS, 0, '+', '+') AS BLOB)) - length(CAST(f.content AS BLOB))) / 2 AS tf
     FROM json_each(?) t CROSS JOIN FTS(t.value) f JOIN corpus c ON c.rid=f.rowid
 ), freq AS (SELECT term, COUNT(*) AS df FROM occurrences GROUP BY term),
 matched AS MATERIALIZED (SELECT f.rowid AS rid FROM FTS(?) f JOIN corpus c ON c.rid=f.rowid)
 SELECT c.rid, -COALESCE(SUM(MAX(0.000001, ln((stats.n-freq.df+0.5)/(freq.df+0.5))) *
     o.tf*2.2/(o.tf+1.2*(0.25+0.75*c.size/MAX(1.0,stats.avgsize)))),0) AS score
 FROM matched m JOIN corpus c USING(rid) CROSS JOIN stats
 LEFT JOIN occurrences o USING(rid) LEFT JOIN freq USING(term)
 GROUP BY c.rid ORDER BY score,c.rid LIMIT ?`
	return strings.ReplaceAll(sql, "FTS", CJKAwareIndex("chunks_fts", query)), []any{ids, string(encoded), match}
}
