package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestCaptureExtractsGroundedRelationsAndFiltersNoise(t *testing.T) {
	ctx := context.Background()
	llm := &systemPromptRecorder{reply: `{"memories":[{
		"slug":"ha-failover-topology",
		"content":"On 2026-12-16, CortexDB primary runs on node-e, uses DRBD, and was renamed from old-brain.",
		"importance":0.8,
		"type":"fact",
		"grade":"verified",
		"grade_why":"systemctl and drbdadm output",
		"entities":[
			{"name":"CortexDB","type":"service"},
			{"name":"node-e","type":"host"},
			{"name":"DRBD","type":"storage"},
			{"name":"old-brain","type":"service"},
			{"name":"node-b","type":"host"}
		],
		"relations":[
			{"from":"cortexdb","type":"Runs-On","to":"node-e","valid_from":"2026-12-16"},
			{"from":"CortexDB","type":"uses","to":"DRBD"},
			{"from":"CortexDB","type":"related_to","to":"DRBD"},
			{"from":"GhostEntity","type":"uses","to":"DRBD"},
			{"from":"CortexDB","type":"runs_on","to":"CortexDB"},
			{"from":"CortexDB","type":"runs_on","to":"node-e","valid_from":"2026-12-16"},
			{"from":"old-brain","type":"renamed_to","to":"CortexDB","valid_from":"not-a-date"},
			{"from":"CortexDB","type":"migrated_from","to":"node-b","valid_to":"2026-12-16"}
		]
	}]}`}

	facts, err := extractSessionFacts(ctx, llm, "USER: check cluster", "", time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC), cortexdb.ExtractorTypeVocabulary{})
	if err != nil {
		t.Fatalf("extractSessionFacts: %v", err)
	}
	if len(facts) != 1 {
		t.Fatalf("got %d facts, want 1", len(facts))
	}
	f := facts[0]
	if f.relStats.Raw != 8 {
		t.Errorf("Raw = %d, want 8", f.relStats.Raw)
	}
	if f.relStats.Kept != 3 {
		t.Errorf("Kept = %d, want 3 (relations=%+v)", f.relStats.Kept, f.Relations)
	}
	if f.relStats.DroppedUngrounded != 2 {
		t.Errorf("DroppedUngrounded = %d, want 2 (ghost + self-loop)", f.relStats.DroppedUngrounded)
	}
	if f.relStats.DroppedPredicate != 1 {
		t.Errorf("DroppedPredicate = %d, want 1 (related_to)", f.relStats.DroppedPredicate)
	}
	if f.relStats.DroppedDuplicate != 1 {
		t.Errorf("DroppedDuplicate = %d, want 1", f.relStats.DroppedDuplicate)
	}
	if f.relStats.DroppedCap != 1 {
		t.Errorf("DroppedCap = %d, want 1 (4th valid relation capped)", f.relStats.DroppedCap)
	}
	if f.relStats.InvalidTimes != 1 {
		t.Errorf("InvalidTimes = %d, want 1", f.relStats.InvalidTimes)
	}

	// Verify canonical entity spelling & normalized predicates + session date anchor.
	req := capturedRequest("sess-1234", "2026-12-16", f)
	if len(req.Relations) != 3 {
		t.Fatalf("req.Relations len = %d, want 3: %+v", len(req.Relations), req.Relations)
	}
	if req.Relations[0].From != "CortexDB" || req.Relations[0].Type != "runs_on" || req.Relations[0].To != "node-e" || req.Relations[0].ValidFrom != "2026-12-16" {
		t.Errorf("rel[0] = %+v", req.Relations[0])
	}
	// Undated relation anchored to session date.
	if req.Relations[1].From != "CortexDB" || req.Relations[1].Type != "uses" || req.Relations[1].To != "DRBD" || req.Relations[1].ValidFrom != "2026-12-16" {
		t.Errorf("rel[1] = %+v", req.Relations[1])
	}
	// Relation whose invalid valid_from was stripped falls back cleanly to session date.
	if req.Relations[2].From != "old-brain" || req.Relations[2].Type != "renamed_to" || req.Relations[2].To != "CortexDB" || req.Relations[2].ValidFrom != "2026-12-16" {
		t.Errorf("rel[2] = %+v", req.Relations[2])
	}
}

