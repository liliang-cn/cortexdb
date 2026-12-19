package cortexdb

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// Issue #310: an entity write that names no stored knowledge chunk must treat
// "collections" as an engine-owned property, starting from the stored list and
// never adopting a caller's string metadata.
func TestEntityWriteWithoutStoredChunkDoesNotOverwriteCollectionsMetadata(t *testing.T) {
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "collections-key.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	alpha := scopeOf("alpha")
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: "t1",
		Collection:  "alpha",
		Content:     "osprey bay holds the alpha store.",
		Entities: []ToolEntityInput{{
			Name:     "Osprey Bay",
			Type:     "place",
			ChunkIDs: []string{graphChunkNodeID("t1", 0)},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	assertAlphaSeesOsprey := func(step string) {
		t.Helper()
		out, err := db.GraphRAGTools().GetNodes(alpha, ToolGetNodesRequest{
			NodeIDs: []string{EntityNodeID("Osprey Bay")},
		})
		if err != nil {
			t.Fatalf("%s: get_nodes: %v", step, err)
		}
		if len(out.Nodes) != 1 {
			t.Fatalf("%s: alpha sees %d nodes, want 1", step, len(out.Nodes))
		}
		stored, err := db.Graph().GetNode(ctx, EntityNodeID("Osprey Bay"))
		if err != nil {
			t.Fatalf("%s: stored GetNode: %v", step, err)
		}
		gotCols := toStringSlice(stored.Properties[entityCollectionsKey])
		if !slices.Equal(gotCols, []string{"alpha"}) {
			t.Fatalf("%s: stored collections = %#v (as slice %v), want [alpha]", step, stored.Properties[entityCollectionsKey], gotCols)
		}
	}

	assertAlphaSeesOsprey("initial")

	// Caller metadata with various string shapes under "collections" and no chunk_ids.
	for _, val := range []string{"notes", "alpha", `["alpha"]`} {
		if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{
			Entities: []ToolEntityInput{{
				Name:     "Osprey Bay",
				Metadata: map[string]string{"collections": val},
			}},
		}); err != nil {
			t.Fatalf("upsert_entities (%q): %v", val, err)
		}
		assertAlphaSeesOsprey("upsert_entities no chunk (" + val + ")")
	}

	// Unstored chunk ID only (not in embeddings).
	if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{
		Entities: []ToolEntityInput{{
			Name:     "Osprey Bay",
			ChunkIDs: []string{"chunk:unstored:000"},
			Metadata: map[string]string{"collections": "notes"},
		}},
	}); err != nil {
		t.Fatalf("upsert_entities unstored chunk: %v", err)
	}
	assertAlphaSeesOsprey("upsert_entities unstored chunk")

	// SaveMemory with entities carrying "collections" metadata (memory node is not a knowledge chunk).
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m1",
		UserID:   "owner",
		Content:  "Remember Osprey Bay.",
		Entities: []ToolEntityInput{{
			Name:     "Osprey Bay",
			Metadata: map[string]string{"collections": "notes"},
		}},
	}); err != nil {
		t.Fatalf("SaveMemory: %v", err)
	}
	assertAlphaSeesOsprey("SaveMemory")

	// First-time entity write with no stored chunk drops caller's "collections" metadata.
	if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{
		Entities: []ToolEntityInput{{
			Name:     "Fresh Harbor",
			Type:     "place",
			Metadata: map[string]string{"collections": "notes"},
		}},
	}); err != nil {
		t.Fatalf("upsert_entities fresh: %v", err)
	}
	fresh, err := db.Graph().GetNode(ctx, EntityNodeID("Fresh Harbor"))
	if err != nil {
		t.Fatalf("GetNode fresh: %v", err)
	}
	if raw, exists := fresh.Properties[entityCollectionsKey]; exists {
		t.Fatalf("fresh entity with no stored chunk kept collections=%#v, want absent", raw)
	}
}

func TestMergeEntityCollectionsEmptyCollectionPreservesPriorAndDropsCallerKey(t *testing.T) {
	existing := &graph.GraphNode{
		ID:       EntityNodeID("Osprey Bay"),
		NodeType: "place",
		Properties: map[string]any{
			entityCollectionsKey:     []string{"alpha"},
			entityCollectionTypesKey: map[string]string{"alpha": "place"},
		},
	}
	incomingExisting := &graph.GraphNode{
		ID:       EntityNodeID("Osprey Bay"),
		NodeType: "vessel",
		Properties: map[string]any{
			entityCollectionsKey:     "notes",
			entityCollectionTypesKey: "notes",
		},
	}
	incomingFresh := &graph.GraphNode{
		ID:       EntityNodeID("Fresh Point"),
		NodeType: "place",
		Properties: map[string]any{
			entityCollectionsKey:     "notes",
			entityCollectionTypesKey: "notes",
		},
	}
	nilProps := &graph.GraphNode{
		ID:       EntityNodeID("Nil Props"),
		NodeType: "place",
	}

	mergeEntityCollections(
		[]*graph.GraphNode{incomingExisting, incomingFresh, nilProps},
		map[string]*graph.GraphNode{existing.ID: existing},
		"",
		nil,
	)

	if got := toStringSlice(incomingExisting.Properties[entityCollectionsKey]); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("existing node collections = %#v, want [alpha]", incomingExisting.Properties[entityCollectionsKey])
	}
	if got := collectionTypesOf(incomingExisting); len(got) != 1 || got["alpha"] != "place" {
		t.Fatalf("existing node collection_types = %#v, want alpha:place", got)
	}
	if _, ok := incomingFresh.Properties[entityCollectionsKey]; ok {
		t.Fatalf("fresh node kept collections = %#v", incomingFresh.Properties[entityCollectionsKey])
	}
	if _, ok := incomingFresh.Properties[entityCollectionTypesKey]; ok {
		t.Fatalf("fresh node kept collection_types = %#v", incomingFresh.Properties[entityCollectionTypesKey])
	}
	if nilProps.Properties == nil {
		t.Fatal("nilProps.Properties should be initialized")
	}

	// Verify mergeMentionCollections handles nil Properties safely too.
	mentionNil := &graph.GraphNode{ID: EntityNodeID("Mention Nil"), NodeType: "place"}
	mergeMentionCollections([]*graph.GraphNode{mentionNil}, nil, nil, nil, nil)
	if mentionNil.Properties == nil {
		t.Fatal("mentionNil.Properties should be initialized")
	}
}
