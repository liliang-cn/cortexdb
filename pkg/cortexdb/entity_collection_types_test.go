package cortexdb

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// scopeOf is a caller confined to the named collections, with no memory.
func scopeOf(collections ...string) context.Context {
	return WithCallerScope(context.Background(), CallerScope{Key: strings.Join(collections, "+"), Knowledge: func(c string) bool {
		for _, allowed := range collections {
			if c == allowed {
				return true
			}
		}
		return false
	}})
}

// servedType is the type get_nodes serves the entity with under ctx, and
// fails when it is not served.
func servedType(t *testing.T, ctx context.Context, db *DB, name string) string {
	t.Helper()
	out, err := db.GraphRAGTools().GetNodes(ctx, ToolGetNodesRequest{NodeIDs: []string{EntityNodeID(name)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Nodes) != 1 {
		t.Fatalf("get_nodes serves %d nodes for %s, want one", len(out.Nodes), name)
	}
	return out.Nodes[0].NodeType
}

// storedType is the type the store holds for the entity.
func storedType(t *testing.T, db *DB, name string) string {
	t.Helper()
	node, err := db.Graph().GetNode(context.Background(), EntityNodeID(name))
	if err != nil {
		t.Fatal(err)
	}
	return node.NodeType
}

// Under a knowledge rule an entity is served with the type a collection
// the caller may read gave it, whichever collection wrote last: alpha
// reads Osprey Bay as the place it wrote, beta as its acquisition target,
// and without a scope the stored type is the last writer's. Every read
// path that serves entities through the scope serves that type.
func TestUnderACallerScopeAnEntityIsServedTheTypeItsCollectionGaveIt(t *testing.T) {
	db := ospreyBrain(t, true)
	if got := storedType(t, db, "Osprey Bay"); got != "acquisition_target" {
		t.Fatalf("the stored type is %q, want beta's, the last write", got)
	}
	if got := servedType(t, context.Background(), db, "Osprey Bay"); got != "acquisition_target" {
		t.Fatalf("without a scope Osprey Bay is served as %q, want the stored type", got)
	}
	for collection, want := range map[string]string{"alpha": "place", "beta": "acquisition_target"} {
		if got := servedType(t, scopeOf(collection), db, "Osprey Bay"); got != want {
			t.Errorf("under %s's scope get_nodes serves Osprey Bay as %q, want %q", collection, got, want)
		}
	}
	alpha := scopeOf("alpha")
	seed := graphChunkNodeID("t1", 0)
	expanded, err := db.GraphRAGTools().ExpandGraph(alpha, ToolExpandGraphRequest{NodeIDs: []string{seed}})
	if err != nil {
		t.Fatal(err)
	}
	neighbors, err := db.KnowledgeMemory().Neighbors(alpha, KnowledgeMemoryNeighborsRequest{NodeID: seed})
	if err != nil {
		t.Fatal(err)
	}
	found, err := db.GraphRAGTools().FindNodes(alpha, ToolFindNodesRequest{Names: []string{"osprey bay"}})
	if err != nil {
		t.Fatal(err)
	}
	var matched []*graph.GraphNode
	for _, m := range found.Matches {
		matched = append(matched, m.Nodes...)
	}
	for name, nodes := range map[string][]*graph.GraphNode{"expand_graph": expanded.Nodes, "knowledge_memory_neighbors": neighbors.Neighbors, "find_nodes": matched} {
		served := false
		for _, node := range nodes {
			if node.ID == EntityNodeID("Osprey Bay") {
				served = true
				if node.NodeType != "place" {
					t.Errorf("under alpha's scope %s serves Osprey Bay as %q, want place", name, node.NodeType)
				}
			}
		}
		if !served {
			t.Errorf("under alpha's scope %s does not serve Osprey Bay: %+v", name, nodes)
		}
	}
}

// A write that names no collection — a memory, or upsert_entities with
// no stored chunk — changes the stored type and not the type a
// collection gave: alpha still reads Osprey Bay as a place. A metadata
// key of the record's name does not replace the record.
func TestAWriteThatNamesNoCollectionDoesNotChangeTheServedType(t *testing.T) {
	db := ospreyBrain(t, false)
	ctx := context.Background()
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{MemoryID: "m1", UserID: "zeus", Content: "Osprey Bay is a person I know.",
		Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "person"}}}); err != nil {
		t.Fatal(err)
	}
	if got := storedType(t, db, "Osprey Bay"); got != "person" {
		t.Fatalf("the memory left the stored type %q, so the check proves nothing", got)
	}
	if got := servedType(t, scopeOf("alpha"), db, "Osprey Bay"); got != "place" {
		t.Errorf("after a memory typed it, alpha reads Osprey Bay as %q, want place", got)
	}
	if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "vessel",
		Metadata: map[string]string{"collection_types": `{"alpha":"vessel"}`}}}}); err != nil {
		t.Fatal(err)
	}
	if got := storedType(t, db, "Osprey Bay"); got != "vessel" {
		t.Fatalf("upsert_entities left the stored type %q, so the check proves nothing", got)
	}
	if got := servedType(t, scopeOf("alpha"), db, "Osprey Bay"); got != "place" {
		t.Errorf("after upsert_entities with no chunk, alpha reads Osprey Bay as %q, want place", got)
	}
}

