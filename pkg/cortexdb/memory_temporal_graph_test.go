package cortexdb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTemporalMemoryTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "temporal_memory.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestSaveMemorySupersedesClosesOldRelationEdgesAndPreservesTimeline(t *testing.T) {
	db := openTemporalMemoryTestDB(t)
	ctx := context.Background()

	// Day 1: CortexDB runs_on node-b and uses DRBD.
	resp1, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-day1",
		Scope:    MemoryScopeGlobal,
		Content:  "On 2026-12-15, CortexDB primary runs on node-b and uses DRBD replication.",
		Entities: []ToolEntityInput{
			{Name: "CortexDB", Type: "service"},
			{Name: "node-b", Type: "host"},
			{Name: "DRBD", Type: "storage"},
		},
		Relations: []ToolRelationInput{
			{From: "CortexDB", Type: "runs_on", To: "node-b", ValidFrom: "2026-12-15"},
			{From: "CortexDB", Type: "uses", To: "DRBD", ValidFrom: "2026-12-15"},
		},
	})
	if err != nil {
		t.Fatalf("save day1: %v", err)
	}
	if resp1.GraphSync == nil {
		t.Fatal("expected GraphSync stats on day1 save")
	}
	if resp1.GraphSync.EntitiesLinked != 3 || resp1.GraphSync.RelationsWritten != 2 || resp1.GraphSync.RelationsTimed != 2 {
		t.Fatalf("unexpected day1 GraphSync: %+v", resp1.GraphSync)
	}

	// Capture an instant strictly between Day 1 and Day 2 writes so bitemporal
	// as_of queries can inspect the graph before supersession.
	time.Sleep(20 * time.Millisecond)
	between := time.Now().UTC()
	time.Sleep(20 * time.Millisecond)

	// Day 2: CortexDB failed over to node-e (supersedes mem-day1), still uses DRBD.
	resp2, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-day2",
		Scope:      MemoryScopeGlobal,
		Content:    "On 2026-12-16, CortexDB primary switched to node-e and still uses DRBD replication.",
		Supersedes: []string{"mem-day1"},
		Entities: []ToolEntityInput{
			{Name: "CortexDB", Type: "service"},
			{Name: "node-e", Type: "host"},
			{Name: "DRBD", Type: "storage"},
		},
		Relations: []ToolRelationInput{
			{From: "CortexDB", Type: "runs_on", To: "node-e", ValidFrom: "2026-12-16"},
			{From: "CortexDB", Type: "uses", To: "DRBD"},
		},
	})
	if err != nil {
		t.Fatalf("save day2: %v", err)
	}
	if resp2.GraphSync == nil {
		t.Fatal("expected GraphSync stats on day2 save")
	}
	if resp2.GraphSync.SupersededEdgesClosed != 1 {
		t.Fatalf("SupersededEdgesClosed = %d, want 1 (%+v)", resp2.GraphSync.SupersededEdgesClosed, resp2.GraphSync)
	}
	if resp2.GraphSync.SupersededEdgesPreserved != 1 {
		t.Fatalf("SupersededEdgesPreserved = %d, want 1 (%+v)", resp2.GraphSync.SupersededEdgesPreserved, resp2.GraphSync)
	}
	if resp2.GraphSync.SupersedesLinksWritten != 1 {
		t.Fatalf("SupersedesLinksWritten = %d, want 1 (%+v)", resp2.GraphSync.SupersedesLinksWritten, resp2.GraphSync)
	}

	// Inspect live edges from entity:cortexdb.
	edges, err := db.Graph().GetEdges(ctx, "entity:cortexdb", "out")
	if err != nil {
		t.Fatalf("get edges: %v", err)
	}
	byKey := map[string]map[string]any{}
	for _, e := range edges {
		byKey[e.EdgeType+":"+e.ToNodeID] = e.Properties
	}
	oldProps := byKey["runs_on:entity:node_b"]
	if oldProps == nil {
		t.Fatalf("expected closed runs_on -> node-b edge to remain for history; got keys %v", byKey)
	}
	if got := oldProps[EventValidFromKey]; got != "2026-12-15T00:00:00Z" {
		t.Errorf("node-b valid_from = %v, want 2026-12-15T00:00:00Z", got)
	}
	if got := oldProps[EventValidToKey]; got != "2026-12-16T00:00:00Z" {
		t.Errorf("node-b valid_to = %v, want contiguous 2026-12-16T00:00:00Z", got)
	}
	if got := oldProps["superseded_by_memory"]; got != "mem-day2" {
		t.Errorf("node-b superseded_by_memory = %v, want mem-day2", got)
	}

	newProps := byKey["runs_on:entity:node_e"]
	if newProps == nil {
		t.Fatalf("expected active runs_on -> node-e edge")
	}
	if got := newProps[EventValidFromKey]; got != "2026-12-16T00:00:00Z" {
		t.Errorf("node-e valid_from = %v, want 2026-12-16T00:00:00Z", got)
	}
	if got, _ := newProps[EventValidToKey].(string); got != "" {
		t.Errorf("node-e valid_to = %q, want empty (open)", got)
	}

	drbdProps := byKey["uses:entity:drbd"]
	if drbdProps == nil {
		t.Fatalf("expected preserved uses -> drbd edge")
	}
	if got, _ := drbdProps[EventValidToKey].(string); got != "" {
		t.Errorf("drbd valid_to = %q, want empty (preserved)", got)
	}
	if got := drbdProps[EventValidFromKey]; got != "2026-12-15T00:00:00Z" {
		t.Errorf("drbd valid_from = %v, want preserved 2026-12-15T00:00:00Z", got)
	}
	chunks := toStringSlice(drbdProps["chunk_ids"])
	if len(chunks) != 2 {
		t.Errorf("drbd chunk_ids = %v, want both mem-day1 and mem-day2 provenance", chunks)
	}

	// Default Cypher query hides ended facts (only returns node-e).
	cypherNow, err := db.QueryCypher(ctx, CypherQueryRequest{
		Query: `MATCH (a {content: "CortexDB"})-[:runs_on]->(b) RETURN b.content AS host`,
	})
	if err != nil {
		t.Fatalf("cypher now: %v", err)
	}
	if len(cypherNow.Rows) != 1 || cypherNow.Rows[0][0] != "node-e" {
		t.Fatalf("cypher current runs_on = %+v, want only node-e", cypherNow.Rows)
	}

	// Cypher with IncludeEndedFacts returns both historical and current hosts.
	cypherAll, err := db.QueryCypher(ctx, CypherQueryRequest{
		Query:             `MATCH (a {content: "CortexDB"})-[:runs_on]->(b) RETURN b.content AS host ORDER BY host`,
		IncludeEndedFacts: true,
	})
	if err != nil {
		t.Fatalf("cypher include ended: %v", err)
	}
	if len(cypherAll.Rows) != 2 {
		t.Fatalf("cypher include_ended_facts rows = %+v, want 2", cypherAll.Rows)
	}

	// Recall today shows the full chronological evolution timeline.
	recallNow, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query:       "Where does CortexDB run?",
		EntityNames: []string{"CortexDB"},
	})
	if err != nil {
		t.Fatalf("recall now: %v", err)
	}
	if !strings.Contains(recallNow.ContextPack.Text, "CortexDB —runs_on→ node-b (2026-12-15 until 2026-12-16)") ||
		!strings.Contains(recallNow.ContextPack.Text, "CortexDB —runs_on→ node-e (from 2026-12-16)") {
		t.Fatalf("context pack missing expected timeline:\n%s", recallNow.ContextPack.Text)
	}

	// Bitemporal recall as_of before Day 2 sees ONLY node-b (still open then).
	recallPast, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query:       "Where does CortexDB run?",
		EntityNames: []string{"CortexDB"},
		AsOf:        between.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("recall past: %v", err)
	}
	var pastHosts []string
	for _, f := range recallPast.GraphFacts {
		if f.Predicate == "runs_on" {
			pastHosts = append(pastHosts, f.Object+":"+f.ValidTo)
		}
	}
	if strings.Join(pastHosts, ",") != "node-b:" {
		t.Fatalf("as_of recall runs_on = %v, want only open node-b", pastHosts)
	}

	// GraphHealth surfaces quantitative TemporalCoverage and zero single-valued violations.
	health, err := db.GraphHealth(ctx, GraphHealthOptions{SingleValued: []string{"runs_on"}})
	if err != nil {
		t.Fatalf("graph health: %v", err)
	}
	if health.Temporal.Alert || len(health.Temporal.Violations) != 0 {
		t.Fatalf("unexpected temporal violations after contiguous close: %+v", health.Temporal)
	}
	cov := health.TemporalCoverage
	if cov == nil {
		t.Fatal("expected TemporalCoverage in GraphHealthReport")
	}
	if cov.EntityRelationsTotal != 3 || cov.ActiveRelations != 2 || cov.ClosedRelations != 1 || cov.TimedRelations != 3 || cov.TimedRelationRatio != 1 {
		t.Fatalf("unexpected TemporalCoverage: %+v", cov)
	}
	if cov.MemorySupersedesEdges != 1 {
		t.Fatalf("MemorySupersedesEdges = %d, want 1", cov.MemorySupersedesEdges)
	}
	if cov.PredicateCounts["runs_on"] != 2 || cov.PredicateCounts["uses"] != 1 {
		t.Fatalf("unexpected PredicateCounts: %+v", cov.PredicateCounts)
	}
}

