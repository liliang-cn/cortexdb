package cortexdb

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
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

// placedEmbedder puts a text at one of two places, by near and nothing else.
type placedEmbedder struct{ near func(lower string) bool }

func (e placedEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if e.near(strings.ToLower(text)) {
		return []float32{0, 1}, nil
	}
	return []float32{1, 0}, nil
}

func (e placedEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i], _ = e.Embed(ctx, text)
	}
	return out, nil
}

func (placedEmbedder) Dim() int { return 2 }

func openPlacedBrain(t *testing.T, near func(lower string) bool, docs map[string]string) *DB {
	t.Helper()
	config := DefaultConfig(filepath.Join(t.TempDir(), "placed.db"))
	config.IndexType = core.IndexTypeFlat
	db, err := Open(config, WithEmbedder(placedEmbedder{near: near}))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	saveKnowledgeDocs(t, db, docs)
	return db
}

// nameBlind places a text by whether it holds the word "audit": a person's
// name moves it nowhere, as a name moves a real model next to nothing.
func nameBlind(lower string) bool { return strings.Contains(lower, "audit") }

// openNameBrain holds five documents that name Vinh Nguyen and five the
// embedder puts right on the query "vinh nguyen" though they hold neither
// word, and the documents of more.
func openNameBrain(t *testing.T, more map[string]string) *DB {
	t.Helper()
	docs := map[string]string{}
	for i := 0; i < 5; i++ {
		docs[fmt.Sprint("named-", i)] = fmt.Sprintf("The audit of chapter %d was led by Vinh Nguyen, who signed its findings.", i)
		docs[fmt.Sprint("decoy-", i)] = fmt.Sprintf("Fines for late filings rose in region %d, the regulator said on Monday.", i)
	}
	for id, body := range more {
		docs[id] = body
	}
	return openPlacedBrain(t, nameBlind, docs)
}

func knowledgeIDsFor(t *testing.T, db *DB, mode, query string) []string {
	t.Helper()
	resp, err := db.SearchKnowledge(context.Background(), KnowledgeSearchRequest{Query: query, TopK: 5, RetrievalMode: mode})
	if err != nil {
		t.Fatalf("%s search %q: %v", mode, query, err)
	}
	var got []string
	for _, h := range resp.Results {
		got = append(got, h.KnowledgeID)
	}
	return got
}

// On a brain of 28,000 documents "vinh" answered with five passages that name
// Vinh Nguyen and "vinh nguyen" with two: the bare keyword put the passages
// that hold it first, the two-word name was fused by score, and three
// passages holding neither word, which the embedder liked, went ahead.
func TestATwoWordNameIsAnsweredByThePassagesThatHoldIt(t *testing.T) {
	db := openNameBrain(t, nil)
	for _, mode := range []string{RetrievalModeGraph, RetrievalModeAuto, RetrievalModePPR} {
		for _, query := range []string{"vinh nguyen", "Vinh Nguyen", `"vinh nguyen"`, ` "vinh  nguyen" `, `"vinh"`} {
			got := knowledgeIDsFor(t, db, mode, query)
			// PPR returns more than the top five: the first five are read.
			if len(got) < 5 {
				t.Fatalf("%s %q: %d documents, want 5: %v", mode, query, len(got), got)
			}
			for _, id := range got[:5] {
				if !strings.HasPrefix(id, "named-") {
					t.Errorf("%s %q: %v, want the five documents that name him", mode, query, got)
					break
				}
			}
		}
	}
}

// A document that holds the two words several times, never side by side, is
// a keyword hit like the others and is not moved up with them.
func TestADocumentThatHoldsTheWordsApartIsNotMovedUp(t *testing.T) {
	db := openNameBrain(t, map[string]string{
		"apart": "Audit: Nguyen Van Vinh was there. Mr Nguyen met Vinh's team, and Nguyen thanked Vinh.",
	})
	if lexical := lexicalKnowledgeIDs(t, db, KnowledgeSearchRequest{Query: "vinh nguyen", TopK: 6}); !slices.Contains(lexical, "apart") {
		t.Fatalf("the keyword search no longer finds the document: %v", lexical)
	}
	for _, query := range []string{"vinh nguyen", `"vinh nguyen"`} {
		got := knowledgeIDsFor(t, db, RetrievalModeGraph, query)
		if len(got) != 5 || slices.Contains(got, "apart") || slices.ContainsFunc(got, func(id string) bool { return strings.HasPrefix(id, "decoy-") }) {
			t.Errorf("%q: %v, want the five documents that name him", query, got)
		}
	}
}