// A write in a collection records the type it gives, in that collection
// alone, through each write that lists the collection: the knowledge
// write (SaveKnowledge) and upsert_entities naming a stored chunk. A
// write that gives the generic type does not replace a declared one, as
// it does not on the stored node (preserveDeclaredEntityTypes).
func TestAWriteInACollectionRecordsItsTypeThere(t *testing.T) {
	db := ospreyBrain(t, true)
	ctx := context.Background()
	tools := db.GraphRAGTools()
	if _, err := tools.UpsertEntities(ctx, ToolUpsertEntitiesRequest{Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "harbour", ChunkIDs: []string{graphChunkNodeID("t1", 0)}}}}); err != nil {
		t.Fatal(err)
	}
	if got := servedType(t, scopeOf("alpha"), db, "Osprey Bay"); got != "harbour" {
		t.Errorf("after upsert_entities on alpha's chunk typed it, alpha reads Osprey Bay as %q, want harbour", got)
	}
	if got := servedType(t, scopeOf("beta"), db, "Osprey Bay"); got != "acquisition_target" {
		t.Errorf("a write on alpha's chunk changed beta's type to %q", got)
	}
	for _, write := range []func() error{
		func() error {
			_, err := tools.UpsertEntities(ctx, ToolUpsertEntitiesRequest{Entities: []ToolEntityInput{{Name: "Osprey Bay", ChunkIDs: []string{graphChunkNodeID("t1", 0)}}}})
			return err
		},
		func() error {
			// A metadata key of the record's name does not replace it.
			_, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "t3", Collection: "alpha", Content: "osprey bay again.",
				Entities: []ToolEntityInput{{Name: "Osprey Bay", ChunkIDs: []string{graphChunkNodeID("t3", 0)}, Metadata: map[string]string{"collection_types": "x"}}}})
			return err
		},
	} {
		if err := write(); err != nil {
			t.Fatal(err)
		}
		if got := servedType(t, scopeOf("alpha"), db, "Osprey Bay"); got != "harbour" {
			t.Errorf("a write with no type replaced alpha's declared type: %q", got)
		}
	}
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "g1", Collection: "gamma", Content: "osprey bay, seen from gamma.",
		Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "landmark", ChunkIDs: []string{graphChunkNodeID("g1", 0)}}}}); err != nil {
		t.Fatal(err)
	}
	if got := servedType(t, scopeOf("gamma"), db, "Osprey Bay"); got != "landmark" {
		t.Errorf("SaveKnowledge in gamma recorded %q, want landmark", got)
	}
}

// An entry under an alias changes nothing the entity says
// (keepCanonicalIdentity), and so records no type either: written on
// alpha's chunk under an alias, it leaves alpha's type as it was, and
// does not record for alpha the stored type beta gave.
func TestAnEntryUnderAnAliasRecordsNoType(t *testing.T) {
	db := ospreyBrain(t, true)
	ctx := context.Background()
	node, err := db.Graph().GetNode(ctx, EntityNodeID("Osprey Bay"))
	if err != nil {
		t.Fatal(err)
	}
	node.Properties["aliases"] = []string{"Osprey Haven"}
	if err := db.Graph().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{Entities: []ToolEntityInput{{Name: "Osprey Haven", Type: "harbour", ChunkIDs: []string{graphChunkNodeID("t1", 0)}}}}); err != nil {
		t.Fatal(err)
	}
	if got := servedType(t, scopeOf("alpha"), db, "Osprey Bay"); got != "place" {
		t.Errorf("an entry under an alias on alpha's chunk left alpha reading Osprey Bay as %q, want place", got)
	}
}