func TestSaveMemorySupersedesPreservesEdgeCorroboratedByOtherLiveSources(t *testing.T) {
	db := openTemporalMemoryTestDB(t)
	ctx := context.Background()

	// Two independent live memories assert App --uses--> Redis.
	for _, id := range []string{"mem-a", "mem-b"} {
		if _, err := db.SaveMemory(ctx, MemorySaveRequest{
			MemoryID: id,
			Scope:    MemoryScopeGlobal,
			Content:  "App uses Redis cache (" + id + ").",
			Entities: []ToolEntityInput{{Name: "App"}, {Name: "Redis"}},
			Relations: []ToolRelationInput{
				{From: "App", Type: "uses", To: "Redis", ValidFrom: "2026-12-10"},
			},
		}); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}

	// Superseding only mem-a must keep App --uses--> Redis open because mem-b is still live.
	respC, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-c",
		Scope:      MemoryScopeGlobal,
		Content:    "Updated note replacing mem-a.",
		Supersedes: []string{"mem-a"},
	})
	if err != nil {
		t.Fatalf("save mem-c: %v", err)
	}
	if respC.GraphSync == nil || respC.GraphSync.SupersededEdgesClosed != 0 || respC.GraphSync.SupersededEdgesPreserved != 1 {
		t.Fatalf("expected 0 closed / 1 preserved when mem-b is live, got %+v", respC.GraphSync)
	}

	// Superseding mem-b too leaves no live supporter -> edge now closes.
	respD, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-d",
		Scope:      MemoryScopeGlobal,
		Content:    "App migrated off Redis.",
		Supersedes: []string{"mem-b"},
	})
	if err != nil {
		t.Fatalf("save mem-d: %v", err)
	}
	if respD.GraphSync == nil || respD.GraphSync.SupersededEdgesClosed != 1 {
		t.Fatalf("expected 1 closed after last supporter retired, got %+v", respD.GraphSync)
	}

	// A relation also backed by a durable knowledge document is preserved even
	// when the corroborating memory is superseded.
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: "doc-arch",
		Title:       "Architecture",
		Content:     "Gateway depends on Postgres.",
		Entities:    []ToolEntityInput{{Name: "Gateway"}, {Name: "Postgres"}},
		Relations:   []ToolRelationInput{{From: "Gateway", Type: "depends_on", To: "Postgres"}},
	}); err != nil {
		t.Fatalf("save knowledge: %v", err)
	}
	// Attach the memory node to the same relation edge via chunk_ids.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-gw-1",
		Scope:    MemoryScopeGlobal,
		Content:  "Gateway depends on Postgres.",
		Entities: []ToolEntityInput{{Name: "Gateway"}, {Name: "Postgres"}},
		Relations: []ToolRelationInput{
			{From: "Gateway", Type: "depends_on", To: "Postgres", ChunkIDs: []string{"chunk:doc-arch:000"}},
		},
	}); err != nil {
		t.Fatalf("save mem-gw-1: %v", err)
	}
	respGW2, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "mem-gw-2",
		Scope:      MemoryScopeGlobal,
		Content:    "Superseded gateway memo.",
		Supersedes: []string{"mem-gw-1"},
	})
	if err != nil {
		t.Fatalf("save mem-gw-2: %v", err)
	}
	if respGW2.GraphSync == nil || respGW2.GraphSync.SupersededEdgesClosed != 0 || respGW2.GraphSync.SupersededEdgesPreserved != 1 {
		t.Fatalf("expected knowledge-backed edge preserved, got %+v", respGW2.GraphSync)
	}
}

