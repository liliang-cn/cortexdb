package cortexdb

// What a person or an agent said of earlier hits (recall_feedback) moves the
// same records in later recalls.
//
// A mark is about a record as the answer to a question, so it counts most when
// the question comes back in much the same words, and a little otherwise: a
// memory called noise again and again, whatever was asked, is noise. The move
// is counted in places, not in score, because the lists it applies to are
// ranked by scores of several kinds, and is limited to a few: a mark settles
// what the searches found close, and never hides a record or brings one in.

import (
	"context"
	"log/slog"
	"math"
	"sort"

	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
)

const (
	// markMaxShift is how many places marks can move a hit at the most.
	markMaxShift = 3.0
	// markAnyQuestion is how much of a mark counts for a question that shares
	// no word with the one it was given for. One such mark moves nothing; a
	// record needs three alike to move a place.
	markAnyQuestion = 0.15
)

// markShifts says how many places each record moves for query: up when
// positive. Records nobody marked are left out.
func (db *DB) markShifts(ctx context.Context, kind, query string, ids []string) map[string]float64 {
	if !db.recallLogOn() || len(ids) < 2 {
		return nil
	}
	if err := db.ensureRecallLog(ctx); err != nil {
		return nil // a brain that cannot be written has its order as it is
	}
	placeholders, args := sqlPlaceholders(ids)
	q := `SELECT record_id, verdict, query FROM recall_feedback WHERE kind = ? AND record_id IN (` + placeholders + `)`
	args = append([]any{kind}, args...)
	if scope, confined := callerScopeOf(ctx); confined {
		q += ` AND key_id = ?` // what others asked is not a confined caller's to learn from
		args = append(args, scope.Key)
	}
	rows, err := db.query(ctx, q, args...)
	if err != nil {
		slog.Warn("cortexdb: recall feedback not read", observability.LogArgs(ctx, "err", err)...)
		return nil
	}
	defer func() { _ = rows.Close() }()
	asked := questionWords(query)
	sum := map[string]float64{}
	for rows.Next() {
		var id, verdict, about string
		if err := rows.Scan(&id, &verdict, &about); err != nil {
			return nil
		}
		weight := markAnyQuestion + (1-markAnyQuestion)*sharedWords(asked, questionWords(about))
		switch verdict {
		case RecallVerdictUseful:
			sum[id] += weight
		case RecallVerdictNoise:
			sum[id] -= weight
		}
	}
	if rows.Err() != nil {
		return nil
	}
	for id, s := range sum {
		sum[id] = markMaxShift * math.Tanh(s)
	}
	return sum
}

// questionWords are the words of a question that say what it is about: words
// without the function words, and the character pairs of Chinese, Japanese
// and Korean.
func questionWords(q string) map[string]bool {
	out := map[string]bool{}
	for _, w := range rarityWords(q, math.MaxInt) {
		out[w] = true
	}
	for _, t := range cjkQueryTerms(q).terms {
		out[t] = true
	}
	return out
}

// sharedWords is the share of two questions' words that are in both.
func sharedWords(a, b map[string]bool) float64 {
	both := 0
	for w := range a {
		if b[w] {
			both++
		}
	}
	if all := len(a) + len(b) - both; all > 0 {
		return float64(both) / float64(all)
	}
	return 0
}

// movedByMarks gives the new order of n hits as indexes into the old one, or
// nil when no mark changes it.
func movedByMarks(ids []string, shifts map[string]float64) []int {
	if len(shifts) == 0 {
		return nil
	}
	order := make([]int, len(ids))
	for i := range order {
		order[i] = i
	}
	place := func(i int) float64 { return float64(i) - shifts[ids[i]] }
	sort.SliceStable(order, func(x, y int) bool { return place(order[x]) < place(order[y]) })
	for i, from := range order {
		if i != from {
			return order
		}
	}
	return nil
}

func reordered[T any](list []T, order []int) []T {
	out := make([]T, len(list))
	for i, from := range order {
		out[i] = list[from]
	}
	return out
}

// applyMemoryMarks orders memories by what was said of them before.
func (db *DB) applyMemoryMarks(ctx context.Context, query string, hits []MemorySearchHit) []MemorySearchHit {
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.Memory.ID
	}
	if order := movedByMarks(ids, db.markShifts(ctx, explainMemory, query, ids)); order != nil {
		return reordered(hits, order)
	}
	return hits
}

// applyKnowledgeMarks orders knowledge hits, and their chunks with them, by
// what was said of them before.
func (db *DB) applyKnowledgeMarks(ctx context.Context, query string, resp *KnowledgeSearchResponse) {
	ids := make([]string, len(resp.Results))
	for i, h := range resp.Results {
		ids[i] = h.KnowledgeID
	}
	order := movedByMarks(ids, db.markShifts(ctx, explainKnowledge, query, ids))
	if order == nil {
		return
	}
	resp.Results = reordered(resp.Results, order)
	place := map[string]int{}
	for i, h := range resp.Results {
		if _, ok := place[h.KnowledgeID]; !ok {
			place[h.KnowledgeID] = i
		}
	}
	of := func(c GraphRAGChunkResult) int {
		if i, ok := place[c.DocumentID]; ok {
			return i
		}
		return len(ids)
	}
	sort.SliceStable(resp.Chunks, func(i, j int) bool { return of(resp.Chunks[i]) < of(resp.Chunks[j]) })
}