// A caller that may read several collections is served the type of the
// first of them by name that declares one, and the generic type only
// when none does. The order does not depend on which collection wrote
// last.
func TestUnderAScopeOfSeveralCollectionsTheFirstDeclaredTypeIsServed(t *testing.T) {
	db := ospreyBrain(t, true)
	if got := servedType(t, scopeOf("alpha", "beta"), db, "Osprey Bay"); got != "place" {
		t.Errorf("under alpha and beta Osprey Bay is served as %q, want alpha's place", got)
	}
	if _, err := db.SaveKnowledge(context.Background(), KnowledgeSaveRequest{KnowledgeID: "a0", Collection: "aardvark", Content: "osprey bay, from aardvark.",
		Entities: []ToolEntityInput{{Name: "Osprey Bay", ChunkIDs: []string{graphChunkNodeID("a0", 0)}}}}); err != nil {
		t.Fatal(err)
	}
	if got := servedType(t, scopeOf("aardvark"), db, "Osprey Bay"); got != genericEntityNodeType {
		t.Fatalf("aardvark's write recorded %q, want the generic type", got)
	}
	if got := servedType(t, scopeOf("aardvark", "beta"), db, "Osprey Bay"); got != "acquisition_target" {
		t.Errorf("under aardvark and beta Osprey Bay is served as %q, want beta's declared type before aardvark's generic one", got)
	}
}

// An entity that lists a permitted collection and records no type for it
// — written before the record existed — is served without a type, as
// before. A write that lists no collection does not leave its own value
// under the record's key: the key holds only what the writes of a
// collection recorded.
func TestAnEntityWithNoRecordedTypeIsServedWithoutOne(t *testing.T) {
	db := ospreyBrain(t, false)
	ctx := context.Background()
	node, err := db.Graph().GetNode(ctx, EntityNodeID("Osprey Bay"))
	if err != nil {
		t.Fatal(err)
	}
	delete(node.Properties, "collection_types")
	if err := db.Graph().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if got := servedType(t, scopeOf("alpha"), db, "Osprey Bay"); got != "" {
		t.Errorf("an entity with no recorded type is served as %q", got)
	}
	if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "vessel",
		Metadata: map[string]string{"collection_types": "alpha"}}}}); err != nil {
		t.Fatal(err)
	}
	stored, err := db.Graph().GetNode(ctx, EntityNodeID("Osprey Bay"))
	if err != nil {
		t.Fatal(err)
	}
	if record, kept := stored.Properties["collection_types"]; kept {
		t.Errorf("upsert_entities with no chunk stored %v under the record's key", record)
	}
}

// The record is read as the store returns it, a JSON object, and as a
// write leaves it on the node; anything else is no record.
func TestCollectionTypesOfReadsTheRecordInEitherShape(t *testing.T) {
	for name, record := range map[string]any{
		"as written": map[string]string{"alpha": "place"},
		"as stored":  map[string]any{"alpha": "place", "beta": 7},
	} {
		got := collectionTypesOf(&graph.GraphNode{Properties: map[string]any{"collection_types": record}})
		if len(got) != 1 || got["alpha"] != "place" {
			t.Errorf("%s: read %v, want alpha's place alone", name, got)
		}
	}
	if got := collectionTypesOf(&graph.GraphNode{Properties: map[string]any{"collection_types": `{"alpha":"place"}`}}); len(got) != 0 {
		t.Errorf("a string under the key reads as the record %v", got)
	}
}

