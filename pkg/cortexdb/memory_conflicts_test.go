package cortexdb

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type funcConflictJudge func(ctx context.Context, pair MemoryConflictCandidate) (MemoryConflictJudgment, error)

func (f funcConflictJudge) Judge(ctx context.Context, pair MemoryConflictCandidate) (MemoryConflictJudgment, error) {
	return f(ctx, pair)
}

func openTestDBForConflicts(t *testing.T) *DB {
	t.Helper()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "conflicts.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestScanMemoryConflictsThreeTierOrderAndUnlabelledMode(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForConflicts(t)

	// Tier 1 setup: two live values for deploys_with written BEFORE any ontology
	// is active (so both edges remain live -> single_valued_unenforced).
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-sv-1",
		Scope:    MemoryScopeGlobal,
		Content:  "We deploy billing with Helm.",
		Entities: []ToolEntityInput{
			{Name: "billing", Type: "Service"},
			{Name: "Helm", Type: "Tool"},
		},
		Relations: []ToolRelationInput{
			{From: "billing", To: "Helm", Type: "deploys_with"},
		},
	}); err != nil {
		t.Fatalf("save mem-sv-1: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-sv-2",
		Scope:    MemoryScopeGlobal,
		Content:  "We deploy billing with Kustomize.",
		Entities: []ToolEntityInput{
			{Name: "billing", Type: "Service"},
			{Name: "Kustomize", Type: "Tool"},
		},
		Relations: []ToolRelationInput{
			{From: "billing", To: "Kustomize", Type: "deploys_with"},
		},
	}); err != nil {
		t.Fatalf("save mem-sv-2: %v", err)
	}

	// Tier 2 setup: shared entity mentions, no relation edges.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-ent-old",
		Scope:    MemoryScopeGlobal,
		Content:  "Redis cache TTL is 5 minutes.",
		Entities: []ToolEntityInput{{Name: "redis-cache", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save mem-ent-old: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-ent-new",
		Scope:    MemoryScopeGlobal,
		Content:  "Redis cache TTL was raised to 30 minutes.",
		Entities: []ToolEntityInput{{Name: "redis-cache", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save mem-ent-new: %v", err)
	}

	// Tier 3 setup: entity-less memories sharing lexical content.
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-txt-old",
		Scope:    MemoryScopeGlobal,
		Content:  "Weekly standup meeting starts at 9am on Mondays.",
	}); err != nil {
		t.Fatalf("save mem-txt-old: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-txt-new",
		Scope:    MemoryScopeGlobal,
		Content:  "Weekly standup meeting moved to 10am on Mondays.",
	}); err != nil {
		t.Fatalf("save mem-txt-new: %v", err)
	}

	// Now activate the single-valued ontology so Tier 1 sees deploys_with as ONE.
	saveSingleValuedDeployOntology(t, db)

	// Dry-run with no judge wired reports all three tiers in order without writing.
	dry, err := db.ScanMemoryConflicts(ctx, MemoryConflictsScanRequest{DryRun: true})
	if err != nil {
		t.Fatalf("ScanMemoryConflicts(dry_run): %v", err)
	}
	if dry.JudgeWired || dry.JudgeCalls != 0 || dry.Raised != 0 {
		t.Fatalf("unexpected dry-run judge/raised stats: %+v", dry)
	}
	if dry.CandidatesSingleValued < 1 || dry.CandidatesSharedEntities < 1 || dry.CandidatesSimilarity < 1 {
		t.Fatalf("expected candidates in all 3 tiers, got sv=%d ent=%d sim=%d",
			dry.CandidatesSingleValued, dry.CandidatesSharedEntities, dry.CandidatesSimilarity)
	}
	if len(dry.Findings) < 3 {
		t.Fatalf("expected at least 3 findings, got %d", len(dry.Findings))
	}
	if dry.Findings[0].Source != CandidateSourceSingleValued {
		t.Errorf("first finding source = %q, want %q", dry.Findings[0].Source, CandidateSourceSingleValued)
	}
	// Verify tier ordering is monotonic: single_valued -> shared_entities -> similarity.
	rank := map[string]int{
		CandidateSourceSingleValued:   0,
		CandidateSourceSharedEntities: 1,
		CandidateSourceSimilarity:     2,
	}
	for i := 1; i < len(dry.Findings); i++ {
		if rank[dry.Findings[i].Source] < rank[dry.Findings[i-1].Source] {
			t.Errorf("findings out of tier order at %d: %s before %s", i, dry.Findings[i-1].Source, dry.Findings[i].Source)
		}
	}

	// Non-dry-run with no judge wired raises only deterministic Tier 1 findings.
	live, err := db.ScanMemoryConflicts(ctx, MemoryConflictsScanRequest{})
	if err != nil {
		t.Fatalf("ScanMemoryConflicts: %v", err)
	}
	if live.Raised != 1 {
		t.Fatalf("unjudged Raised = %d, want 1 (only deterministic Tier 1)", live.Raised)
	}
	att, err := db.NeedsAttention(ctx, 20)
	if err != nil {
		t.Fatalf("NeedsAttention: %v", err)
	}
	if len(att) != 1 || att[0].Source != "memory:mem-sv-1" {
		t.Fatalf("unexpected NeedsAttention after unjudged scan: %+v", att)
	}
}

