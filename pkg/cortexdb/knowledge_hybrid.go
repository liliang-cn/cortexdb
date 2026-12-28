package cortexdb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/liliang-cn/cortexdb/v2/pkg/observability"
)

// hybridRRFK is the reciprocal-rank-fusion constant memory search fuses with,
// and what settles a tie here. 60 is the widely-used
// default from the original RRF paper; larger values flatten the rank weighting.
const hybridRRFK = 60.0

// searchKnowledgeHybrid runs vector and lexical retrieval and fuses their chunk
// rankings by their scores, so exact-keyword hits (BM25) and
// semantic hits (vector) reinforce each other instead of one path silently
// losing the matches the other would have found. If one path errors, the other
// is used alone; only if both fail does it return an error.
func (db *DB) searchKnowledgeHybrid(ctx context.Context, query string, opts GraphRAGQueryOptions, lexReq ToolSearchGraphRAGLexicalRequest) (*GraphRAGQueryResult, error) {
	// Each path hands fusion its ranked candidates whole: a per-document
	// limit or character budget applied per path drops a chunk that is 4th
	// in one list and 5th in the other before fusion could rank it first.
	// The caller's limits apply once, to the fused list, and the window is
	// widened once, after it.
	vecOpts := opts
	vecOpts.PerDocumentLimit = 1 << 30
	vecOpts.MaxContextChars = 1 << 30
	vecOpts.ChunkWindow = 0
	lexReq.PerDocumentLimit = 1 << 30
	lexReq.MaxContextChars = 1 << 30
	lexReq.ChunkWindow = 0

	// Side by side, not one after the other: the vector path waits on the
	// embedder, which may be a model on another machine, and the lexical path
	// needs nothing from it.
	var lres *GraphRAGQueryResult
	var lerr error
	lexicalDone := make(chan struct{})
	go func() {
		defer close(lexicalDone)
		lres, lerr = db.GraphRAGTools().SearchGraphRAGLexical(ctx, lexReq)
	}()
	vres, verr := db.SearchGraphRAG(withKeywordFallback(ctx), query, vecOpts)
	<-lexicalDone
	if verr != nil && lerr != nil {
		return nil, verr
	}
	ex := recallExplainerOf(ctx)

	// A single successful path needs no fusion.
	if verr != nil {
		// Said in the answer, not only the log: the caller gets a keyword
		// answer and must be able to tell it from a semantic one.
		reason := DegradedVectorSearchFailed
		if errors.Is(verr, ErrEmbeddingFailed) {
			reason = DegradedEmbedderUnreachable
		}
		slog.Warn("cortexdb: knowledge semantic search fallback to lexical", observability.LogArgs(ctx, "err", verr)...)
		ex.candidates(explainKnowledge, explainKeyword, chunkCandidates(lres.Chunks, func(c GraphRAGChunkResult) float64 { return c.Score }))
		lres.Degraded = addDegraded(lres.Degraded, reason)
		lres.Decision.EffectiveMode = RetrievalModeLexical
		lres.Decision.Reason = fmt.Sprintf("vector search failed (%v); answered by keyword search only", verr)
		return db.packHybridPath(ctx, lres, opts)
	}
	ex.candidates(explainKnowledge, explainVector, chunkCandidates(vres.Chunks, func(c GraphRAGChunkResult) float64 { return c.Score }))
	if lerr != nil {
		// Marked as the vector search's own, as fusion would have, so the
		// knowledge floor reads their cosine.
		for i := range vres.Chunks {
			vres.Chunks[i].VectorScore, vres.Chunks[i].VectorRank = vres.Chunks[i].Score, i+1
		}
		vres.Degraded = addDegraded(vres.Degraded, DegradedKeywordSearchFailed)
		return db.packHybridPath(ctx, vres, opts)
	}
	ex.candidates(explainKnowledge, explainKeyword, chunkCandidates(lres.Chunks, func(c GraphRAGChunkResult) float64 { return c.Score }))
	base := vres

	var fused []GraphRAGChunkResult
	if isBareKeyword(query) && len(lres.Chunks) > 0 {
		fused = keywordFirstChunks(vres.Chunks, lres.Chunks, opts.TopK)
	} else if phrase := shortPhraseQuery(query); phrase != "" {
		fused = phraseFirstChunks(vres.Chunks, lres.Chunks, phrase, opts.TopK)
	} else {
		fused = fuseHybridChunks(vres.Chunks, lres.Chunks, opts.TopK)
	}
	fused = packGraphRAGContext(fused, opts)
	ex.fused(explainKnowledge, chunkCandidates(fused, func(c GraphRAGChunkResult) float64 { return c.Score }))
	out := &GraphRAGQueryResult{
		Query:    base.Query,
		Plan:     base.Plan,
		Decision: base.Decision,
		Chunks:   fused,
		Entities: orderedUniqueNonEmptyStrings(append(append([]string{}, vres.Entities...), lres.Entities...)),
		Context:  buildGraphRAGContext(fused),
	}
	out.Decision.EffectiveMode = RetrievalModeHybrid
	out.Decision.Reason = "auto used hybrid retrieval (vector + lexical, fused by score) because an embedder is available"
	// Widened here too, because an option that works on one retrieval path and
	// is quietly ignored on another is worse than not having it: the caller
	// sets ChunkWindow, reads a fragment back, and has no way to tell whether
	// the window was too small or was never applied.
	if err := db.widenGraphRAGContext(ctx, out, opts); err != nil {
		return nil, err
	}
	return out, nil
}