func TestCapturePromptAndRelationGateRespectActiveOntologyLinks(t *testing.T) {
	ctx := context.Background()
	schema := captureTestSchema()
	schema.LinkTypes = []cortexdb.OntologyLinkType{
		{
			APIName:     "runs_on",
			Description: "Service executes on host.",
			A:           cortexdb.OntologyLinkSide{APIName: "service", ObjectTypeAPIName: "Service", Cardinality: cortexdb.OntologyCardinalityMany},
			B:           cortexdb.OntologyLinkSide{APIName: "host", ObjectTypeAPIName: "Host", Cardinality: cortexdb.OntologyCardinalityOne},
		},
	}
	db := openCaptureTestBrain(t, false)
	if _, err := db.SaveOntologySchema(ctx, cortexdb.OntologySaveRequest{Schema: schema, Activate: true}); err != nil {
		t.Fatalf("save schema: %v", err)
	}
	vocab := captureVocabulary(ctx, localBrain{db})

	llm := &systemPromptRecorder{reply: `{"memories":[{
		"slug":"svc-host",
		"content":"cortexdb-grpc runs on node-e.",
		"importance":0.6,
		"type":"fact",
		"entities":[
			{"name":"cortexdb-grpc","type":"Service"},
			{"name":"node-e","type":"Host"}
		],
		"relations":[
			{"from":"cortexdb-grpc","type":"RUNS-ON","to":"node-e"},
			{"from":"cortexdb-grpc","type":"invented_edge","to":"node-e"}
		]
	}]}`}

	facts, err := extractSessionFacts(ctx, llm, "USER: deploy", "", time.Now(), vocab)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	for _, want := range []string{
		"LINK TYPES (the brain's active ontology):\n",
		"- runs_on (Service -> Host): Service executes on host.\n",
		"Never invent a link type.",
	} {
		if !strings.Contains(llm.system, want) {
			t.Errorf("prompt missing %q:\n%s", want, llm.system)
		}
	}
	if len(facts) != 1 || len(facts[0].Relations) != 1 {
		t.Fatalf("expected 1 kept ontology relation, got %+v", facts)
	}
	if facts[0].Relations[0].Type != "runs_on" {
		t.Errorf("canonical link = %q, want runs_on", facts[0].Relations[0].Type)
	}
	if facts[0].relStats.DroppedPredicate != 1 {
		t.Errorf("DroppedPredicate = %d, want 1", facts[0].relStats.DroppedPredicate)
	}
}

