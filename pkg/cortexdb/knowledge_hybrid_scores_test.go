package cortexdb

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A fused result must say what each retriever thought, not only where the
// fusion put it.
//
// Reciprocal rank fusion at k=60 scores the top three results 1/61, 1/62 and
// 1/63 — a band five ten-thousandths wide that rounds to one number whatever
// the corpus and whatever either retriever's confidence was. The fused score
// is the right thing to ORDER by and the wrong thing to READ, and it used to
// be the only thing kept: the vector similarity and the lexical score were
// overwritten on the way through. They survive now, beside the rank each list
// gave the chunk, so a caller comparing two runs looks at the ranks rather
// than at a column that only looks like evidence.
func TestFusedChunksKeepEachRetrieversScoreAndRank(t *testing.T) {
	vector := []GraphRAGChunkResult{
		{ID: "a", Score: 0.91},
		{ID: "b", Score: 0.40},
	}
	lexical := []GraphRAGChunkResult{
		{ID: "b", Score: 7.5},
		{ID: "c", Score: 2.0},
	}

	fused := fuseHybridChunks(vector, lexical, 0)
	byID := make(map[string]GraphRAGChunkResult, len(fused))
	for _, c := range fused {
		byID[c.ID] = c
	}

	// b is in both lists. Its component scores are the ones
	// each list gave it, and its ranks are its positions in each list.
	b := byID["b"]
	if b.VectorScore != 0.40 || b.LexicalScore != 7.5 {
		t.Fatalf("b lost a component score: vector=%v lexical=%v", b.VectorScore, b.LexicalScore)
	}
	if b.VectorRank != 2 || b.LexicalRank != 1 {
		t.Fatalf("b's ranks = vector #%d lexical #%d, want #2 and #1", b.VectorRank, b.LexicalRank)
	}
	// a was found only by the vector retriever: its lexical side is absent,
	// which is zero rank rather than a zero score somebody might read as
	// "scored zero".
	a := byID["a"]
	if a.VectorScore != 0.91 || a.VectorRank != 1 {
		t.Fatalf("a's vector side = %v #%d", a.VectorScore, a.VectorRank)
	}
	if a.LexicalRank != 0 {
		t.Fatalf("a was never in the lexical list but carries lexical rank %d", a.LexicalRank)
	}
	// The vector search is sure of a and not of b, so a leads; c is only the
	// keyword list's last.
	if got := ids(fused); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("fused order %v, want a b c", got)
	}
	wantB := keywordShare // the vector list's last, the keyword list's first
	if diff := b.Score - wantB; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("b's fused score = %v, want %v", b.Score, wantB)
	}
}

// The document-level hit carries the same, so a caller of SearchKnowledge —
// which is what every tool and every client reaches — does not have to dig
// into chunks to learn what the retrievers thought.
func TestSearchHitsCarryRankAndComponentScores(t *testing.T) {
	cfg := DefaultConfig(filepath.Join(t.TempDir(), "hybrid.db"))
	cfg.Dimensions = 4
	db, err := Open(cfg, WithEmbedder(newKeywordEmbedder("quorum", "replica", "backup", "pool")))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	for id, body := range map[string]string{
		"rb-quorum":  "A replica set with quorum refuses writes when it loses its majority.",
		"rb-replica": "A replica that rejoins catches up from the majority.",
		"rb-pool":    "A thin pool that fills up fails every backup volume in it at once.",
	} {
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
			KnowledgeID: id, Content: body, Collection: "rb",
		}); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}

	hits, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{
		Query: "quorum replica majority", Collection: "rb", TopK: 2,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	// Both notes about replicas; not the one about pools, which shares neither
	// a word nor a direction with the question and used to fill the list.
	if len(hits.Results) != 2 {
		t.Fatalf("expected the two replica notes, got %d", len(hits.Results))
	}
	for _, hit := range hits.Results {
		if hit.KnowledgeID == "rb-pool" {
			t.Fatalf("the unrelated note filled the list: %+v", hits.Results)
		}
	}
	for i, hit := range hits.Results {
		if hit.Rank != i+1 {
			t.Fatalf("hit %d carries rank %d", i+1, hit.Rank)
		}
	}
	top := hits.Results[0]
	if top.KnowledgeID != "rb-quorum" {
		t.Fatalf("the quorum note should rank first, got %s", top.KnowledgeID)
	}
	if top.VectorScore <= 0 && top.LexicalScore <= 0 {
		t.Fatalf("the top hit carries neither retriever's score: %+v", top)
	}
}

func ids(chunks []GraphRAGChunkResult) []string {
	out := make([]string, 0, len(chunks))
	for _, c := range chunks {
		out = append(out, c.ID)
	}
	return out
}