// packHybridPath applies the caller's limits and window to the one path that
// answered, which reached here unpacked like both do before fusion.
func (db *DB) packHybridPath(ctx context.Context, res *GraphRAGQueryResult, opts GraphRAGQueryOptions) (*GraphRAGQueryResult, error) {
	res.Chunks = packGraphRAGContext(res.Chunks, opts)
	res.Context = buildGraphRAGContext(res.Chunks)
	if err := db.widenGraphRAGContext(ctx, res, opts); err != nil {
		return nil, err
	}
	return res, nil
}

// keywordShare is the keyword search's say in the fused ranking, the vector
// search having the rest, and keywordPresence the part of it that a chunk gets
// for being in the keyword list at all, its place there deciding the rest.
//
// Measured with both built-in models on LoCoMo (1,536 questions about
// conversations) and with the multilingual one on MIRACL's Chinese set (200).
// Fusing by rank with equal shares, as this did, put a right passage first for
// 33.2%, 30.9% and 30.5% of the questions, and this for 34.0%, 33.4% and
// 43.0%, with recall@5 up 1.7, 1.8 and 13.1 points. A larger share helps the
// first two a little further and costs the Chinese set, where words are the
// weak half.
const (
	keywordShare    = 0.35
	keywordPresence = 0.3
	// vectorMinSpread floors the denominator when stretching cosine scores so a
	// tightly clustered 2-hit vector list (e.g. 0.90 vs 0.89) does not collapse
	// its #2 hit to 0.0 below a weak bottom lexical hit, while a wide gap
	// (hi - lo >= vectorMinSpread) still stretches across the full [0, 1] range.
	//
	// Recall@10 on LoCoMo (1,536 questions) with the multilingual and English
	// models: 63.3% and 64.7% at 0.03, 62.2% and 64.0% at 0.05, 60.5% and 59.9%
	// at 0.25, which puts a right passage first 1 to 2 points more often.
	vectorMinSpread = 0.03
)