func TestSaveMemoryObservingReportsGraphSyncOverLocalAndRemoteGRPC(t *testing.T) {
	ctx := context.Background()
	withoutTheMachinesModels(t)

	// Exercise both localBrain and remoteBrain (over real gRPC server) to prove
	// GraphSync observability works identically against the shared brain.
	const token = "temporal-test-token"
	addr, sharedDB := startTestBrain(t, token)
	t.Setenv("CORTEXDB_PATH", filepath.Join(t.TempDir(), "unused.db"))
	t.Setenv("CORTEXDB_REMOTE", addr)
	t.Setenv("CORTEXDB_GRPC_TOKEN", token)

	remoteWriter, _, _, closeRemote, err := openBrainWriter()
	if err != nil {
		t.Fatalf("open remote brain: %v", err)
	}
	defer closeRemote()

	// Day 1 via remote gRPC.
	r1, err := saveMemoryObserving(ctx, remoteWriter, cortexdb.MemorySaveRequest{
		MemoryID: "auto:11111111:primary-day1",
		Scope:    "global",
		Content:  "On 2026-12-15 CortexDB primary runs on node-b.",
		Entities: []cortexdb.ToolEntityInput{{Name: "CortexDB"}, {Name: "node-b"}},
		Relations: []cortexdb.ToolRelationInput{
			{From: "CortexDB", Type: "runs_on", To: "node-b", ValidFrom: "2026-12-15"},
		},
	})
	if err != nil {
		t.Fatalf("remote save day1: %v", err)
	}
	if r1 == nil || r1.GraphSync == nil || r1.GraphSync.RelationsWritten != 1 || r1.GraphSync.RelationsTimed != 1 {
		t.Fatalf("remote day1 GraphSync = %+v", r1)
	}

	// Day 2 via remote gRPC superseding Day 1.
	r2, err := saveMemoryObserving(ctx, remoteWriter, cortexdb.MemorySaveRequest{
		MemoryID:   "auto:22222222:primary-day2",
		Scope:      "global",
		Content:    "On 2026-12-16 CortexDB primary runs on node-e.",
		Supersedes: []string{"auto:11111111:primary-day1"},
		Entities:   []cortexdb.ToolEntityInput{{Name: "CortexDB"}, {Name: "node-e"}},
		Relations: []cortexdb.ToolRelationInput{
			{From: "CortexDB", Type: "runs_on", To: "node-e", ValidFrom: "2026-12-16"},
		},
	})
	if err != nil {
		t.Fatalf("remote save day2: %v", err)
	}
	if r2 == nil || r2.GraphSync == nil || r2.GraphSync.SupersededEdgesClosed != 1 || r2.GraphSync.SupersedesLinksWritten != 1 {
		t.Fatalf("remote day2 GraphSync = %+v", r2)
	}

	// Verify live GraphHealth on the shared DB reflects the exact counts.
	health, err := sharedDB.GraphHealth(ctx, cortexdb.GraphHealthOptions{})
	if err != nil {
		t.Fatalf("graph health: %v", err)
	}
	if health.TemporalCoverage == nil || health.TemporalCoverage.ClosedRelations != 1 || health.TemporalCoverage.ActiveRelations != 1 || health.TemporalCoverage.MemorySupersedesEdges != 1 {
		t.Fatalf("unexpected shared TemporalCoverage: %+v", health.TemporalCoverage)
	}

	// Verify captureMetrics JSONL recording and summary formatting.
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	m := captureMetrics{
		Timestamp:              "2026-12-16T05:00:00Z",
		SessionID:              "sess-2",
		Project:                "CortexDB",
		UserTurns:              4,
		DurationMS:             320,
		FactsExtracted:         1,
		MemoriesSaved:          1,
		MemoriesRetired:        1,
		EntitiesSaved:          2,
		RelationsRaw:           2,
		RelationsKept:          1,
		RelationsSaved:         r2.GraphSync.RelationsWritten,
		RelationsTimed:         r2.GraphSync.RelationsTimed,
		RelationsDroppedCap:    1,
		SupersededEdgesClosed:  r2.GraphSync.SupersededEdgesClosed,
		SupersedesLinksWritten: r2.GraphSync.SupersedesLinksWritten,
	}
	if !strings.Contains(m.summaryLine(), "1 superseded edges closed") || !strings.Contains(m.summaryLine(), "1/2 relations kept") {
		t.Fatalf("unexpected summaryLine: %s", m.summaryLine())
	}
	recordCaptureMetrics(m)
	raw, err := os.ReadFile(filepath.Join(cacheDir, "cortexdb", "capture-metrics.jsonl"))
	if err != nil {
		t.Fatalf("read capture-metrics.jsonl: %v", err)
	}
	var decoded captureMetrics
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &decoded); err != nil {
		t.Fatalf("decode capture-metrics.jsonl: %v", err)
	}
	if decoded.SupersededEdgesClosed != 1 || decoded.RelationsSaved != 1 || decoded.Project != "CortexDB" {
		t.Fatalf("decoded metrics = %+v", decoded)
	}

	// Also exercise localBrain and fallback brainClient paths + event-time parser variants.
	localResp, err := saveMemoryObserving(ctx, localBrain{sharedDB}, cortexdb.MemorySaveRequest{
		MemoryID: "auto:33333333:local",
		Scope:    "global",
		Content:  "Local save check.",
		Entities: []cortexdb.ToolEntityInput{{Name: "LocalSvc"}},
	})
	if err != nil || localResp == nil || localResp.GraphSync == nil || localResp.GraphSync.EntitiesLinked != 1 {
		t.Fatalf("localBrain saveMemoryObserving = %+v, err=%v", localResp, err)
	}
	fallbackResp, err := saveMemoryObserving(ctx, &fakeBrain{}, cortexdb.MemorySaveRequest{MemoryID: "m1", Content: "x"})
	if err != nil || fallbackResp != nil {
		t.Fatalf("fallback saveMemoryObserving = %+v, err=%v", fallbackResp, err)
	}
	for _, valid := range []string{"2026-12-16T05:00:00Z", "2026-12-16", "2026-12", "2026"} {
		if _, ok := parseCapturedEventTime(valid); !ok {
			t.Errorf("parseCapturedEventTime(%q) = false, want true", valid)
		}
	}
	for _, bad := range []string{"", "yesterday", "1700"} {
		if _, ok := parseCapturedEventTime(bad); ok {
			t.Errorf("parseCapturedEventTime(%q) = true, want false", bad)
		}
	}
}

