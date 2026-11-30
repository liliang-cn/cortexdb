package cortexdb

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"testing"
)

// Search through a document allowlist that stays fixed as the graph grows.
// Only widening the allowlist may connect the two ends of the chain.
func TestPPRDocumentEligibility(t *testing.T) {
	for name, db := range lexicalBackends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			save := func(id, content string, names ...string) {
				t.Helper()
				req := KnowledgeSaveRequest{KnowledgeID: id, Content: content}
				for _, name := range names {
					req.Entities = append(req.Entities, ToolEntityInput{Name: name})
				}
				if _, err := db.SaveKnowledge(ctx, req); err != nil {
					t.Fatal(err)
				}
			}
			search := func(mode, query string, ids ...string) *KnowledgeSearchResponse {
				t.Helper()
				r, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{Query: query, TopK: 5, RetrievalMode: mode,
					Plan: &RetrievalPlan{Filters: &RetrievalFilters{DocumentIDs: ids}},
					PPR:  &PPRRetrievalOptions{Fusion: PPRFusionPPR, PassageSeedWeight: -1}})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			const query = "Saffron Beacon"
			save("seed", "Saffron Beacon stores parcels.", "Saffron Beacon")
			save("target", "Mora Vale shelters vessels.", "Mora Vale")
			before := search(RetrievalModePPR, query, "seed", "target")
			if len(before.Chunks) != 1 || before.Chunks[0].DocumentID != "seed" {
				t.Fatalf("disconnected graph: %+v", before.Chunks)
			}
			save("bridge", "Copper Terrace connects Saffron Beacon to Mora Vale.", "Saffron Beacon", "Copper Terrace", "Mora Vale")
			after := search(RetrievalModePPR, query, "seed", "target")
			if len(after.Chunks) != 1 || after.Chunks[0].DocumentID != "seed" || math.Abs(after.Chunks[0].Score-before.Chunks[0].Score) > 1e-12 {
				t.Errorf("excluded bridge changed PageRank: before %+v, after %+v", before.Chunks, after.Chunks)
			}
			if got := search(RetrievalModeAuto, "Copper Terrace", "seed", "target"); got.Decision.EffectiveMode != RetrievalModeLexical {
				t.Errorf("excluded entity seeded a walk: %+v", got.Decision)
			}
			admitted := []string{"seed", "target", "bridge"}
			base := search(RetrievalModeAuto, query, admitted...)
			if base.Decision.EffectiveMode != RetrievalModePPR || knowledgeRank(base, "target") == 0 {
				t.Fatalf("eligible bridge did not reach target: %+v", base)
			}
			// Both names co-seed the walk.
			// Hidden mentions of just one change their relative seed weights before
			// they are numerous enough to suppress it as a hub.
			both := "Saffron Beacon Mora Vale"
			mass := search(RetrievalModePPR, both, admitted...)
			for i := 0; i < pprHubMinMentions+2; i++ {
				save(fmt.Sprintf("leaf-%d", i), fmt.Sprintf("Saffron Beacon holds parcel %d.", i), "Saffron Beacon")
				if i == 0 {
					got := search(RetrievalModePPR, both, admitted...)
					if len(got.Chunks) != len(mass.Chunks) {
						t.Fatalf("changed population: %v", got.Chunks)
					}
					for j, h := range mass.Chunks {
						if got.Chunks[j].ID != h.ID || math.Abs(got.Chunks[j].Score-h.Score) > 1e-12 {
							t.Errorf("ineligible mention changed weighted ranking at %d: %s %g vs %s %g", j, h.ID, h.Score, got.Chunks[j].ID, got.Chunks[j].Score)
							break
						}
					}
				}
			}
			hub := search(RetrievalModeAuto, query, admitted...)
			if hub.Decision.EffectiveMode != RetrievalModePPR || knowledgeRank(hub, "target") != knowledgeRank(base, "target") {
				t.Errorf("hidden mentions suppressed an eligible seed: %+v", hub.Decision)
			}
		})
	}
}