// Words that are in the documents, but not side by side, are a topic or a
// question, not a name: the fusion by score answers as it did.
func TestWordsApartAreStillFusedByScore(t *testing.T) {
	db := openNameBrain(t, nil)
	for _, query := range []string{
		"nguyen vinh", `"nguyen vinh"`, "the of was", "who signed findings",
		"vinh nguyen?", `"vinh nguyen`, "who signed the findings of chapter 2",
	} {
		got := knowledgeIDsFor(t, db, RetrievalModeGraph, query)
		if len(got) == 0 || !strings.HasPrefix(got[0], "decoy-") {
			t.Errorf("%q: %v, want the embedder's choice first", query, got)
		}
	}
}

func TestShortPhraseQuery(t *testing.T) {
	for query, want := range map[string]string{
		"vinh nguyen":           "vinh nguyen",
		"  Hans   Müller ":      "hans muller",
		"EU AI Act":             "eu ai act",
		"drbd-reactor v2.129.3": "drbd reactor v2 129 3",
		`"vinh nguyen"`:         "vinh nguyen",
		`  "vinh nguyen" `:      "vinh nguyen",
		`"Zürich"`:              "zurich",
		`"one two three"`:       "one two three",
		"vinh":                  "",
		"":                      "",
		`""`:                    "",
		"- -":                   "",
		`"`:                     "",
		`"vinh nguyen`:          "",
		`vinh nguyen"`:          "",
		"who is vinh nguyen":    "",
		`"one two three four"`:  "",
		"vinh nguyen?":          "",
		`"vinh" nguyen`:         "",
		"北京明天会下雨吗 天气":           "",
	} {
		if got := shortPhraseQuery(query); got != want {
			t.Errorf("shortPhraseQuery(%q) = %q, want %q", query, got, want)
		}
	}
}

func TestHoldsPhrase(t *testing.T) {
	for _, c := range []struct {
		content, phrase string
		want            bool
	}{
		{"Signed by  Vinh\nNguyén, after Nguyen Van Vinh left.", "vinh nguyen", true},
		{"Nguyen Van Vinh left.", "vinh nguyen", false},
		{"Vinh left.", "vinh nguyen", false},
		{"", "vinh", false},
		{"VINH NGUYEN", "vinh nguyen", true},
		// Whole words: "ai" is not in "said", "act" is not in "action".
		{"He said action is due.", "ai act", false},
		{"The EU AI Act, in force.", "eu ai act", true},
		{"The EU AI Actors' guild.", "eu ai act", false},
		{"The OpenAI Act", "ai act", false},
		{"Иван Петров", "иван петров", true},
		{"Иван Петровский", "иван петров", false},
		// Punctuation does not part two words.
		{"led by Vinh. Nguyen Van Minh answered", "vinh nguyen", true},
		{"Nguyen, Vinh", "vinh nguyen", false},
		{"Vinhedo Nguyen", "vinh nguyen", false},
		{"A question: who is on call? Vinh.", "who is vinh", false},
		{"drbd-reactor v2.129.3 is out", "drbd reactor v2 129 3", true},
		// A script that runs its words together is compared word by word too.
		{"我们的发版流程很长", "发版流程", false},
		{"发版 流程 很长", "发版 流程", true},
	} {
		if got := holdsPhrase(c.content, c.phrase); got != c.want {
			t.Errorf("holdsPhrase(%q, %q) = %v, want %v", c.content, c.phrase, got, c.want)
		}
	}
}

