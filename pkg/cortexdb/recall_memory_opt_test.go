package cortexdb

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func TestLexicalGraphAliasCacheConsecutiveCallsAndInvalidation(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "alias_cache.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:  "m-sds",
		Scope:     MemoryScopeGlobal,
		Content:   "SDS was renamed to Haify.",
		Entities:  []ToolEntityInput{{Name: "SDS"}, {Name: "Haify"}},
		Relations: []ToolRelationInput{{From: "SDS", Type: "renamed_to", To: "Haify"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m-acme",
		Scope:    MemoryScopeGlobal,
		Content:  "Acme Corp and ACME Ltd merged.",
		Entities: []ToolEntityInput{{Name: "Acme Corp"}, {Name: "ACME Ltd"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GraphRAGTools().MergeEntities(ctx, ToolMergeEntitiesRequest{
		Canonical: "Acme Corp",
		Aliases:   []string{"ACME Ltd"},
	}); err != nil {
		t.Fatal(err)
	}

	// Regression for #304: 3 consecutive calls with NO graph mutation must all
	// return the cached aliases instead of returning nil on call 2+.
	for call := 1; call <= 3; call++ {
		gotSDS := db.expandLexicalGraphAliases(ctx, "SDS failover quorum", nil, nil)
		if !slices.Contains(gotSDS, "Haify") {
			t.Fatalf("call %d: expandLexicalGraphAliases(SDS) = %v, want Haify", call, gotSDS)
		}
		gotAcme := db.expandLexicalGraphAliases(ctx, "ACME Ltd billing", nil, nil)
		if !slices.Contains(gotAcme, "Acme Corp") {
			t.Fatalf("call %d: expandLexicalGraphAliases(ACME Ltd) = %v, want Acme Corp", call, gotAcme)
		}
	}

	// Verify the equivalence edge query uses idx_edges_type_lower in SQLite.
	planRows, err := db.query(ctx, `EXPLAIN QUERY PLAN
		SELECT e.from_node_id, COALESCE(nf.content, ''), e.to_node_id, COALESCE(nt.content, '')
		FROM graph_edges e
		LEFT JOIN graph_nodes nf ON nf.id = e.from_node_id
		LEFT JOIN graph_nodes nt ON nt.id = e.to_node_id
		WHERE LOWER(e.edge_type) IN ('renamed_to', 'same_as', 'alias_of', 'aka', 'also_known_as')`)
	if err != nil {
		t.Fatal(err)
	}
	var planLines []string
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			_ = planRows.Close()
			t.Fatal(err)
		}
		planLines = append(planLines, detail)
	}
	_ = planRows.Close()
	if planText := strings.Join(planLines, "\n"); !strings.Contains(planText, "idx_edges_type_lower") {
		t.Fatalf("expected idx_edges_type_lower in query plan, got:\n%s", planText)
	}
	// Verify adding idx_edges_type_lower does not introduce any redundant plain index.
	if redundant := redundantIndexes(plainIndexes(t, db.SQL())); len(redundant) > 0 {
		t.Fatalf("unexpected redundant plain indexes after alias index creation:\n%s", strings.Join(redundant, "\n"))
	}

	// Graph mutation must invalidate the in-memory pointer cache.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:  "m-aka",
		Scope:     MemoryScopeGlobal,
		Content:   "Haify is also known as HaifyDB.",
		Entities:  []ToolEntityInput{{Name: "Haify"}, {Name: "HaifyDB"}},
		Relations: []ToolRelationInput{{From: "Haify", Type: "aka", To: "HaifyDB"}},
	}); err != nil {
		t.Fatal(err)
	}
	gotHaify := db.expandLexicalGraphAliases(ctx, "Haify storage", nil, nil)
	if !slices.Contains(gotHaify, "HaifyDB") || !slices.Contains(gotHaify, "SDS") {
		t.Fatalf("after mutation: expandLexicalGraphAliases(Haify) = %v, want HaifyDB and SDS", gotHaify)
	}
}

