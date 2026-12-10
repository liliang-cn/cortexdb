package cortexdb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func openTestDBForEdgeClosure(t *testing.T) *DB {
	t.Helper()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "edge_closure.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func saveSingleValuedDeployOntology(t *testing.T, db *DB) {
	t.Helper()
	ctx := context.Background()
	str := OntologyDataType{Kind: OntologyDataString}
	_, err := db.SaveOntologySchema(ctx, OntologySaveRequest{
		Schema: OntologySchema{
			SchemaID: "ops",
			Name:     "Ops",
			ObjectTypes: []OntologyObjectType{
				{APIName: "Service", DisplayName: "Service", PrimaryKey: "name", Properties: []OntologyProperty{{APIName: "name", DataType: str, Required: true}}},
				{APIName: "Tool", DisplayName: "Tool", PrimaryKey: "name", Properties: []OntologyProperty{{APIName: "name", DataType: str, Required: true}}},
			},
			LinkTypes: []OntologyLinkType{
				{
					APIName: "deploys_with",
					A:       OntologyLinkSide{APIName: "tool", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityOne},
					B:       OntologyLinkSide{APIName: "services", ObjectTypeAPIName: "Tool", Cardinality: OntologyCardinalityMany},
				},
			},
		},
		Activate: true,
	})
	if err != nil {
		t.Fatalf("SaveOntology: %v", err)
	}
}

func TestSaveMemoryRelationsCarryMemoryNodeInChunkIDs(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForEdgeClosure(t)

	// Case 1: memory with both entities and relations.
	_, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-helm",
		Scope:    MemoryScopeGlobal,
		Content:  "We deploy payments with Helm.",
		Entities: []ToolEntityInput{
			{Name: "payments", Type: "Service"},
			{Name: "Helm", Type: "Tool"},
		},
		Relations: []ToolRelationInput{
			{From: "payments", To: "Helm", Type: "deploys_with"},
		},
	})
	if err != nil {
		t.Fatalf("SaveMemory with entities+relations: %v", err)
	}

	edgeID := relationEdgeID(graphEntityNodeID("payments"), graphEntityNodeID("Helm"), "deploys_with", "")
	prov, err := db.FactProvenanceFor(ctx, edgeID, false)
	if err != nil {
		t.Fatalf("FactProvenanceFor: %v", err)
	}
	wantNode := memoryGraphNodeID("mem-helm")
	if !containsString(prov.ChunkIDs, wantNode) {
		t.Fatalf("relation chunk_ids = %v, want %q", prov.ChunkIDs, wantNode)
	}

	// Case 2: memory with ONLY relations (endpoints already exist), no Entities passed.
	_, err = db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-rel-only",
		Scope:    MemoryScopeGlobal,
		Content:  "Helm is owned by payments.",
		Relations: []ToolRelationInput{
			{From: "Helm", To: "payments", Type: "used_by"},
		},
	})
	if err != nil {
		t.Fatalf("SaveMemory relations only: %v", err)
	}

	if _, err := db.Graph().GetNode(ctx, memoryGraphNodeID("mem-rel-only")); err != nil {
		t.Fatalf("expected memory node for relations-only memory: %v", err)
	}
	edge2ID := relationEdgeID(graphEntityNodeID("Helm"), graphEntityNodeID("payments"), "used_by", "")
	prov2, err := db.FactProvenanceFor(ctx, edge2ID, false)
	if err != nil {
		t.Fatalf("FactProvenanceFor(2): %v", err)
	}
	if !containsString(prov2.ChunkIDs, memoryGraphNodeID("mem-rel-only")) {
		t.Fatalf("relations-only chunk_ids = %v, want %q", prov2.ChunkIDs, memoryGraphNodeID("mem-rel-only"))
	}
}

func TestSingleValuedEdgeClosureRaisesSupportingMemoryForReview(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForEdgeClosure(t)
	saveSingleValuedDeployOntology(t, db)

	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-helm",
		Scope:    MemoryScopeGlobal,
		Content:  "We deploy payments with Helm.",
		Grade:    GradeVerified,
		GradeWhy: "checked deploy repo",
		Entities: []ToolEntityInput{
			{Name: "payments", Type: "Service"},
			{Name: "Helm", Type: "Tool"},
		},
		Relations: []ToolRelationInput{
			{From: "payments", To: "Helm", Type: "deploys_with"},
		},
	}); err != nil {
		t.Fatalf("save mem-helm: %v", err)
	}

	// Second writer saves a conflicting single-valued relation without naming supersedes.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-kustomize",
		Scope:    MemoryScopeGlobal,
		Content:  "We moved payments to Kustomize.",
		Entities: []ToolEntityInput{
			{Name: "payments", Type: "Service"},
			{Name: "Kustomize", Type: "Tool"},
		},
		Relations: []ToolRelationInput{
			{From: "payments", To: "Kustomize", Type: "deploys_with"},
		},
	}); err != nil {
		t.Fatalf("save mem-kustomize: %v", err)
	}

	// The old memory itself must NOT be automatically superseded or re-graded.
	oldRow, err := db.loadMemoryRow(ctx, "mem-helm")
	if err != nil {
		t.Fatalf("load mem-helm: %v", err)
	}
	if memorySuperseded(oldRow.record) {
		t.Fatalf("mem-helm should not be automatically superseded")
	}
	if got := oldRow.record.Metadata[KeyGrade]; got != GradeVerified {
		t.Fatalf("mem-helm grade = %v, want %q unchanged", got, GradeVerified)
	}

	// NeedsAttention must surface the review finding with the closing write as _why.
	recs, err := db.NeedsAttention(ctx, 20)
	if err != nil {
		t.Fatalf("NeedsAttention: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("NeedsAttention count = %d, want 1 (%+v)", len(recs), recs)
	}
	r := recs[0]
	if r.Grade != GradeHeld || r.Type != ConflictReviewNodeType || r.State != StateNeedsReviewEdgeClosed {
		t.Fatalf("unexpected review record: %+v", r)
	}
	if r.Source != "memory:mem-helm" || r.Producer != ProducerCompiled {
		t.Fatalf("unexpected source/producer: %+v", r)
	}
	for _, want := range []string{"Helm", "Kustomize", "single-valued rule", "ops v1"} {
		if !strings.Contains(r.Why, want) {
			t.Errorf("review Why = %q, want substring %q", r.Why, want)
		}
	}

	// ContractTally and NeedsAttention must agree on held count.
	tally, err := db.ContractTally(ctx)
	if err != nil {
		t.Fatalf("ContractTally: %v", err)
	}
	if tally.Held.Nodes != 1 {
		t.Fatalf("ContractTally held nodes = %d, want 1", tally.Held.Nodes)
	}
}