func TestSaveMemoryInfersEventTimeFromContent(t *testing.T) {
	db := openTemporalMemoryTestDB(t)
	ctx := context.Background()

	resp, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-career",
		Scope:    MemoryScopeGlobal,
		Content:  "Alice worked at Oracle from 2018 until 2021.",
		Entities: []ToolEntityInput{{Name: "Alice"}, {Name: "Oracle"}},
		Relations: []ToolRelationInput{
			{From: "Alice", Type: "worked_at", To: "Oracle"},
		},
	})
	if err != nil {
		t.Fatalf("save memory: %v", err)
	}
	if resp.GraphSync == nil || resp.GraphSync.RelationsWritten != 1 || resp.GraphSync.RelationsTimed != 1 {
		t.Fatalf("unexpected GraphSync: %+v", resp.GraphSync)
	}
	edges, err := db.Graph().GetEdges(ctx, "entity:alice", "out")
	if err != nil {
		t.Fatalf("get edges: %v", err)
	}
	found := false
	for _, e := range edges {
		if e.EdgeType == "worked_at" && e.ToNodeID == "entity:oracle" {
			found = true
			if e.Properties[EventValidFromKey] != "2018-01-01T00:00:00Z" || e.Properties[EventValidToKey] != "2021-01-01T00:00:00Z" {
				t.Fatalf("inferred interval = %v..%v, want 2018..2021", e.Properties[EventValidFromKey], e.Properties[EventValidToKey])
			}
		}
	}
	if !found {
		t.Fatal("worked_at edge not found")
	}
}