func TestSaveMemorySupersedesClosesAtTextInferredEventTime(t *testing.T) {
	ctx := context.Background()
	db := openTemporalMemoryTestDB(t)

	day1 := time.Now().UTC().AddDate(0, 0, -2)
	day2 := time.Now().UTC().AddDate(0, 0, -1)
	day1Date := day1.Format("2006-01-02")
	day2Date := day2.Format("2006-01-02")
	day1RFC := day1Date + "T00:00:00Z"
	day2RFC := day2Date + "T00:00:00Z"

	// Day 1: no explicit ValidFrom — inferred from content as day1 00:00:00Z.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-inferred-1",
		Scope:    MemoryScopeGlobal,
		Content:  fmt.Sprintf("On %s, CortexDB primary runs on node-b.", day1Date),
		Entities: []ToolEntityInput{
			{Name: "CortexDB", Type: "service"},
			{Name: "node-b", Type: "host"},
		},
		Relations: []ToolRelationInput{
			{From: "CortexDB", Type: "runs_on", To: "node-b"},
		},
	}); err != nil {
		t.Fatalf("save day1: %v", err)
	}

	// Regression for #305: Day 2 has NO explicit ValidFrom; statedEventTime infers
	// day2 00:00:00Z inside saveMemoryGraphWithStats and must pass it to
	// closeSupersededMemoryEdges so node-b closes at day2 00:00:00Z instead of now().
	resp2, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-inferred-2",
		Scope:      MemoryScopeGlobal,
		Content:    fmt.Sprintf("On %s, CortexDB primary switched to node-e.", day2Date),
		Supersedes: []string{"mem-inferred-1"},
		Entities: []ToolEntityInput{
			{Name: "CortexDB", Type: "service"},
			{Name: "node-e", Type: "host"},
		},
		Relations: []ToolRelationInput{
			{From: "CortexDB", Type: "runs_on", To: "node-e"},
		},
	})
	if err != nil {
		t.Fatalf("save day2: %v", err)
	}
	if resp2.GraphSync == nil || resp2.GraphSync.SupersededEdgesClosed != 1 {
		t.Fatalf("expected SupersededEdgesClosed=1, got %+v", resp2.GraphSync)
	}

	edges, err := db.Graph().GetEdges(ctx, "entity:cortexdb", "out")
	if err != nil {
		t.Fatalf("get edges: %v", err)
	}
	byTarget := map[string]map[string]any{}
	for _, e := range edges {
		if e.EdgeType == "runs_on" {
			byTarget[e.ToNodeID] = e.Properties
		}
	}
	oldProps := byTarget["entity:node_b"]
	if oldProps == nil {
		t.Fatalf("missing closed runs_on -> node_b edge")
	}
	if got := oldProps[EventValidFromKey]; got != day1RFC {
		t.Errorf("node-b valid_from = %v, want %s", got, day1RFC)
	}
	if got := oldProps[EventValidToKey]; got != day2RFC {
		t.Errorf("node-b valid_to = %v, want text-inferred %s (not now())", got, day2RFC)
	}
	newProps := byTarget["entity:node_e"]
	if newProps == nil {
		t.Fatalf("missing active runs_on -> node_e edge")
	}
	if got := newProps[EventValidFromKey]; got != day2RFC {
		t.Errorf("node-e valid_from = %v, want %s", got, day2RFC)
	}

	health, err := db.GraphHealth(ctx, GraphHealthOptions{SingleValued: []string{"runs_on"}})
	if err != nil {
		t.Fatalf("graph health: %v", err)
	}
	if health.Temporal.Alert || len(health.Temporal.Violations) != 0 {
		t.Fatalf("expected zero single-valued temporal overlap violations, got %+v", health.Temporal)
	}
}