func TestVectorWalkUsesOnlyRelationsFromEligibleDocuments(t *testing.T) {
	ctx := t.Context()
	embedder := newKeywordEmbedder("parcel", "vessels", "calendar")
	cfg := DefaultConfig(filepath.Join(t.TempDir(), "scoped-vector.db"))
	cfg.Dimensions = embedder.Dim()
	db, err := Open(cfg, WithEmbedder(embedder))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, r := range []KnowledgeSaveRequest{
		{KnowledgeID: "ledger", Content: "Saffron Beacon keeps the parcel inventory.", Entities: []ToolEntityInput{{Name: "Saffron Beacon"}}},
		{KnowledgeID: "harbor", Content: "Mora Vale shelters vessels.", Entities: []ToolEntityInput{{Name: "Mora Vale"}}},
		{KnowledgeID: "calendar", Content: "The calendar tracks dates."},
	} {
		if _, err := db.SaveKnowledge(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.GraphRAGTools().UpsertRelations(ctx, ToolUpsertRelationsRequest{DocumentID: "calendar", Relations: []ToolRelationInput{{From: "Saffron Beacon", To: "Mora Vale", Type: "supplies"}}}); err != nil {
		t.Fatal(err)
	}
	// The calendar gives the edge its own source. Both endpoint entities
	// belong to eligible documents even when the relation itself is hidden.
	for _, joint := range []bool{false, true} {
		for _, admit := range []bool{false, true} {
			ids := []string{"ledger", "harbor"}
			if admit {
				ids = append(ids, "calendar")
			}
			plan := &RetrievalPlan{Filters: &RetrievalFilters{DocumentIDs: ids}}
			var chunks []GraphRAGChunkResult
			if joint {
				r, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{Query: "parcel", DisableMemory: true, Plan: plan, TopKKnowledge: 5})
				if err != nil {
					t.Fatal(err)
				}
				chunks = r.Chunks
			} else {
				r, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{Query: "parcel", Plan: plan, TopK: 5})
				if err != nil {
					t.Fatal(err)
				}
				chunks = r.Chunks
			}
			target := slices.ContainsFunc(chunks, func(c GraphRAGChunkResult) bool { return c.DocumentID == "harbor" })
			if target != admit {
				t.Errorf("joint=%v admitted=%v: target reached=%v, chunks=%+v", joint, admit, target, chunks)
			}
		}
	}
}

func TestExcludedPassagesCannotReweightFirstStageSeeds(t *testing.T) {
	for name, db := range lexicalBackends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			save := func(id, body string) {
				t.Helper()
				if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: id, Content: body}); err != nil {
					t.Fatal(err)
				}
			}
			save("left", "cobalt rain")
			save("right", "potash fog")
			save("both", "cobalt potash drifts")
			type hit struct {
				id          string
				mass, first float64
			}
			rank := func() []hit {
				t.Helper()
				r, err := db.SearchKnowledge(ctx, KnowledgeSearchRequest{Query: "cobalt potash", TopK: 3, RetrievalMode: RetrievalModePPR, Plan: &RetrievalPlan{Filters: &RetrievalFilters{DocumentIDs: []string{"left", "right", "both"}}}, PPR: &PPRRetrievalOptions{Fusion: PPRFusionPPR}})
				if err != nil {
					t.Fatal(err)
				}
				var hits []hit
				for _, h := range r.Chunks {
					hits = append(hits, hit{h.ID, h.Score, h.BaseScore})
				}
				return hits
			}
			before := rank()
			if len(before) != 3 {
				t.Fatalf("expected all three passage seeds: %v", before)
			}
			for n := range 24 {
				save(fmt.Sprintf("hidden-%02d", n), fmt.Sprintf("cobalt shower %d", n))
			}
			if got := rank(); !slices.Equal(before, got) {
				t.Errorf("excluded documents changed mass or first-stage scores: before %v, after %v", before, got)
			}
		})
	}
}