// The chunks that hold the phrase come first, in the order of the fusion,
// whichever search found them. One that holds a single word and one that
// holds the words apart stay where the fusion put them.
func TestPhraseFirstPutsOnlyTheChunksThatHoldThePhraseFirst(t *testing.T) {
	vector := []GraphRAGChunkResult{
		{ID: "sem-1", Score: 0.90, Content: "fines for late filings"},
		{ID: "both", Score: 0.88, Content: "Vinh Nguyen signed"},
		{ID: "sem-named", Score: 0.60, Content: "a passage on Vinh Nguyen the keyword search did not return"},
	}
	lexical := []GraphRAGChunkResult{
		{ID: "apart", Score: 0.09, Content: "Nguyen Van Vinh, and Nguyen thanked Vinh"},
		{ID: "named", Score: 0.05, Content: "led by Vinh Nguyen"},
		{ID: "both", Score: 0.04, Content: "Vinh Nguyen signed"},
		{ID: "one-word", Score: 0.03, Content: "Vinh alone"},
	}
	plain := fuseHybridChunks(vector, lexical, 0)
	// The keyword search puts "named" ahead of "both"; the fusion, which
	// also hears the vector search, puts "both" ahead. The fusion decides.
	if order := ids(plain); slices.Index(order, "both") > slices.Index(order, "named") || slices.Index(order, "sem-named") < slices.Index(order, "apart") {
		t.Fatalf("the fixture no longer tells keyword order from score order, or moves nothing: %v", order)
	}
	var rest []string
	for _, id := range ids(plain) {
		if id != "named" && id != "both" && id != "sem-named" {
			rest = append(rest, id)
		}
	}
	fused := phraseFirstChunks(vector, lexical, "vinh nguyen", 0)
	if got, want := strings.Join(ids(fused), ","), "both,named,sem-named,"+strings.Join(rest, ","); got != want {
		t.Fatalf("order %s, want %s", got, want)
	}
	// The score is the reciprocal rank of the place, as for a bare keyword.
	for i, c := range fused {
		if want := 1.0 / (hybridRRFK + float64(i+1)); c.Score != want {
			t.Errorf("score %d is %v, want %v", i, c.Score, want)
		}
	}
	if fused[0].LexicalRank != 3 || fused[0].VectorRank != 2 || fused[1].LexicalRank != 2 {
		t.Errorf("the ranks of each search are lost: %+v", fused[:2])
	}
	if got := strings.Join(ids(phraseFirstChunks(vector, lexical, "vinh nguyen", 2)), ","); got != "both,named" {
		t.Errorf("cut at two: %s", got)
	}
	// One chunk alone holds this phrase: it goes first, and the scores follow.
	one := phraseFirstChunks(vector, lexical, "led by vinh nguyen", 0)
	if one[0].ID != "named" || one[0].Score != 1.0/(hybridRRFK+1) || one[1].Score != 1.0/(hybridRRFK+2) {
		t.Errorf("one holder: %s %v then %v", one[0].ID, one[0].Score, one[1].Score)
	}
	// No chunk holds this phrase: the fusion by score stands, every score included.
	for _, topK := range []int{0, 3} {
		want := fuseHybridChunks(vector, lexical, topK)
		kept := phraseFirstChunks(vector, lexical, "nguyen vinh", topK)
		if len(kept) != len(want) {
			t.Fatalf("top %d: %d chunks, want %d", topK, len(kept), len(want))
		}
		for i := range want {
			if kept[i].ID != want[i].ID || kept[i].Score != want[i].Score {
				t.Errorf("top %d, place %d: %s %v, want the plain fusion's %s %v", topK, i, kept[i].ID, kept[i].Score, want[i].ID, want[i].Score)
			}
		}
	}
}

// A topic of two words is in the documents word for word too. Among those
// that hold it the vector search keeps its say: the five policies stay ahead
// of the five notes that repeat the words, which the keyword search prefers.
func TestATopicFoundWordForWordKeepsTheDocumentsAboutIt(t *testing.T) {
	docs := map[string]string{}
	for i := 0; i < 5; i++ {
		docs[fmt.Sprint("about-", i)] = fmt.Sprintf("Policy %d sets the risk management of the bank: limits, owners, quarterly reviews.", i)
		docs[fmt.Sprint("stray-", i)] = fmt.Sprintf("Lunch %d: risk management? No risk management talk today, risk management can wait.", i)
	}
	db := openPlacedBrain(t, func(lower string) bool {
		return strings.Contains(lower, "policy") || strings.TrimSpace(lower) == "risk management"
	}, docs)
	if lexical := lexicalKnowledgeIDs(t, db, KnowledgeSearchRequest{Query: "risk management"}); len(lexical) == 0 || !strings.HasPrefix(lexical[0], "stray-") {
		t.Fatalf("the keyword search no longer prefers the notes: %v", lexical)
	}
	got := knowledgeIDsFor(t, db, RetrievalModeGraph, "risk management")
	if len(got) != 5 || slices.ContainsFunc(got, func(id string) bool { return !strings.HasPrefix(id, "about-") }) {
		t.Fatalf("%v, want the five policies", got)
	}
}

// The phrase is the query's own: a document found through an alternate query
// is not moved up with those that hold the name.
func TestAnAlternateQueryDoesNotMoveItsDocumentsUp(t *testing.T) {
	docs := map[string]string{}
	for i := 0; i < 3; i++ {
		docs[fmt.Sprint("named-", i)] = fmt.Sprintf("The audit of chapter %d was led by Vinh Nguyen, who signed its findings.", i)
		docs[fmt.Sprint("alias-", i)] = fmt.Sprintf("The audit of annex %d was led by the auditor known as VN7.", i)
		docs[fmt.Sprint("decoy-", i)] = fmt.Sprintf("Fines for late filings rose in region %d, the regulator said on Monday.", i)
	}
	db := openPlacedBrain(t, nameBlind, docs)
	resp, err := db.SearchKnowledge(context.Background(), KnowledgeSearchRequest{
		Query: "vinh nguyen", AlternateQueries: []string{"VN7"}, TopK: 5, RetrievalMode: RetrievalModeGraph,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	var got []string
	for _, h := range resp.Results {
		got = append(got, h.KnowledgeID)
	}
	if len(got) != 5 || !strings.HasPrefix(got[0], "named-") || !strings.HasPrefix(got[1], "named-") || !strings.HasPrefix(got[2], "named-") || strings.HasPrefix(got[3], "named-") {
		t.Fatalf("%v, want the three documents that name him first", got)
	}
}