func TestSaveMemorySupersedesFallbackWithoutMentions(t *testing.T) {
	ctx := context.Background()
	db := openTemporalMemoryTestDB(t)

	// Pre-create entities so a memory can save a relation without passing Entities.
	if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{
		Entities: []ToolEntityInput{{Name: "AlphaSvc"}, {Name: "BetaDB"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:  "mem-no-mentions-1",
		Scope:     MemoryScopeGlobal,
		Content:   "AlphaSvc uses BetaDB.",
		Relations: []ToolRelationInput{{From: "AlphaSvc", Type: "uses", To: "BetaDB", ValidFrom: time.Now().UTC().AddDate(0, 0, -5).Format("2006-01-02")}},
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-no-mentions-2",
		Scope:      MemoryScopeGlobal,
		Content:    "AlphaSvc stopped using BetaDB.",
		Supersedes: []string{"mem-no-mentions-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GraphSync == nil || resp.GraphSync.SupersededEdgesClosed != 1 {
		t.Fatalf("expected mentionless fallback to close 1 edge, got %+v", resp.GraphSync)
	}
}

func TestSaveMemorySupersedesPartialMentionsClosesRelation(t *testing.T) {
	ctx := context.Background()
	db := openTemporalMemoryTestDB(t)

	// Pre-create Gateway and Nomad so a memory can write a relation between them
	// while only listing Alice in Entities.
	if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{
		Entities: []ToolEntityInput{{Name: "Gateway"}, {Name: "Nomad"}},
	}); err != nil {
		t.Fatal(err)
	}

	validFrom := time.Now().UTC().AddDate(0, 0, -5).Format("2006-01-02")

	// Case A: Newly saved memory with Entities:[Alice] + Relations:[Gateway runs_on Nomad].
	// saveMemoryGraphWithStats must write mentions edges for Gateway and Nomad too,
	// and superseding must close Gateway runs_on Nomad.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:  "mem-partial-1",
		Scope:     MemoryScopeGlobal,
		Content:   "Alice noted Gateway runs on Nomad.",
		Entities:  []ToolEntityInput{{Name: "Alice"}},
		Relations: []ToolRelationInput{{From: "Gateway", Type: "runs_on", To: "Nomad", ValidFrom: validFrom}},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify relation endpoints were linked via mentions.
	memEdges, err := db.Graph().GetEdges(ctx, memoryGraphNodeID("mem-partial-1"), "out")
	if err != nil {
		t.Fatal(err)
	}
	mentioned := make(map[string]bool)
	for _, e := range memEdges {
		if e.EdgeType == "mentions" {
			mentioned[e.ToNodeID] = true
		}
	}
	for _, want := range []string{"entity:alice", "entity:gateway", "entity:nomad"} {
		if !mentioned[want] {
			t.Fatalf("expected memory:mem-partial-1 to mention %s, got %v", want, mentioned)
		}
	}

	respA, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-partial-2",
		Scope:      MemoryScopeGlobal,
		Content:    "Gateway migrated off Nomad.",
		Supersedes: []string{"mem-partial-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if respA.GraphSync == nil || respA.GraphSync.SupersededEdgesClosed != 1 {
		t.Fatalf("case A: expected SupersededEdgesClosed=1, got %+v", respA.GraphSync)
	}
	gwEdges, err := db.Graph().GetEdges(ctx, "entity:gateway", "out")
	if err != nil {
		t.Fatal(err)
	}
	var closedRunsOn bool
	for _, e := range gwEdges {
		if e.EdgeType == "runs_on" && e.ToNodeID == "entity:nomad" {
			if vt, _ := e.Properties[EventValidToKey].(string); vt != "" {
				closedRunsOn = true
			}
		}
	}
	if !closedRunsOn {
		t.Fatalf("case A: expected Gateway runs_on Nomad edge to be closed with valid_to")
	}

	// Case B: Legacy persisted memory that ONLY has mentions to Alice (no mentions
	// to Gateway/Nomad) yet owns Gateway depends_on Nomad in chunk_ids.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:  "mem-legacy-partial-1",
		Scope:     MemoryScopeGlobal,
		Content:   "Alice noted Gateway depends on Nomad.",
		Entities:  []ToolEntityInput{{Name: "Alice"}},
		Relations: []ToolRelationInput{{From: "Gateway", Type: "depends_on", To: "Nomad", ValidFrom: validFrom}},
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate legacy DB state by removing the relation-endpoint mentions while
	// keeping memory:mem-legacy-partial-1 --mentions--> entity:alice intact.
	if _, err := db.SQL().Exec(
		`DELETE FROM graph_edges WHERE from_node_id = ? AND edge_type = 'mentions' AND to_node_id IN ('entity:gateway', 'entity:nomad')`,
		memoryGraphNodeID("mem-legacy-partial-1"),
	); err != nil {
		t.Fatal(err)
	}
	respB, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-legacy-partial-2",
		Scope:      MemoryScopeGlobal,
		Content:    "Gateway no longer depends on Nomad.",
		Supersedes: []string{"mem-legacy-partial-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if respB.GraphSync == nil || respB.GraphSync.SupersededEdgesClosed != 1 {
		t.Fatalf("case B (legacy partial mentions): expected SupersededEdgesClosed=1, got %+v", respB.GraphSync)
	}
	gwEdges, err = db.Graph().GetEdges(ctx, "entity:gateway", "out")
	if err != nil {
		t.Fatal(err)
	}
	var closedDependsOn bool
	for _, e := range gwEdges {
		if e.EdgeType == "depends_on" && e.ToNodeID == "entity:nomad" {
			if vt, _ := e.Properties[EventValidToKey].(string); vt != "" {
				closedDependsOn = true
			}
		}
	}
	if !closedDependsOn {
		t.Fatalf("case B (legacy partial mentions): expected Gateway depends_on Nomad edge to be closed")
	}
}

func TestCollectGraphFactsRespectsGraphAsOfContext(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "collect_facts_asof.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.GraphRAGTools().UpsertEntities(ctx, ToolUpsertEntitiesRequest{
		Entities: []ToolEntityInput{
			{Name: "ChronosSvc", Type: "service"},
			{Name: "HostAlpha", Type: "host"},
			{Name: "HostBeta", Type: "host"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GraphRAGTools().UpsertRelations(ctx, ToolUpsertRelationsRequest{
		Relations: []ToolRelationInput{
			{From: "ChronosSvc", Type: "runs_on", To: "HostAlpha"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	time.Sleep(15 * time.Millisecond)
	pastTime := time.Now().UTC()
	time.Sleep(15 * time.Millisecond)

	// Add a newer relation after pastTime.
	if _, err := db.GraphRAGTools().UpsertRelations(ctx, ToolUpsertRelationsRequest{
		Relations: []ToolRelationInput{
			{From: "ChronosSvc", Type: "runs_on", To: "HostBeta"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Live call sees both edges.
	liveFacts := db.KnowledgeMemory().collectGraphFacts(ctx, "ChronosSvc", []string{"ChronosSvc"}, []string{"ChronosSvc", "HostAlpha", "HostBeta"})
	if len(liveFacts) != 2 {
		t.Fatalf("live collectGraphFacts got %d facts (%+v), want 2", len(liveFacts), liveFacts)
	}

	// graph.AsOf(ctx, pastTime) with zero memoryAsOf must use the temporal path
	// and exclude HostBeta recorded after pastTime.
	asOfCtx := graph.AsOf(ctx, pastTime)
	pastFacts := db.KnowledgeMemory().collectGraphFacts(asOfCtx, "ChronosSvc", []string{"ChronosSvc"}, []string{"ChronosSvc", "HostAlpha", "HostBeta"})
	if len(pastFacts) != 1 || pastFacts[0].ObjectID != "entity:hostalpha" {
		t.Fatalf("graph.AsOf collectGraphFacts got %+v, want only HostAlpha", pastFacts)
	}

	// Recall with graph.AsOf(ctx, pastTime) directly must also respect it.
	rec, err := db.KnowledgeMemory().Recall(asOfCtx, KnowledgeMemoryRecallRequest{
		Query:         "ChronosSvc",
		Scope:         MemoryScopeGlobal,
		EntityNames:   []string{"ChronosSvc"},
		TopKMemories:  3,
		TopKKnowledge: 3,
	})
	if err != nil {
		t.Fatalf("Recall with graph.AsOf: %v", err)
	}
	if len(rec.GraphFacts) != 1 || rec.GraphFacts[0].ObjectID != "entity:hostalpha" {
		t.Fatalf("Recall(graph.AsOf) GraphFacts = %+v, want only HostAlpha", rec.GraphFacts)
	}
}

func TestCorruptMemoryMetadataSkippedInBatchRecall(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "corrupt_batch.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	for _, item := range []struct {
		id, content string
	}{
		{"m-ok-1", "OrbitalGateway routes telemetry batch one."},
		{"m-corrupt", "OrbitalGateway routes telemetry corrupt row."},
		{"m-ok-2", "OrbitalGateway routes telemetry batch two."},
	} {
		if _, err := db.SaveMemory(ctx, MemorySaveRequest{
			MemoryID: item.id,
			Scope:    MemoryScopeGlobal,
			Content:  item.content,
			Entities: []ToolEntityInput{{Name: "OrbitalGateway"}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Corrupt one row's metadata JSON directly in SQLite.
	if _, err := db.SQL().Exec(`UPDATE messages SET metadata = '{not-valid-json' WHERE id = 'm-corrupt'`); err != nil {
		t.Fatal(err)
	}

	// 1. loadMemoryRowsBatch returns the 2 healthy rows without failing the batch.
	loaded, err := db.loadMemoryRowsBatch(ctx, []string{"m-ok-1", "m-corrupt", "m-ok-2"})
	if err != nil {
		t.Fatalf("loadMemoryRowsBatch returned error: %v", err)
	}
	if len(loaded) != 2 || loaded["m-ok-1"].ID != "m-ok-1" || loaded["m-ok-2"].ID != "m-ok-2" {
		t.Fatalf("loadMemoryRowsBatch got %v, want m-ok-1 and m-ok-2", loaded)
	}

	// 2. Multi-ID GetMemory returns the 2 healthy memories and skips the corrupt row.
	getBatchResp, err := db.GetMemory(ctx, MemoryGetRequest{
		MemoryIDs: []string{"m-ok-1", "m-corrupt", "m-ok-2"},
	})
	if err != nil {
		t.Fatalf("multi-ID GetMemory failed: %v", err)
	}
	if len(getBatchResp.Memories) != 2 {
		t.Fatalf("multi-ID GetMemory returned %d memories, want 2", len(getBatchResp.Memories))
	}

	// 3. Single-ID GetMemory on the corrupt row still returns a decode error.
	if _, err := db.GetMemory(ctx, MemoryGetRequest{MemoryID: "m-corrupt"}); err == nil {
		t.Fatalf("single-ID GetMemory on corrupt row expected error, got nil")
	}

	// 4. Graph-backed memory recall skips the corrupt row and returns the other 2.
	_, bucketID, err := resolveMemoryBucket(MemoryScopeGlobal, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	hits, err := db.searchMemoryGraph(ctx, bucketID, []string{"OrbitalGateway"}, 10)
	if err != nil {
		t.Fatalf("searchMemoryGraph failed on corrupt row: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("searchMemoryGraph returned %d hits, want 2 healthy memories", len(hits))
	}
	gotIDs := []string{hits[0].Memory.ID, hits[1].Memory.ID}
	slices.Sort(gotIDs)
	if !slices.Equal(gotIDs, []string{"m-ok-1", "m-ok-2"}) {
		t.Fatalf("searchMemoryGraph IDs = %v, want [m-ok-1 m-ok-2]", gotIDs)
	}
}

type panickingEmbedder struct{}

func (panickingEmbedder) Embed(context.Context, string) ([]float32, error) {
	if strings.Contains(string(debug.Stack()), "searchMemory") {
		panic("simulated embedder boom")
	}
	return []float32{1, 0, 0, 0}, nil
}

func (panickingEmbedder) EmbedBatch(context.Context, []string) ([][]float32, error) {
	return [][]float32{{1, 0, 0, 0}}, nil
}

func (panickingEmbedder) Dim() int { return 4 }

func TestRecallRecoversSearchMemoryGoroutinePanic(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "recall_panic.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m-panic-1",
		Scope:    MemoryScopeGlobal,
		Content:  "Panic recovery test memory.",
	}); err != nil {
		t.Fatal(err)
	}
	// Inject a panicking embedder after saving so SearchMemory panics inside the
	// concurrent goroutine launched by KnowledgeMemory.Recall.
	db.embedder = panickingEmbedder{}

	_, err = db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query:         "Panic recovery test",
		Scope:         MemoryScopeGlobal,
		TopKMemories:  3,
		TopKKnowledge: 3,
	})
	if err == nil {
		t.Fatalf("expected error from recovered panic, got nil")
	}
	if !strings.Contains(err.Error(), "recall memory panic") {
		t.Fatalf("expected recall memory panic error, got: %v", err)
	}
}

func TestLexicalGraphAliasMixedCaseEdgeTypeAndContentRenameInvalidation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "alias_mixed_rename.db")
	db, err := Open(DefaultConfig(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Mixed-case Same_As and Renamed_To equivalence edges.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m-mixed-1",
		Scope:    MemoryScopeGlobal,
		Content:  "OrionDB is the same as VegaStore, and OldProxy was renamed to EdgeProxy.",
		Entities: []ToolEntityInput{
			{Name: "OrionDB"},
			{Name: "VegaStore"},
			{Name: "OldProxy"},
			{Name: "EdgeProxy"},
		},
		Relations: []ToolRelationInput{
			{From: "OrionDB", Type: "Same_As", To: "VegaStore"},
			{From: "OldProxy", Type: "Renamed_To", To: "EdgeProxy"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	gotOrion := db.expandLexicalGraphAliases(ctx, "OrionDB cluster", nil, nil)
	if !slices.Contains(gotOrion, "VegaStore") {
		t.Fatalf("mixed-case Same_As: expandLexicalGraphAliases(OrionDB) = %v, want VegaStore", gotOrion)
	}
	gotProxy := db.expandLexicalGraphAliases(ctx, "OldProxy timeout", nil, nil)
	if !slices.Contains(gotProxy, "EdgeProxy") {
		t.Fatalf("mixed-case Renamed_To: expandLexicalGraphAliases(OldProxy) = %v, want EdgeProxy", gotProxy)
	}

	// Content-only node rename must bump graph_answer_version and invalidate lexicalAliasCache.
	if _, err := db.SQL().Exec(`UPDATE graph_nodes SET content = 'VegaStoreV2' WHERE id = 'entity:vegastore'`); err != nil {
		t.Fatal(err)
	}
	gotOrionAfterRename := db.expandLexicalGraphAliases(ctx, "OrionDB cluster", nil, nil)
	if !slices.Contains(gotOrionAfterRename, "VegaStoreV2") {
		t.Fatalf("after content-only rename: expandLexicalGraphAliases(OrionDB) = %v, want VegaStoreV2", gotOrionAfterRename)
	}

	// Simulate an existing legacy DB whose graph_answer_version_nodes_au trigger
	// did not include content, then reopen and confirm automatic trigger upgrade.
	if _, err := db.SQL().Exec(`DROP TRIGGER IF EXISTS graph_answer_version_nodes_au`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`CREATE TRIGGER graph_answer_version_nodes_au AFTER UPDATE OF id, node_type, properties ON graph_nodes
		WHEN OLD.id IS NOT NEW.id OR OLD.node_type IS NOT NEW.node_type OR OLD.properties IS NOT NEW.properties BEGIN
			UPDATE ` + graphAnswerVersionTable + ` SET version = version + 1 WHERE id = 1;
		END`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := Open(DefaultConfig(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db2.Close() }()

	// Prime cache on reopened DB (upgrades trigger on first graphAnswerCacheReady).
	if got := db2.expandLexicalGraphAliases(ctx, "OrionDB cluster", nil, nil); !slices.Contains(got, "VegaStoreV2") {
		t.Fatalf("reopened DB prime: got %v, want VegaStoreV2", got)
	}
	if _, err := db2.SQL().Exec(`UPDATE graph_nodes SET content = 'VegaStoreV3' WHERE id = 'entity:vegastore'`); err != nil {
		t.Fatal(err)
	}
	if got := db2.expandLexicalGraphAliases(ctx, "OrionDB cluster", nil, nil); !slices.Contains(got, "VegaStoreV3") {
		t.Fatalf("after legacy trigger upgrade + content rename: got %v, want VegaStoreV3", got)
	}
}

func TestTitleChunkNullMetadataAndChunking(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "title_chunk_null_meta.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: "doc-null-meta",
		Title:       "ZephyrQuorum Runbook",
		Content:     "Operational steps for routine storage verification without repeating the codename.",
	}); err != nil {
		t.Fatal(err)
	}

	// Set e.metadata to SQL NULL on the lead chunk.
	if _, err := db.SQL().Exec(`UPDATE embeddings SET metadata = NULL WHERE doc_id = 'doc-null-meta'`); err != nil {
		t.Fatal(err)
	}

	hits, err := db.searchKnowledgeTitleChunks(ctx, "ZephyrQuorum", TextSearchOptions{TopK: 5})
	if err != nil {
		t.Fatalf("searchKnowledgeTitleChunks: %v", err)
	}
	if len(hits) != 1 || hits[0].DocID != "doc-null-meta" {
		t.Fatalf("expected 1 lead chunk for doc-null-meta with NULL metadata, got %+v", hits)
	}
	if hits[0].Metadata != nil {
		t.Fatalf("expected nil Metadata for NULL column, got %v", hits[0].Metadata)
	}
}

func TestRecordMemoryRecallsTimesSkipsSingleRowFailure(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "recall_counts_partial.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	m1, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m-rc-1",
		Scope:    MemoryScopeGlobal,
		Content:  "First memory for recall count test.",
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "m-rc-2",
		Scope:    MemoryScopeGlobal,
		Content:  "Second memory for recall count test.",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Install a trigger that aborts updates ONLY for m-rc-1.
	if _, err := db.SQL().Exec(`CREATE TRIGGER fail_rc1 BEFORE UPDATE ON messages WHEN NEW.id = 'm-rc-1' BEGIN
		SELECT RAISE(ABORT, 'simulated failure for m-rc-1');
	END`); err != nil {
		t.Fatal(err)
	}

	db.recordMemoryRecallsTimes(ctx, []MemorySearchHit{
		{Memory: m1.Memory},
		{Memory: m2.Memory},
	}, 1)

	got2, err := db.GetMemory(ctx, MemoryGetRequest{MemoryID: "m-rc-2"})
	if err != nil {
		t.Fatal(err)
	}
	if cnt := memoryRecallCount(got2.Memory.Metadata); cnt != 1 {
		t.Fatalf("expected m-rc-2 recall_count=1 despite m-rc-1 failure, got %d", cnt)
	}
}

func TestMemoryDFCacheScopedBySessionAndSkipsMetaRescan(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "mem_df_scope.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	for i := 0; i < 6; i++ {
		if _, err := db.SaveMemory(ctx, MemorySaveRequest{
			MemoryID: fmt.Sprintf("u1-%d", i),
			Scope:    MemoryScopeUser,
			UserID:   "user-a",
			Content:  fmt.Sprintf("user-a note %d about failover quorum checkpoints", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	_, bucketA, err := resolveMemoryBucket(MemoryScopeUser, "user-a", "", "")
	if err != nil {
		t.Fatal(err)
	}

	s1, err := db.memoryBucketStatsFor(ctx, bucketA, []string{"failover"})
	if err != nil {
		t.Fatal(err)
	}
	if s1.n != 6 || s1.df["failover"] != 6 {
		t.Fatalf("unexpected initial stats: %+v", s1)
	}
	db.memoryStats.mu.Lock()
	ptrBefore := db.memoryStats.buckets[bucketA]
	db.memoryStats.mu.Unlock()

	// Insert into an unrelated session/user bucket: must NOT thrash bucketA's cache.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "u2-0",
		Scope:    MemoryScopeUser,
		UserID:   "user-b",
		Content:  "user-b unrelated memory about something completely different",
	}); err != nil {
		t.Fatal(err)
	}

	// Query a new term on bucketA: bucketA's cachedMemoryStats entry should be reused
	// (hasMeta already true, skipping COUNT(*)/AVG(LENGTH) in memoryStatsByTrigrams).
	s2, err := db.memoryBucketStatsFor(ctx, bucketA, []string{"failover", "quorum"})
	if err != nil {
		t.Fatal(err)
	}
	db.memoryStats.mu.Lock()
	ptrAfter := db.memoryStats.buckets[bucketA]
	db.memoryStats.mu.Unlock()
	if ptrBefore != ptrAfter {
		t.Fatalf("unrelated session write thrashed bucketA DF cache")
	}
	if s2.n != 6 || s2.avgLen != s1.avgLen || s2.df["quorum"] != 6 {
		t.Fatalf("unexpected stats after incremental term lookup: %+v (want n=6 avgLen=%v df[quorum]=6)", s2, s1.avgLen)
	}
}

func TestChunkCorpusLenStatsCacheAndConcurrentRecall(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "cjk_len_concurrent.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	for i := 0; i < 4; i++ {
		if _, err := db.SaveMemory(ctx, MemorySaveRequest{
			MemoryID: fmt.Sprintf("mem-cjk-%d", i),
			Scope:    MemoryScopeGlobal,
			Content:  fmt.Sprintf("共享大脑节点 %d 微信机器人主动推送告警提醒配置说明", i),
			Entities: []ToolEntityInput{{Name: "共享大脑"}, {Name: "微信机器人"}},
			Relations: []ToolRelationInput{
				{From: "共享大脑", Type: "uses", To: "微信机器人"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		// Multi-chunk knowledge document with distinctive title.
		longBody := strings.Repeat(fmt.Sprintf("第 %d 章：集群存储状态与副本健康检查流程说明。", i), 40)
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
			KnowledgeID: fmt.Sprintf("doc-cjk-%d", i),
			Title:       fmt.Sprintf("微信告警推送手册-%d", i),
			Content:     longBody,
			ChunkSize:   120,
			Entities:    []ToolEntityInput{{Name: "微信机器人"}, {Name: "DRBD"}},
			Relations:   []ToolRelationInput{{From: "微信机器人", Type: "monitors", To: "DRBD"}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	n1, avg1, err := db.chunkCorpusLenStats(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if n1 == 0 || avg1 <= 0 {
		t.Fatalf("unexpected chunkCorpusLenStats: n=%d avg=%v", n1, avg1)
	}
	n2, avg2, err := db.chunkCorpusLenStats(ctx, "")
	if err != nil || n2 != n1 || avg2 != avg1 {
		t.Fatalf("cached chunkCorpusLenStats mismatch: (%d,%v) vs (%d,%v) err=%v", n2, avg2, n1, avg1, err)
	}

	// Run concurrent KnowledgeMemory.Recall calls (exercises concurrent SearchMemory +
	// SearchKnowledge, lock-free FTS pending gates, docSummaryMemo, alias cache, and
	// batch collectGraphFacts under -race).
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
				Query:         "微信告警推送手册 共享大脑",
				Scope:         MemoryScopeGlobal,
				EntityNames:   []string{"共享大脑", "微信机器人"},
				TopKMemories:  4,
				TopKKnowledge: 4,
				Explain:       true,
			})
			if err != nil {
				errs <- err
				return
			}
			if len(rec.Memories) == 0 || len(rec.Knowledge) == 0 || len(rec.GraphFacts) == 0 {
				errs <- fmt.Errorf("goroutine %d got empty recall parts: mem=%d kn=%d facts=%d",
					idx, len(rec.Memories), len(rec.Knowledge), len(rec.GraphFacts))
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Verify lead chunk deduplication in searchKnowledgeTitleChunks (1 chunk per doc).
	titleChunks, err := db.searchKnowledgeTitleChunks(ctx, "微信告警推送手册", TextSearchOptions{TopK: 5})
	if err != nil {
		t.Fatal(err)
	}
	seenDocs := make(map[string]int)
	for _, c := range titleChunks {
		seenDocs[c.DocID]++
		if seenDocs[c.DocID] > 1 {
			t.Fatalf("searchKnowledgeTitleChunks returned %d chunks for doc %s", seenDocs[c.DocID], c.DocID)
		}
	}
	if len(seenDocs) == 0 {
		t.Fatalf("expected title chunks to match docs")
	}
}

func BenchmarkBrainRecallWithGraphFactsAndAliases(b *testing.B) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(b.TempDir(), "bench_recall.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	for i := 0; i < 40; i++ {
		entA := fmt.Sprintf("Service%d", i)
		entB := fmt.Sprintf("Host%d", i%8)
		if _, err := db.SaveMemory(ctx, MemorySaveRequest{
			MemoryID: fmt.Sprintf("mem-%d", i),
			Scope:    MemoryScopeGlobal,
			Content:  fmt.Sprintf("Haify %s failover quorum runs on %s with DRBD replication.", entA, entB),
			Entities: []ToolEntityInput{{Name: entA}, {Name: entB}, {Name: "Haify"}, {Name: "SDS"}},
			Relations: []ToolRelationInput{
				{From: entA, Type: "runs_on", To: entB, ValidFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)},
				{From: "SDS", Type: "renamed_to", To: "Haify"},
			},
		}); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < 20; i++ {
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
			KnowledgeID: fmt.Sprintf("doc-%d", i),
			Title:       fmt.Sprintf("Haify Failover Quorum Guide %d", i),
			Content:     strings.Repeat(fmt.Sprintf("Section %d: Haify failover quorum procedure for Service%d on Host%d. ", i, i, i%8), 8),
			ChunkSize:   160,
			Metadata:    map[string]string{"project": "haify"},
			Entities:    []ToolEntityInput{{Name: "Haify"}, {Name: fmt.Sprintf("Service%d", i)}},
		}); err != nil {
			b.Fatal(err)
		}
	}

	req := KnowledgeMemoryRecallRequest{
		Query:         "SDS failover quorum Service1",
		Scope:         MemoryScopeGlobal,
		Project:       "haify",
		EntityNames:   []string{"Haify", "Service1"},
		TopKMemories:  5,
		TopKKnowledge: 5,
	}
	// Warm caches/indexes once.
	if _, err := db.KnowledgeMemory().Recall(ctx, req); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := db.KnowledgeMemory().Recall(ctx, req)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Memories) == 0 || len(res.Knowledge) == 0 || len(res.GraphFacts) == 0 {
			b.Fatalf("unexpected empty recall: mem=%d kn=%d facts=%d", len(res.Memories), len(res.Knowledge), len(res.GraphFacts))
		}
	}
}

func BenchmarkSearchTextCJK(b *testing.B) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(b.TempDir(), "bench_cjk_chunks.db")))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	for i := 0; i < 60; i++ {
		content := fmt.Sprintf("第 %d 篇集群运维文档：常规磁盘监控与网络延迟巡检记录正常，无异常事件。", i)
		if i%15 == 0 {
			content = fmt.Sprintf("第 %d 篇指南：微信机器人定时扫描提醒队列并主动推送告警通知给值班管理员。", i)
		}
		if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
			KnowledgeID: fmt.Sprintf("cjk-doc-%d", i),
			Title:       fmt.Sprintf("运维文档-%d", i),
			Content:     content,
		}); err != nil {
			b.Fatal(err)
		}
	}

	const q = "微信机器人为什么不主动推送提醒"
	opts := TextSearchOptions{TopK: 5}
	// Warm CJK bigram index + chunkCorpusLenStats cache once.
	if _, err := db.searchTextCJK(ctx, q, opts); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hits, err := db.searchTextCJK(ctx, q, opts)
		if err != nil {
			b.Fatal(err)
		}
		if len(hits) == 0 {
			b.Fatal("expected CJK chunk hits")
		}
	}
}