// A node the scope hides has no type a walk could filter it on.
func TestServedTypeOfGivesNoTypeToAHiddenNode(t *testing.T) {
	db := ospreyBrain(t, false)
	node := &graph.GraphNode{ID: EntityNodeID("Beta Only"), NodeType: "place", Properties: map[string]any{
		"collections": []string{"beta"}, "collection_types": map[string]string{"beta": "place"}}}
	if got := db.servedTypeOf(scopeOf("alpha"))(node); got != "" {
		t.Errorf("alpha's walk filters beta's entity on the type %q", got)
	}
	if got := db.servedTypeOf(scopeOf("beta"))(node); got != "place" {
		t.Errorf("beta's walk filters its entity on %q, want place", got)
	}
	if db.servedTypeOf(context.Background()) != nil {
		t.Error("without a knowledge rule a walk does not filter on the stored type")
	}
}

// The node types of an expand_graph boundary are of the same class as
// node_types: under a knowledge rule they read the type a permitted
// collection gave, so beta's write does not change where alpha's walk
// stops or what it leaves out, and alpha's own type does.
func TestUnderACallerScopeABoundaryReadsTheCollectionType(t *testing.T) {
	alpha := scopeOf("alpha")
	seed := graphChunkNodeID("t1", 0)
	beyond := graphChunkNodeID("t4", 0)
	osprey := EntityNodeID("Osprey Bay")
	reached := map[bool]map[string]map[string]bool{}
	for _, retyped := range []bool{false, true} {
		db := ospreyBrain(t, false)
		docs := []KnowledgeSaveRequest{{KnowledgeID: "t4", Collection: "alpha", Content: "osprey bay has a second alpha store.",
			Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "place", ChunkIDs: []string{beyond}}}}}
		if retyped {
			docs = append(docs, KnowledgeSaveRequest{KnowledgeID: "t2", Collection: "beta", Content: "osprey bay is for sale.",
				Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "acquisition_target", ChunkIDs: []string{graphChunkNodeID("t2", 0)}}}})
		}
		for _, doc := range docs {
			if _, err := db.SaveKnowledge(context.Background(), doc); err != nil {
				t.Fatal(err)
			}
		}
		if got, want := storedType(t, db, "Osprey Bay"), map[bool]string{false: "place", true: "acquisition_target"}[retyped]; got != want {
			t.Fatalf("beta retyped %v: the stored type is %q, want %q", retyped, got, want)
		}
		reached[retyped] = map[string]map[string]bool{}
		for _, nodeType := range []string{"place", "acquisition_target"} {
			for kind, boundary := range map[string]*GraphBoundary{
				"stop":    {StopNodeTypes: []string{nodeType}},
				"exclude": {ExcludeNodeTypes: []string{nodeType}},
			} {
				out, err := db.GraphRAGTools().ExpandGraph(alpha, ToolExpandGraphRequest{NodeIDs: []string{seed}, MaxHops: 2, Boundary: boundary})
				if err != nil {
					t.Fatal(err)
				}
				ids := map[string]bool{}
				for _, node := range out.Nodes {
					ids[node.ID] = true
				}
				label := kind + " " + nodeType
				reached[retyped][label] = map[string]bool{"osprey": ids[osprey], "beyond": ids[beyond]}
			}
		}
	}
	for label, want := range map[string]map[string]bool{
		"stop place":                 {"osprey": true, "beyond": false},
		"stop acquisition_target":    {"osprey": true, "beyond": true},
		"exclude place":              {"osprey": false, "beyond": false},
		"exclude acquisition_target": {"osprey": true, "beyond": true},
	} {
		for _, retyped := range []bool{false, true} {
			got := reached[retyped][label]
			if got["osprey"] != want["osprey"] || got["beyond"] != want["beyond"] {
				t.Errorf("boundary %s, beta retyped %v: alpha reaches %v, want %v", label, retyped, got, want)
			}
		}
	}
}