// fuseHybridChunks merges the two ranked lists by score. Each list's scores
// are stretched over 0 to 1, since a cosine and a keyword score, and the
// cosines of two models, are on scales of their own, and a chunk gets its
// share of each list it is in. So a chunk far ahead in one list stays ahead,
// which its rank alone cannot say: by rank, one that both searches found near
// the end of their lists used to pass the one the vector search was sure of.
//
// The fused value replaces Chunk.Score; what each retriever thought is kept
// beside it as VectorScore/VectorRank and LexicalScore/LexicalRank, because
// the fused value is the right thing to order by and the wrong thing to read.
// Returns at most topK chunks (0 = all).
func fuseHybridChunks(vector, lexical []GraphRAGChunkResult, topK int) []GraphRAGChunkResult {
	type agg struct {
		chunk GraphRAGChunkResult
		score float64
		rrf   float64 // settles a tie: the last of a list has 0 from it
	}
	byID := make(map[string]*agg)
	order := make([]*agg, 0, len(vector)+len(lexical))
	take := func(c GraphRAGChunkResult, share, rank float64) *agg {
		a, ok := byID[c.ID]
		if !ok {
			a = &agg{chunk: c}
			byID[c.ID] = a
			order = append(order, a)
		}
		a.score += share
		a.rrf += 1.0 / (hybridRRFK + rank)
		return a
	}
	stretched := stretchScores(vector, vectorMinSpread)
	for i, c := range vector {
		a := take(c, (1-keywordShare)*stretched[i], float64(i+1))
		a.chunk.VectorScore, a.chunk.VectorRank = c.Score, i+1
	}
	stretched = stretchScores(lexical, 0)
	for i, c := range lexical {
		a := take(c, keywordShare*(keywordPresence+(1-keywordPresence)*stretched[i]), float64(i+1))
		a.chunk.LexicalScore, a.chunk.LexicalRank = c.Score, i+1
	}
	sort.SliceStable(order, func(i, j int) bool {
		if order[i].score != order[j].score {
			return order[i].score > order[j].score
		}
		return order[i].rrf > order[j].rrf
	})
	if topK > 0 && len(order) > topK {
		order = order[:topK]
	}
	out := make([]GraphRAGChunkResult, 0, len(order))
	for _, a := range order {
		a.chunk.Score = a.score
		out = append(out, a.chunk)
	}
	return out
}