func TestExtractorVocabularyLinkPromptListAndTopPredicateCounts(t *testing.T) {
	var empty ExtractorTypeVocabulary
	if empty.HasLinks() || empty.LinkPromptList() != "" {
		t.Fatalf("empty vocab should have no links")
	}
	vocab := ExtractorVocabularyFromSchemas([]OntologySchema{{
		SchemaID: "s1",
		LinkTypes: []OntologyLinkType{
			{
				APIName:     "runs_on",
				Description: "Service executes on host.",
				A:           OntologyLinkSide{APIName: "svc", ObjectTypeAPIName: "Service", Cardinality: OntologyCardinalityMany},
				B:           OntologyLinkSide{APIName: "host", ObjectTypeAPIName: "Host", Cardinality: OntologyCardinalityOne},
			},
		},
	}})
	if !vocab.HasLinks() {
		t.Fatal("expected HasLinks() == true")
	}
	if list := vocab.LinkPromptList(); !strings.Contains(list, "- runs_on (Service -> Host): Service executes on host.\n") {
		t.Fatalf("unexpected LinkPromptList:\n%s", list)
	}
	if top := topPredicateCounts(map[string]int{"a": 5, "b": 10, "c": 1, "d": 10}, 2); len(top) != 2 || top["b"] != 10 || top["d"] != 10 {
		t.Fatalf("topPredicateCounts(limit=2) = %+v, want b=10,d=10", top)
	}
	if top := topPredicateCounts(nil, 5); top != nil {
		t.Fatalf("topPredicateCounts(nil) = %+v, want nil", top)
	}
}