// Extraction types an entity "entity" and then keeps the stored declared
// type on the node (preserveDeclaredEntityTypes). The record takes the
// type the write gave, not the stored one, which beta may have declared:
// a plain text alpha saves keeps alpha's own type, and a first mention in
// alpha by extraction records the generic type, not beta's.
func TestAnExtractedMentionRecordsTheGenericTypeNotTheStoredOne(t *testing.T) {
	ctx := context.Background()
	text := KnowledgeSaveRequest{KnowledgeID: "t5", Collection: "alpha", Content: "Osprey Bay hosts the Alpha Fair every spring."}
	db := ospreyBrain(t, true)
	if _, err := db.SaveKnowledge(ctx, text); err != nil {
		t.Fatal(err)
	}
	if got := storedType(t, db, "Osprey Bay"); got != "acquisition_target" {
		t.Fatalf("the extraction left the stored type %q, want beta's kept, so the check proves nothing", got)
	}
	for collection, want := range map[string]string{"alpha": "place", "beta": "acquisition_target"} {
		if got := servedType(t, scopeOf(collection), db, "Osprey Bay"); got != want {
			t.Errorf("after alpha's plain text, %s reads Osprey Bay as %q, want %q", collection, got, want)
		}
	}
	first := scopedGraphBrain(t)
	if _, err := first.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "t2", Collection: "beta", Content: "osprey bay is for sale.",
		Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "acquisition_target", ChunkIDs: []string{graphChunkNodeID("t2", 0)}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.SaveKnowledge(ctx, text); err != nil {
		t.Fatal(err)
	}
	if got := servedType(t, scopeOf("alpha"), first, "Osprey Bay"); got != genericEntityNodeType {
		t.Errorf("alpha's first mention by extraction is served as %q, want the generic type", got)
	}
}

// A boundary's property_equals reads the node as the caller is served it:
// under a knowledge rule, an entity's stored type, description and record
// are the last writer's, and matching on them would tell alpha what beta
// wrote. Under alpha's scope the right value and a wrong one give the same
// answer, with or without require_properties; without a scope they do not.
func TestUnderACallerScopeABoundaryMatchesTheServedProperties(t *testing.T) {
	db := scopedGraphBrain(t)
	seed := graphChunkNodeID("a1", 0)
	kv := EntityNodeID("Kestrel Vale")
	reaches := func(ctx context.Context, key, value string, require bool) bool {
		t.Helper()
		out, err := db.GraphRAGTools().ExpandGraph(ctx, ToolExpandGraphRequest{NodeIDs: []string{seed},
			Boundary: &GraphBoundary{PropertyEquals: map[string]string{key: value}, RequireProperties: require}})
		if err != nil {
			t.Fatal(err)
		}
		for _, node := range out.Nodes {
			if node.ID == kv {
				return true
			}
		}
		return false
	}
	beta := "beta-only description BETADESC"
	if reaches(context.Background(), "description", beta, true) == reaches(context.Background(), "description", "wrong guess", true) {
		t.Fatal("without a scope property_equals on the stored description does not tell a right guess from a wrong one, so the check proves nothing")
	}
	alpha := WithCallerScope(context.Background(), alphaScope())
	for key, value := range map[string]string{"description": beta, "collection_types": "map[alpha:entity beta:entity]", "collections": "[alpha beta]", "type": genericEntityNodeType} {
		for _, require := range []bool{false, true} {
			if right, wrong := reaches(alpha, key, value, require), reaches(alpha, key, "wrong guess", require); right != wrong {
				t.Errorf("under alpha's scope property_equals %s (require_properties %v) reaches Kestrel Vale %v for the stored value and %v for a wrong one", key, require, right, wrong)
			}
		}
	}
	if !reaches(alpha, "name", "Kestrel Vale", true) {
		t.Error("under alpha's scope property_equals on the served name does not reach Kestrel Vale")
	}
}

// The generic type of a collection the caller may not read is not served
// either: alpha lists the entity with no type of its own, beta recorded
// the generic one.
func TestAnUnpermittedGenericTypeIsNotServed(t *testing.T) {
	db := ospreyBrain(t, false)
	ctx := context.Background()
	node, err := db.Graph().GetNode(ctx, EntityNodeID("Osprey Bay"))
	if err != nil {
		t.Fatal(err)
	}
	node.Properties["collections"] = []string{"alpha", "beta"}
	node.Properties["collection_types"] = map[string]string{"beta": genericEntityNodeType}
	if err := db.Graph().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if got := servedType(t, scopeOf("alpha"), db, "Osprey Bay"); got != "" {
		t.Errorf("alpha is served beta's generic type: %q", got)
	}
}

