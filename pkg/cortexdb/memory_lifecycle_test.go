package cortexdb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

type stubMemoryReranker struct{}

func (stubMemoryReranker) Rerank(_ context.Context, _ string, docs []string) ([]float64, error) {
	scores := make([]float64, len(docs))
	for i, d := range docs {
		if strings.Contains(strings.ToLower(d), "preferred") {
			scores[i] = 0.99
		} else {
			scores[i] = 0.10
		}
	}
	return scores, nil
}

func TestMemoryRerankTieringNeighborEvolutionIdleAndSubjectLinking(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "mem_lifecycle.db")), WithReranker(stubMemoryReranker{}))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 1. Cross-encoder reranker wired into SearchMemory.
	_, _ = db.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m1", Scope: MemoryScopeGlobal, Content: "checkout timeout policy baseline", Importance: 0.9})
	_, _ = db.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m2", Scope: MemoryScopeGlobal, Content: "checkout timeout policy preferred verified fix", Importance: 0.4})
	_, _ = db.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m3", Scope: MemoryScopeGlobal, Content: "checkout timeout legacy archive note", Importance: 0.1})

	sr, err := db.SearchMemory(ctx, MemorySearchRequest{Query: "checkout timeout", Scope: MemoryScopeGlobal, TopK: 5})
	if err != nil || len(sr.Results) < 2 || sr.Results[0].Memory.ID != "m2" {
		t.Fatalf("expected cross-encoder reranker to rank m2 first, got err=%v results=%+v", err, sr)
	}

	// 2. Bounded Core/Archival memory tiering (CoreLimit=2 demotes 1 lowest-utility memory to archival).
	tierResp, err := db.RunMemoryTiering(ctx, MemoryTieringRequest{CoreLimit: 2})
	if err != nil || tierResp.CoreCount != 2 || tierResp.ArchivalCount != 1 || len(tierResp.DemotedIDs) != 1 {
		t.Fatalf("unexpected tiering result: err=%v resp=%+v", err, tierResp)
	}

	// 3. Neighbor evolution ripple links related memories and flags contradictions for review.
	evResp, err := db.EvolveMemoryNeighbors(ctx, MemoryEvolveNeighborsRequest{
		MemoryID:     "m2",
		RelationType: "contradicts",
		MinScore:     0.15,
	})
	if err != nil || len(evResp.LinkedNeighbors) == 0 || len(evResp.FlaggedReview) == 0 {
		t.Fatalf("expected neighbor evolution & contradiction review flag, got err=%v resp=%+v", err, evResp)
	}

	// 4. Idle maintenance consolidates 3 autonomous experiences into a DERIVED_FROM curated pattern + refreshes PageRank.
	for i := 0; i < 3; i++ {
		_, _ = db.SaveExperience(ctx, AgentExperience{
			TaskType:    "timeout_triage",
			ActionTaken: "inspect_pool",
			Outcome:     "success",
			Lesson:      "check pool saturation before restarting",
			Confidence:  0.85,
		})
	}
	idleResp, err := db.RunIdleMaintenance(ctx, IdleMaintenanceRequest{
		CoreLimit:       2,
		MinClusterSize:  3,
		RefreshPageRank: true,
	})
	if err != nil || len(idleResp.ConsolidatedPatterns) != 1 || !idleResp.PageRankRefreshed {
		t.Fatalf("unexpected idle maintenance result: err=%v resp=%+v", err, idleResp)
	}

	// 5. Non-destructive Subject -> Domain linking via CORRESPONDS_TO.
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID: "dom:checkout", NodeType: "Service", Content: "checkout-service",
		Properties: map[string]any{"name": "checkout-service", "_layer": GraphLayerDomain},
	})
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID: "sub:checkout_llm", NodeType: "Service", Content: "checkout_service",
		Properties: map[string]any{"name": "checkout_service", "_layer": GraphLayerSubject},
	})
	linkResp, err := db.LinkSubjectToDomain(ctx, SubjectLinkRequest{MinConfidence: 0.85})
	if err != nil || linkResp.LinkedCount != 1 || linkResp.Links[0].DomainNodeID != "dom:checkout" {
		t.Fatalf("unexpected subject->domain link result: err=%v resp=%+v", err, linkResp)
	}

	// 6. GraphHealth reports Freshness and OntologyCoverage.
	if _, err := db.SaveOntologySchema(ctx, OntologySaveRequest{
		Activate: true,
		Schema: OntologySchema{
			SchemaID: "ops_v1",
			Name:     "Ops",
			ObjectTypes: []OntologyObjectType{
				{
					APIName:    "Service",
					PrimaryKey: "name",
					Properties: []OntologyProperty{{APIName: "name", Required: true, DataType: OntologyDataType{Kind: OntologyDataString}}},
				},
			},
			LinkTypes: []OntologyLinkType{
				{
					APIName:       "DEPENDS_ON",
					TraversalRole: "contextualizing",
					A:             OntologyLinkSide{APIName: "caller", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
					B:             OntologyLinkSide{APIName: "callee", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
				},
			},
		},
	}); err != nil {
		t.Fatalf("save ontology schema: %v", err)
	}
	vocab, err := db.ActiveExtractorVocabulary(ctx)
	if err != nil || len(vocab.Links) != 1 {
		t.Fatalf("expected ontology link vocabulary populated, got err=%v vocab=%+v", err, vocab)
	}
	if canon, ok := vocab.CanonicalLink("depends_on"); !ok || canon != "DEPENDS_ON" {
		t.Fatalf("expected CanonicalLink depends_on -> DEPENDS_ON, got %q %v", canon, ok)
	}
	health, err := db.GraphHealth(ctx, GraphHealthOptions{})
	if err != nil || health.OntologyCoverage == nil || health.Freshness == nil || health.Freshness.LiveNodes == 0 {
		t.Fatalf("expected OntologyCoverage and Freshness in GraphHealth, got err=%v health=%+v", err, health)
	}
}