func TestExplicitMemorySupersedeSkipsRedundantEdgeClosureReview(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForEdgeClosure(t)
	saveSingleValuedDeployOntology(t, db)

	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-helm",
		Scope:    MemoryScopeGlobal,
		Content:  "We deploy payments with Helm.",
		Entities: []ToolEntityInput{
			{Name: "payments", Type: "Service"},
			{Name: "Helm", Type: "Tool"},
		},
		Relations: []ToolRelationInput{
			{From: "payments", To: "Helm", Type: "deploys_with"},
		},
	}); err != nil {
		t.Fatalf("save mem-helm: %v", err)
	}

	// Writer explicitly supersedes mem-helm, so no conflict review is needed.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-kustomize",
		Scope:      MemoryScopeGlobal,
		Content:    "We moved payments to Kustomize.",
		Supersedes: []string{"mem-helm"},
		Entities: []ToolEntityInput{
			{Name: "payments", Type: "Service"},
			{Name: "Kustomize", Type: "Tool"},
		},
		Relations: []ToolRelationInput{
			{From: "payments", To: "Kustomize", Type: "deploys_with"},
		},
	}); err != nil {
		t.Fatalf("save mem-kustomize: %v", err)
	}

	recs, err := db.NeedsAttention(ctx, 20)
	if err != nil {
		t.Fatalf("NeedsAttention: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("expected 0 attention records when memory already superseded, got %+v", recs)
	}
}

func TestSingleValuedEdgeClosureRaisesSupportingKnowledgeDocumentForReview(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForEdgeClosure(t)
	saveSingleValuedDeployOntology(t, db)
	tools := db.GraphRAGTools()

	// Ingest an initial knowledge document with two chunks, and tie a single-valued
	// edge to both chunks (no document_id on the edge itself, only chunk_ids).
	doc1, err := tools.IngestDocument(ctx, ToolIngestDocumentRequest{
		DocumentID: "doc-old",
		Title:      "Old deploy guide",
		Content:    strings.Repeat("Payments deploys with Helm. ", 20),
		ChunkSize:  60,
	})
	if err != nil {
		t.Fatalf("IngestDocument doc-old: %v", err)
	}
	if len(doc1.ChunkNodeIDs) == 0 {
		t.Fatalf("expected at least 1 chunk for doc-old")
	}
	if _, err := tools.UpsertEntities(ctx, ToolUpsertEntitiesRequest{
		Entities: []ToolEntityInput{
			{Name: "payments", Type: "Service", ChunkIDs: doc1.ChunkNodeIDs},
			{Name: "Helm", Type: "Tool", ChunkIDs: doc1.ChunkNodeIDs},
			{Name: "Kustomize", Type: "Tool"},
		},
	}); err != nil {
		t.Fatalf("UpsertEntities: %v", err)
	}
	if _, err := tools.UpsertRelations(ctx, ToolUpsertRelationsRequest{
		Relations: []ToolRelationInput{
			{From: "payments", To: "Helm", Type: "deploys_with", ChunkIDs: doc1.ChunkNodeIDs},
		},
	}); err != nil {
		t.Fatalf("UpsertRelations(old): %v", err)
	}

	// A newer document asserts Kustomize, closing the old single-valued edge.
	if _, err := tools.UpsertRelations(ctx, ToolUpsertRelationsRequest{
		DocumentID: "doc-new",
		Relations: []ToolRelationInput{
			{From: "payments", To: "Kustomize", Type: "deploys_with"},
		},
	}); err != nil {
		t.Fatalf("UpsertRelations(new): %v", err)
	}

	recs, err := db.NeedsAttention(ctx, 20)
	if err != nil {
		t.Fatalf("NeedsAttention: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("expected 1 deduplicated review for doc-old across %d chunks, got %d (%+v)", len(doc1.ChunkNodeIDs), len(recs), recs)
	}
	if recs[0].Source != "document:doc-old" || recs[0].Grade != GradeHeld {
		t.Fatalf("unexpected document review record: %+v", recs[0])
	}
	if !strings.Contains(recs[0].Why, "Kustomize") {
		t.Errorf("review Why = %q, want Kustomize", recs[0].Why)
	}
}