func isFiniteScore(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// stretchScores maps a list's finite scores onto [0, 1]. Non-finite scores
// (NaN or ±Inf) are excluded from the range and mapped to 0 so sorting never
// sees NaN. When minSpread > 0, the range denominator is floored at minSpread
// so close scores keep values near 1 instead of collapsing the lowest to 0.
func stretchScores(chunks []GraphRAGChunkResult, minSpread float64) []float64 {
	out := make([]float64, len(chunks))
	if len(chunks) == 0 {
		return out
	}
	var lo, hi float64
	haveFinite := false
	for _, c := range chunks {
		if !isFiniteScore(c.Score) {
			continue
		}
		if !haveFinite {
			lo, hi, haveFinite = c.Score, c.Score, true
			continue
		}
		lo, hi = min(lo, c.Score), max(hi, c.Score)
	}
	if !haveFinite {
		return out
	}
	span := hi - lo
	if !isFiniteScore(span) {
		halfSpan := hi/2 - lo/2
		for i, c := range chunks {
			if !isFiniteScore(c.Score) {
				continue
			}
			out[i] = min(max((c.Score/2-lo/2)/halfSpan, 0), 1)
		}
		return out
	}
	if minSpread > span {
		span = minSpread
	}
	for i, c := range chunks {
		if !isFiniteScore(c.Score) {
			continue
		}
		if span > 0 {
			out[i] = min(max(1-(hi-c.Score)/span, 0), 1)
		} else {
			out[i] = 1
		}
	}
	return out
}

// maxShortPhraseWords is the longest run of terms read as a name rather than
// a question: "Vinh Nguyen", "EU AI Act".
const maxShortPhraseWords = 3

// shortPhraseQuery reports a query of two or three bare terms (a person's
// name, a product and its version), or of one to three bare terms in double
// quotes, and gives it as foldWords writes it. It is "" for any other query.
//
// A name embeds little better than one bare keyword does. "vinh" answered
// with five passages naming Vinh Nguyen; "vinh nguyen" was fused by score and
// answered with passages holding neither word.
func shortPhraseQuery(query string) string {
	query = strings.TrimSpace(query)
	least := 2
	if len(query) >= 2 && query[0] == '"' && query[len(query)-1] == '"' {
		query, least = query[1:len(query)-1], 1
	}
	fields := strings.Fields(query)
	if len(fields) < least || len(fields) > maxShortPhraseWords {
		return ""
	}
	terms := make([]string, 0, len(fields))
	for _, field := range fields {
		term := foldWords(field)
		if !isBareKeyword(field) || term == "" {
			return ""
		}
		terms = append(terms, term)
	}
	return strings.Join(terms, " ")
}

// foldWords writes text as its words, lowercased and without accents, one
// space apart: "Müller, H.-P." is "muller h p". A word is a run of letters
// and digits, as it is for the word index.
func foldWords(text string) string {
	words := strings.FieldsFunc(foldAccents(strings.ToLower(text)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return strings.Join(words, " ")
}

// holdsPhrase reports whether content holds phrase, as foldWords writes it:
// its words next to each other, in that order, as whole words. "ai act" is
// not in "said actors" nor in "OpenAI Act", and "vinh nguyen" is not in
// "Nguyen Van Vinh". Punctuation and line breaks between two words do not
// part them, so a name wrapped over a line is held.
func holdsPhrase(content, phrase string) bool {
	return strings.Contains(" "+foldWords(content)+" ", " "+phrase+" ")
}

// phraseFirstChunks answers a short phrase (see shortPhraseQuery) with the
// chunks that hold it, whichever search found them, then with the rest. Both
// groups keep the order of the fusion by score, so among the chunks that hold
// the phrase the vector search still has its say: of two chunks that name a
// topic, the one about it stays ahead of the one that mentions it. A chunk
// that holds the words apart is not moved: "late filing fines" is a topic,
// and the words of a topic are in many chunks that are not about it. When no
// chunk holds the phrase the fusion stands as it is, scores included.
func phraseFirstChunks(vector, lexical []GraphRAGChunkResult, phrase string, topK int) []GraphRAGChunkResult {
	fused := fuseHybridChunks(vector, lexical, 0)
	first := make([]GraphRAGChunkResult, 0, len(fused))
	rest := make([]GraphRAGChunkResult, 0, len(fused))
	for _, c := range fused {
		if holdsPhrase(c.Content, phrase) {
			first = append(first, c)
		} else {
			rest = append(rest, c)
		}
	}
	held := len(first) > 0
	fused = append(first, rest...)
	if topK > 0 && len(fused) > topK {
		fused = fused[:topK]
	}
	if !held {
		return fused
	}
	// As in keywordFirstChunks: the score follows the place given here.
	for i := range fused {
		fused[i].Score = 1.0 / (hybridRRFK + float64(i+1))
	}
	return fused
}

// keywordFirstChunks answers a bare keyword (see isBareKeyword) with the
// chunks that contain it, in keyword order, and fills the rest from the
// vector list. A one-word query embeds near whatever is thinnest: asking "HA"
// put a chunk holding only ")" first.
func keywordFirstChunks(vector, lexical []GraphRAGChunkResult, topK int) []GraphRAGChunkResult {
	fused := fuseHybridChunks(vector, lexical, 0)
	sort.SliceStable(fused, func(i, j int) bool {
		a, b := fused[i].LexicalRank > 0, fused[j].LexicalRank > 0
		if a != b {
			return a
		}
		if a {
			return fused[i].LexicalRank < fused[j].LexicalRank
		}
		return false
	})
	if topK > 0 && len(fused) > topK {
		fused = fused[:topK]
	}
	// The score is the reciprocal rank of the place given here, so whatever
	// sorts by score afterwards keeps this order.
	for i := range fused {
		fused[i].Score = 1.0 / (hybridRRFK + float64(i+1))
	}
	return fused
}

type keywordFallbackKey struct{}

// withKeywordFallback marks a search whose caller runs a keyword search
// beside it, so its query embedding may give up early (see SearchGraphRAG).
func withKeywordFallback(ctx context.Context) context.Context {
	return context.WithValue(ctx, keywordFallbackKey{}, true)
}

func keywordFallback(ctx context.Context) bool {
	v, _ := ctx.Value(keywordFallbackKey{}).(bool)
	return v
}