func TestScanJudgeResolveAcceptAndRejectLifecycle(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForConflicts(t)

	// Pair 1 (will be judged "update", accepted with keep_new).
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-deploy-1",
		Scope:    MemoryScopeGlobal,
		Content:  "We deploy staging with Helm.",
		Entities: []ToolEntityInput{{Name: "staging-deploy", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save mem-deploy-1: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-deploy-2",
		Scope:    MemoryScopeGlobal,
		Content:  "We moved staging deploys to Kustomize.",
		Entities: []ToolEntityInput{{Name: "staging-deploy", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save mem-deploy-2: %v", err)
	}

	// Pair 2 (will be judged "contradiction", then rejected -> never raised again).
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-port-1",
		Scope:    MemoryScopeGlobal,
		Content:  "Admin API listens on port 8080.",
		Entities: []ToolEntityInput{{Name: "admin-api", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save mem-port-1: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-port-2",
		Scope:    MemoryScopeGlobal,
		Content:  "Admin API listens on port 9090.",
		Entities: []ToolEntityInput{{Name: "admin-api", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save mem-port-2: %v", err)
	}

	// Pair 3 (will be judged "compatible" -> never raised).
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-ok-1",
		Scope:    MemoryScopeGlobal,
		Content:  "Auth service is written in Go.",
		Entities: []ToolEntityInput{{Name: "auth-svc", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save mem-ok-1: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-ok-2",
		Scope:    MemoryScopeGlobal,
		Content:  "Auth service issues JWT tokens.",
		Entities: []ToolEntityInput{{Name: "auth-svc", Type: "Service"}},
	}); err != nil {
		t.Fatalf("save mem-ok-2: %v", err)
	}

	judge := funcConflictJudge(func(_ context.Context, pair MemoryConflictCandidate) (MemoryConflictJudgment, error) {
		switch {
		case strings.HasPrefix(pair.OldMemory.ID, "mem-deploy"):
			return MemoryConflictJudgment{
				Verdict:        ConflictVerdictUpdate,
				Recommendation: ConflictRecommendKeepNew,
				Reason:         "Kustomize replaces Helm for staging deploys.",
			}, nil
		case strings.HasPrefix(pair.OldMemory.ID, "mem-port"):
			return MemoryConflictJudgment{
				Verdict:        ConflictVerdictContradiction,
				Recommendation: ConflictRecommendKeepNew,
				Reason:         "Conflicting ports for admin-api.",
			}, nil
		default:
			return MemoryConflictJudgment{
				Verdict: ConflictVerdictCompatible,
				Reason:  "Language and token format are independent facts.",
			}, nil
		}
	})
	db.SetMemoryConflictJudge(judge)

	res, err := db.ScanMemoryConflicts(ctx, MemoryConflictsScanRequest{})
	if err != nil {
		t.Fatalf("ScanMemoryConflicts: %v", err)
	}
	if !res.JudgeWired || res.JudgeCalls != 3 || res.Raised != 2 {
		t.Fatalf("unexpected judged scan stats: %+v", res)
	}

	// Neither memory was automatically superseded.
	row1, _ := db.loadMemoryRow(ctx, "mem-deploy-1")
	if memorySuperseded(row1.record) {
		t.Fatalf("scan must never supersede automatically")
	}

	// NeedsAttention should list the 2 raised conflicts (compatible pair excluded).
	att, err := db.NeedsAttention(ctx, 20)
	if err != nil {
		t.Fatalf("NeedsAttention: %v", err)
	}
	if len(att) != 2 {
		t.Fatalf("NeedsAttention count = %d, want 2 (%+v)", len(att), att)
	}

	var deployReviewID, portReviewID string
	for _, f := range res.Findings {
		if f.OldMemoryID == "mem-deploy-1" {
			deployReviewID = f.ReviewID
		}
		if f.OldMemoryID == "mem-port-1" {
			portReviewID = f.ReviewID
		}
	}

	// Accept deploy conflict with keep_new -> writes #229 supersede chain.
	acc, err := db.ResolveMemoryConflict(ctx, MemoryConflictResolveRequest{
		ReviewID: deployReviewID,
		Decision: "accept",
		Action:   string(ConflictRecommendKeepNew),
		Actor:    "alice",
	})
	if err != nil {
		t.Fatalf("ResolveMemoryConflict(accept): %v", err)
	}
	if acc.KeptMemoryID != "mem-deploy-2" || len(acc.SupersededIDs) != 1 || acc.SupersededIDs[0] != "mem-deploy-1" {
		t.Fatalf("unexpected accept response: %+v", acc)
	}
	row1After, _ := db.loadMemoryRow(ctx, "mem-deploy-1")
	if !memorySuperseded(row1After.record) {
		t.Fatalf("mem-deploy-1 should be superseded after accept(keep_new)")
	}
	// Recall must no longer return mem-deploy-1 as current, and mem-deploy-2 should carry replaces.
	recallResp, err := db.KnowledgeMemory().Recall(ctx, KnowledgeMemoryRecallRequest{
		Query: "staging deploy Helm Kustomize",
	})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	sawNewWithReplaces := false
	for _, hit := range recallResp.Memories {
		if hit.Memory.ID == "mem-deploy-1" {
			t.Errorf("stale superseded memory mem-deploy-1 still returned as current by Recall")
		}
		if hit.Memory.ID == "mem-deploy-2" && len(hit.Replaces) == 1 && hit.Replaces[0].ID == "mem-deploy-1" {
			sawNewWithReplaces = true
		}
	}
	if !sawNewWithReplaces {
		t.Errorf("expected mem-deploy-2 in Recall with Replaces=[mem-deploy-1], got %+v", recallResp.Memories)
	}

	// Reject port conflict -> leaves NeedsAttention and is skipped on next scan.
	if _, err := db.ResolveMemoryConflict(ctx, MemoryConflictResolveRequest{
		ReviewID: portReviewID,
		Decision: "reject",
		Actor:    "alice",
		Reason:   "8080 is HTTP and 9090 is metrics, both live.",
	}); err != nil {
		t.Fatalf("ResolveMemoryConflict(reject): %v", err)
	}

	attAfter, err := db.NeedsAttention(ctx, 20)
	if err != nil {
		t.Fatalf("NeedsAttention after resolve: %v", err)
	}
	if len(attAfter) != 0 {
		t.Fatalf("expected 0 attention records after accept+reject, got %+v", attAfter)
	}

	// Re-scanning must skip the rejected port pair without calling the judge on it.
	res2, err := db.ScanMemoryConflicts(ctx, MemoryConflictsScanRequest{})
	if err != nil {
		t.Fatalf("second ScanMemoryConflicts: %v", err)
	}
	if res2.SkippedDecided < 1 {
		t.Errorf("expected SkippedDecided >= 1 for rejected pair, got %+v", res2)
	}
	for _, f := range res2.Findings {
		if f.OldMemoryID == "mem-port-1" || f.NewMemoryID == "mem-port-2" {
			t.Errorf("rejected pair was raised again: %+v", f)
		}
	}
}

func TestResolveMemoryConflictMergeAction(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForConflicts(t)

	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-m1",
		Scope:    MemoryScopeGlobal,
		Content:  "Backup runs daily at 02:00 UTC.",
	}); err != nil {
		t.Fatalf("save mem-m1: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "mem-m2",
		Scope:    MemoryScopeGlobal,
		Content:  "Backup writes to S3 bucket prod-backups.",
	}); err != nil {
		t.Fatalf("save mem-m2: %v", err)
	}

	res, err := db.ResolveMemoryConflict(ctx, MemoryConflictResolveRequest{
		OldMemoryID:    "mem-m1",
		NewMemoryID:    "mem-m2",
		Decision:       "accept",
		Action:         string(ConflictRecommendMerge),
		MergedMemoryID: "mem-merged",
		MergedContent:  "Backup runs daily at 02:00 UTC and writes to S3 bucket prod-backups.",
		Actor:          "bob",
	})
	if err != nil {
		t.Fatalf("ResolveMemoryConflict(merge): %v", err)
	}
	if res.MergedMemoryID != "mem-merged" || len(res.SupersededIDs) != 2 {
		t.Fatalf("unexpected merge response: %+v", res)
	}
	for _, oldID := range []string{"mem-m1", "mem-m2"} {
		row, err := db.loadMemoryRow(ctx, oldID)
		if err != nil || !memorySuperseded(row.record) {
			t.Errorf("expected %s to be superseded after merge (err=%v)", oldID, err)
		}
	}
}

func TestMemoryConflictScanAndResolveRespectCallerScope(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForConflicts(t)

	// User Alice has two conflicting memories.
	for _, m := range []MemorySaveRequest{
		{MemoryID: "alice-1", Scope: MemoryScopeUser, UserID: "alice", Content: "Alice prefers vim.", Entities: []ToolEntityInput{{Name: "alice-editor", Type: "Tool"}}},
		{MemoryID: "alice-2", Scope: MemoryScopeUser, UserID: "alice", Content: "Alice switched to neovim.", Entities: []ToolEntityInput{{Name: "alice-editor", Type: "Tool"}}},
		{MemoryID: "bob-1", Scope: MemoryScopeUser, UserID: "bob", Content: "Bob uses emacs.", Entities: []ToolEntityInput{{Name: "bob-editor", Type: "Tool"}}},
		{MemoryID: "bob-2", Scope: MemoryScopeUser, UserID: "bob", Content: "Bob switched to zed.", Entities: []ToolEntityInput{{Name: "bob-editor", Type: "Tool"}}},
	} {
		if _, err := db.SaveMemory(ctx, m); err != nil {
			t.Fatalf("save %s: %v", m.MemoryID, err)
		}
	}

	aliceCtx := WithCallerScope(ctx, CallerScope{
		Key: "key-alice",
		Memory: func(b MemoryBucket) bool {
			return b.UserID == "alice"
		},
	})

	scan, err := db.ScanMemoryConflicts(aliceCtx, MemoryConflictsScanRequest{DryRun: true})
	if err != nil {
		t.Fatalf("confined scan: %v", err)
	}
	if scan.ScannedMemories != 2 || len(scan.Findings) != 1 {
		t.Fatalf("alice confined scan = %+v, want 2 scanned memories and 1 finding", scan)
	}
	if scan.Findings[0].OldMemoryID != "alice-1" || scan.Findings[0].NewMemoryID != "alice-2" {
		t.Fatalf("alice saw unexpected pair: %+v", scan.Findings[0])
	}

	// Alice cannot resolve Bob's memories.
	_, err = db.ResolveMemoryConflict(aliceCtx, MemoryConflictResolveRequest{
		OldMemoryID: "bob-1",
		NewMemoryID: "bob-2",
		Decision:    "reject",
	})
	if !errors.Is(err, errMemoryBucketWithheld) {
		t.Fatalf("expected errMemoryBucketWithheld when alice resolves bob's pair, got %v", err)
	}
}

func TestMemoryConflictToolsViaToolboxCall(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForConflicts(t)
	tools := db.GraphRAGTools()

	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "tool-1",
		Scope:    MemoryScopeGlobal,
		Content:  "CI runs on Ubuntu 22.04.",
		Entities: []ToolEntityInput{{Name: "ci-runner", Type: "Tool"}},
	}); err != nil {
		t.Fatalf("save tool-1: %v", err)
	}
	if _, err := db.SaveMemory(ctx, MemorySaveRequest{
		MemoryID: "tool-2",
		Scope:    MemoryScopeGlobal,
		Content:  "CI upgraded to Ubuntu 24.04.",
		Entities: []ToolEntityInput{{Name: "ci-runner", Type: "Tool"}},
	}); err != nil {
		t.Fatalf("save tool-2: %v", err)
	}

	rawScan, err := tools.Call(ctx, "memory_conflicts_scan", json.RawMessage(`{"dry_run":true}`))
	if err != nil {
		t.Fatalf("toolbox memory_conflicts_scan: %v", err)
	}
	scanResp, ok := rawScan.(*MemoryConflictsScanResponse)
	if !ok || len(scanResp.Findings) != 1 {
		t.Fatalf("unexpected toolbox scan result: %T %+v", rawScan, rawScan)
	}

	rawRes, err := tools.Call(ctx, "memory_conflict_resolve", json.RawMessage(`{"old_memory_id":"tool-1","new_memory_id":"tool-2","decision":"accept","action":"keep_new"}`))
	if err != nil {
		t.Fatalf("toolbox memory_conflict_resolve: %v", err)
	}
	resResp, ok := rawRes.(*MemoryConflictResolveResponse)
	if !ok || resResp.KeptMemoryID != "tool-2" {
		t.Fatalf("unexpected toolbox resolve result: %T %+v", rawRes, rawRes)
	}
}