// A write with no type records nothing and keeps what the collection
// recorded.
func TestAWriteWithNoTypeRecordsNothing(t *testing.T) {
	node := &graph.GraphNode{Properties: map[string]any{}}
	was := &graph.GraphNode{Properties: map[string]any{"collection_types": map[string]any{"alpha": "place"}}}
	recordCollectionTypes(node, was, []string{"alpha", "gamma"}, "")
	if got := collectionTypesOf(node); len(got) != 1 || got["alpha"] != "place" {
		t.Errorf("a write with no type recorded %v", got)
	}
}

// Extraction reports a failed embedding and a failed read of the stored
// types, and writes nothing.
func TestExtractedEntityArtifactsReportTheirFailures(t *testing.T) {
	db := ospreyBrain(t, false)
	texts := map[string]GraphEntity{EntityNodeID("Osprey Bay"): {Name: "Osprey Bay", Type: genericEntityNodeType}}
	vectors := func(_ context.Context, names []string) ([][]float32, error) {
		return make([][]float32, len(names)), nil
	}
	broken := func(context.Context, []string) ([][]float32, error) { return nil, errors.New("embedder down") }
	if _, _, _, _, _, _, err := db.buildExtractedEntityArtifacts(context.Background(), texts, nil, nil, broken); err == nil || !strings.Contains(err.Error(), "embedder down") {
		t.Errorf("a failed embedding gives %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, _, _, _, err := db.buildExtractedEntityArtifacts(cancelled, texts, nil, nil, vectors); err == nil || !strings.Contains(err.Error(), "check declared entity types") {
		t.Errorf("a failed read of the stored types gives %v", err)
	}
}

// The written type is recorded on every path that extracts: knowledge_save
// without an embedder and with one, and the caption of a media ingest on
// both. Alpha declared Osprey Bay a place, beta then an acquisition target,
// and alpha's mention by extraction keeps alpha's place; a first mention
// in alpha after beta's declaration records the generic type.
func TestAnExtractedMentionOnEveryPathRecordsTheWrittenType(t *testing.T) {
	ctx := context.Background()
	text := "Osprey Bay hosts the Alpha Fair every spring."
	mentions := map[string]func(db *DB) error{
		"knowledge_save": func(db *DB) error {
			_, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{KnowledgeID: "t5", Collection: "alpha", Content: text})
			return err
		},
		"ingest_media caption": func(db *DB) error {
			_, err := db.GraphRAGTools().IngestMedia(ctx, ToolIngestMediaRequest{DocumentID: "m5", Collection: "alpha", MediaType: "image/png", Bytes: []byte("png " + text), Caption: text})
			return err
		},
	}
	declare := map[string]KnowledgeSaveRequest{
		"alpha": {KnowledgeID: "t1", Collection: "alpha", Content: "osprey bay holds the alpha store.",
			Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "place", ChunkIDs: []string{graphChunkNodeID("t1", 0)}}}},
		"beta": {KnowledgeID: "t2", Collection: "beta", Content: "osprey bay is for sale.",
			Entities: []ToolEntityInput{{Name: "Osprey Bay", Type: "acquisition_target", ChunkIDs: []string{graphChunkNodeID("t2", 0)}}}},
	}
	for _, embedded := range []bool{false, true} {
		for path, mention := range mentions {
			for _, order := range [][]string{{"alpha", "beta"}, {"beta"}} {
				var opts []Option
				if embedded {
					opts = append(opts, WithEmbedder(NewMockEmbedder(8)))
				}
				db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "extract.db")), opts...)
				if err != nil {
					t.Fatal(err)
				}
				for _, collection := range order {
					if _, err := db.SaveKnowledge(ctx, declare[collection]); err != nil {
						t.Fatal(err)
					}
				}
				if err := mention(db); err != nil {
					t.Fatal(err)
				}
				want := map[bool]string{true: "place", false: genericEntityNodeType}[order[0] == "alpha"]
				if got := servedType(t, scopeOf("alpha"), db, "Osprey Bay"); got != want {
					t.Errorf("%s, embedder %v, declared by %v: alpha reads Osprey Bay as %q, want %q", path, embedded, order, got, want)
				}
				_ = db.Close()
			}
		}
	}
}