func TestCaptureNegationPolarityAndStandingRulePromotion(t *testing.T) {
	ctx := context.Background()
	db := openCaptureTestBrain(t, false)
	llm := &systemPromptRecorder{reply: `{"memories":[{
		"slug":"no-common-port-8080",
		"content":"Dev servers must never bind to common port 8080 or port 3000.",
		"importance":0.9,
		"type":"rule",
		"grade":"verified",
		"grade_why":"ignored for rules",
		"entities":[
			{"name":"dev-server","type":"service"},
			{"name":"port-8080","type":"port"},
			{"name":"port-3000","type":"port"}
		],
		"relations":[
			{"from":"dev-server","type":"uses","to":"port-8080","polarity":"negative"},
			{"from":"dev-server","type":"forbids","to":"port-3000","polarity":"negative"}
		]
	}]}`}

	facts, err := extractSessionFacts(ctx, llm, "USER: 不要用常用8080端口", "", time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC), cortexdb.ExtractorTypeVocabulary{})
	if err != nil || len(facts) != 1 {
		t.Fatalf("extract: facts=%+v err=%v", facts, err)
	}
	f := facts[0]
	if f.relStats.Kept != 2 || f.relStats.NegativeKept != 2 {
		t.Fatalf("unexpected relStats: %+v", f.relStats)
	}
	// Double-negation guard: "uses" keeps polarity="negative", while "forbids" clears polarity.
	if f.Relations[0].Polarity != cortexdb.RelationPolarityNegative {
		t.Errorf("rel[0] polarity = %q, want negative", f.Relations[0].Polarity)
	}
	if f.Relations[1].Polarity != "" {
		t.Errorf("rel[1] forbids polarity = %q, want empty (no double negation)", f.Relations[1].Polarity)
	}

	req := capturedRequest("sess-rule", "2026-12-16", f)
	if req.Grade != "" {
		t.Errorf("rule grade = %q, want empty", req.Grade)
	}
	resp, err := saveMemoryObserving(ctx, localBrain{db}, req)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if resp == nil || resp.GraphSync == nil || resp.GraphSync.NegativeRelationsWritten != 2 {
		t.Fatalf("unexpected GraphSync: %+v", resp)
	}
	rules, err := db.StandingRules(ctx, cortexdb.StandingRulesRequest{})
	if err != nil {
		t.Fatalf("StandingRules: %v", err)
	}
	if len(rules.Rules) != 1 || rules.Rules[0].ID != req.MemoryID {
		t.Fatalf("captured prohibition rule not in StandingRules: %+v", rules.Rules)
	}
}