func TestNegativePolarityRelationsStayDistinctAndRenderClearly(t *testing.T) {
	db := openTemporalMemoryTestDB(t)
	ctx := context.Background()

	// Invalid polarity is rejected cleanly.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:  "mem-bad-pol",
		Scope:     MemoryScopeGlobal,
		Content:   "bad polarity",
		Entities:  []ToolEntityInput{{Name: "A"}, {Name: "B"}},
		Relations: []ToolRelationInput{{From: "A", Type: "uses", To: "B", Polarity: "maybe"}},
	}); err == nil {
		t.Fatal("expected invalid polarity to be rejected")
	}

	resp, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID:   "rule-no-8080",
		Scope:      MemoryScopeGlobal,
		Content:    "Never bind dev-server to common port 8080 or port 3000.",
		Importance: 0.9,
		Metadata:   map[string]any{"type": "rule"},
		Entities: []ToolEntityInput{
			{Name: "dev-server", Type: "service"},
			{Name: "port-8080", Type: "port"},
			{Name: "port-3000", Type: "port"},
		},
		Relations: []ToolRelationInput{
			{From: "dev-server", Type: "uses", To: "port-8080", ValidFrom: "2026-12-16", Polarity: RelationPolarityNegative},
			{From: "dev-server", Type: "forbids", To: "port-3000", ValidFrom: "2026-12-16"},
		},
	})
	if err != nil {
		t.Fatalf("save negative rule: %v", err)
	}
	if resp.GraphSync == nil || resp.GraphSync.NegativeRelationsWritten != 2 || resp.GraphSync.RelationsWritten != 2 {
		t.Fatalf("unexpected GraphSync: %+v", resp.GraphSync)
	}

	// Recall must render negated uses as "—NOT uses→" and forbids as "—forbids→".
	rec, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query:       "What port should dev-server use?",
		EntityNames: []string{"dev-server"},
	})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(rec.ContextPack.Text, "dev-server —NOT uses→ port-8080 (from 2026-12-16)") {
		t.Fatalf("context pack missing negated uses rendering:\n%s", rec.ContextPack.Text)
	}
	if !strings.Contains(rec.ContextPack.Text, "dev-server —forbids→ port-3000 (from 2026-12-16)") {
		t.Fatalf("context pack missing forbids rendering:\n%s", rec.ContextPack.Text)
	}

	// GraphHealth quantifies negative_relations alongside temporal coverage.
	health, err := db.GraphHealth(ctx, GraphHealthOptions{})
	if err != nil {
		t.Fatalf("graph health: %v", err)
	}
	if health.TemporalCoverage == nil || health.TemporalCoverage.NegativeRelations != 2 {
		t.Fatalf("expected NegativeRelations=2, got %+v", health.TemporalCoverage)
	}

	// StandingRules automatically picks up the rule memory at session start.
	rules, err := db.StandingRules(ctx, StandingRulesRequest{})
	if err != nil {
		t.Fatalf("standing rules: %v", err)
	}
	foundRule := false
	for _, r := range rules.Rules {
		if r.ID == "rule-no-8080" {
			foundRule = true
		}
	}
	if !foundRule {
		t.Fatalf("rule-no-8080 not picked up by StandingRules: %+v", rules.Rules)
	}
}