// Asking "HA" put a chunk holding only ")" first: a one-word query embeds near
// the thinnest chunks, and by reciprocal rank the vector's first place ties
// the keyword's. For a bare keyword the chunks that contain it come first.
func TestABareKeywordPutsTheChunksThatContainItFirst(t *testing.T) {
	vector := []GraphRAGChunkResult{{ID: "scrap", Score: 0.67}, {ID: "tail", Score: 0.42}, {ID: "ha-2", Score: 0.30}}
	lexical := []GraphRAGChunkResult{{ID: "ha-1", Score: 0.03}, {ID: "ha-2", Score: 0.02}}
	fused := keywordFirstChunks(vector, lexical, 3)
	if got, want := ids(fused), []string{"ha-1", "ha-2", "scrap"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", got, want)
	}
	// Scores fall with the order, so a later sort by score cannot undo it.
	for i := 1; i < len(fused); i++ {
		if fused[i].Score >= fused[i-1].Score {
			t.Fatalf("score %d (%v) is not below score %d (%v)", i, fused[i].Score, i-1, fused[i-1].Score)
		}
	}
}

// Fused by rank, a chunk near the end of both lists passed the one the vector
// search was sure of: 1/68 + 1/68 against 1/61. By score it stays first, and
// between two the vector search cannot tell apart, the words decide.
func TestFusionKeepsAClearLeadAndLetsWordsSettleACloseOne(t *testing.T) {
	list := func(prefix string, top float64) []GraphRAGChunkResult {
		out := []GraphRAGChunkResult{{ID: prefix + "0", Score: top}}
		for i := 1; i < 7; i++ {
			out = append(out, GraphRAGChunkResult{ID: fmt.Sprint(prefix, i), Score: 0.5 - float64(i)/100})
		}
		return append(out, GraphRAGChunkResult{ID: "both", Score: 0.42})
	}
	if got := fuseHybridChunks(list("v", 0.9), list("l", 0.9), 0); got[0].ID != "v0" {
		t.Errorf("first is %s, want the vector search's clear winner", got[0].ID)
	}
	vector := []GraphRAGChunkResult{{ID: "a", Score: 0.80}, {ID: "b", Score: 0.79}, {ID: "z", Score: 0.60}}
	if got := fuseHybridChunks(vector, []GraphRAGChunkResult{{ID: "b", Score: 1}, {ID: "z", Score: 0.9}}, 0); got[0].ID != "b" {
		t.Errorf("first is %s, want the one the words name too", got[0].ID)
	}
	if got := fuseHybridChunks(nil, vector, 2); len(got) != 2 || got[0].ID != "a" {
		t.Errorf("one list alone changed its order: %v", ids(got))
	}
}

func TestFusionPreservesCloseSecondVectorHitOverWeakLexicalHit(t *testing.T) {
	vector := []GraphRAGChunkResult{
		{ID: "v1", Score: 0.90},
		{ID: "v2", Score: 0.89},
	}
	lexical := []GraphRAGChunkResult{
		{ID: "l1", Score: 5.0},
		{ID: "l2", Score: 0.1},
	}
	fused := fuseHybridChunks(vector, lexical, 0)
	got := ids(fused)
	if !slices.Equal(got, []string{"v1", "v2", "l1", "l2"}) {
		t.Fatalf("close #2 vector hit collapsed below lexical hits: got %v, want [v1 v2 l1 l2] (scores=%+v)", got, fused)
	}
}

func TestFusionGuardsAgainstNonFiniteScores(t *testing.T) {
	vector := []GraphRAGChunkResult{
		{ID: "good1", Score: 0.90},
		{ID: "nan", Score: math.NaN()},
		{ID: "pinf", Score: math.Inf(1)},
		{ID: "ninf", Score: math.Inf(-1)},
		{ID: "good2", Score: 0.50},
	}
	lexical := []GraphRAGChunkResult{
		{ID: "lex_nan", Score: math.NaN()},
		{ID: "lex_ok", Score: 3.0},
		{ID: "lex_inf", Score: math.Inf(1)},
	}
	fused := fuseHybridChunks(vector, lexical, 0)
	for _, c := range fused {
		if math.IsNaN(c.Score) || math.IsInf(c.Score, 0) {
			t.Fatalf("non-finite fused score for %s: %v", c.ID, c.Score)
		}
	}
	if fused[0].ID != "good1" {
		t.Errorf("top hit = %s, want good1 (order=%v)", fused[0].ID, ids(fused))
	}

	// Extreme finite scores whose difference overflows to +Inf must not yield NaN.
	extreme := stretchScores([]GraphRAGChunkResult{
		{ID: "hi", Score: 1e308},
		{ID: "lo", Score: -1e308},
	}, 0)
	for i, v := range extreme {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("extreme stretch[%d] = %v", i, v)
		}
	}
}
