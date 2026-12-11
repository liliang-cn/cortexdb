package eval

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

type evalConflictPair struct {
	name      string
	oldMem    cortexdb.MemorySaveRequest
	newMem    cortexdb.MemorySaveRequest
	verdict   cortexdb.MemoryConflictVerdict
	recommend cortexdb.MemoryConflictRecommendation
	query     string // recall query used to verify stale fact is gone after review
}

type evalFuncJudge func(ctx context.Context, pair cortexdb.MemoryConflictCandidate) (cortexdb.MemoryConflictJudgment, error)

func (f evalFuncJudge) Judge(ctx context.Context, pair cortexdb.MemoryConflictCandidate) (cortexdb.MemoryConflictJudgment, error) {
	return f(ctx, pair)
}

func paraphrasedConflictFixture() (conflicts []evalConflictPair, decoys []evalConflictPair) {
	conflicts = []evalConflictPair{
		// Group A: paraphrased updates backed by single-valued relations.
		{
			name: "deploy-tool-update",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "c1-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:   "Our payments worker rolls out using Helm charts.",
				Entities:  []cortexdb.ToolEntityInput{{Name: "payments", Type: "Service"}, {Name: "Helm", Type: "Tool"}},
				Relations: []cortexdb.ToolRelationInput{{From: "payments", To: "Helm", Type: "deploys_with"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "c1-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:   "Billing cluster manifests migrated to Kustomize overlays.",
				Entities:  []cortexdb.ToolEntityInput{{Name: "payments", Type: "Service"}, {Name: "Kustomize", Type: "Tool"}},
				Relations: []cortexdb.ToolRelationInput{{From: "payments", To: "Kustomize", Type: "deploys_with"}},
			},
			verdict: cortexdb.ConflictVerdictUpdate, recommend: cortexdb.ConflictRecommendKeepNew,
			query: "payments Helm Kustomize deploy",
		},
		{
			name: "warehouse-migration",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "c2-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:   "Primary analytics warehouse runs on BigQuery.",
				Entities:  []cortexdb.ToolEntityInput{{Name: "analytics", Type: "Service"}, {Name: "BigQuery", Type: "Tool"}},
				Relations: []cortexdb.ToolRelationInput{{From: "analytics", To: "BigQuery", Type: "hosted_on"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "c2-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:   "Reporting workloads shifted onto ClickHouse.",
				Entities:  []cortexdb.ToolEntityInput{{Name: "analytics", Type: "Service"}, {Name: "ClickHouse", Type: "Tool"}},
				Relations: []cortexdb.ToolRelationInput{{From: "analytics", To: "ClickHouse", Type: "hosted_on"}},
			},
			verdict: cortexdb.ConflictVerdictUpdate, recommend: cortexdb.ConflictRecommendKeepNew,
			query: "analytics BigQuery ClickHouse warehouse",
		},
		{
			name: "oncall-owner-change",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "c3-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:   "On-call escalation for checkout goes to Alice.",
				Entities:  []cortexdb.ToolEntityInput{{Name: "checkout", Type: "Service"}, {Name: "Alice", Type: "Person"}},
				Relations: []cortexdb.ToolRelationInput{{From: "checkout", To: "Alice", Type: "owned_by"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "c3-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:   "Bob took over primary rotation for checkout.",
				Entities:  []cortexdb.ToolEntityInput{{Name: "checkout", Type: "Service"}, {Name: "Bob", Type: "Person"}},
				Relations: []cortexdb.ToolRelationInput{{From: "checkout", To: "Bob", Type: "owned_by"}},
			},
			verdict: cortexdb.ConflictVerdictUpdate, recommend: cortexdb.ConflictRecommendKeepNew,
			query: "checkout owner Alice Bob",
		},
		// Group B: paraphrased free-text updates/contradictions/duplicates with shared entities (no relations).
		{
			name: "redis-ttl-paraphrase",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "c4-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Session cache expires keys after 300 seconds.",
				Entities: []cortexdb.ToolEntityInput{{Name: "redis-sessions", Type: "Service"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "c4-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Extended lifetime to half an hour for user tokens.",
				Entities: []cortexdb.ToolEntityInput{{Name: "redis-sessions", Type: "Service"}},
			},
			verdict: cortexdb.ConflictVerdictUpdate, recommend: cortexdb.ConflictRecommendKeepNew,
			query: "redis-sessions TTL 300 seconds half an hour",
		},
		{
			name: "ci-runner-paraphrase",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "c5-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Pre-prod pipelines compile on Ubuntu Jammy.",
				Entities: []cortexdb.ToolEntityInput{{Name: "staging-ci", Type: "Tool"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "c5-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Build fleet switched to Noble 24.04 containers.",
				Entities: []cortexdb.ToolEntityInput{{Name: "staging-ci", Type: "Tool"}},
			},
			verdict: cortexdb.ConflictVerdictUpdate, recommend: cortexdb.ConflictRecommendKeepNew,
			query: "staging-ci Ubuntu Jammy Noble 24.04",
		},
		{
			name: "gateway-limit-contradiction",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "c6-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Ingress rejects request payloads above 4 MB.",
				Entities: []cortexdb.ToolEntityInput{{Name: "api-gateway", Type: "Service"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "c6-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Body ceiling raised to 32 megabytes for uploads.",
				Entities: []cortexdb.ToolEntityInput{{Name: "api-gateway", Type: "Service"}},
			},
			verdict: cortexdb.ConflictVerdictContradiction, recommend: cortexdb.ConflictRecommendKeepNew,
			query: "api-gateway 4 MB 32 megabytes payload",
		},
		{
			name: "backup-duplicate-reworded",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "c7-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Nightly snapshots upload into the Frankfurt bucket.",
				Entities: []cortexdb.ToolEntityInput{{Name: "nightly-backups", Type: "Service"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "c7-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Daily database archives replicate to eu-central-1 Frankfurt.",
				Entities: []cortexdb.ToolEntityInput{{Name: "nightly-backups", Type: "Service"}},
			},
			verdict: cortexdb.ConflictVerdictDuplicate, recommend: cortexdb.ConflictRecommendKeepNew,
			query: "nightly-backups Frankfurt eu-central-1",
		},
		// Group C: entity-less updates (Tier 3 similarity fallback).
		{
			name: "standup-time-entityless",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "c8-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content: "Monday team standup meeting starts at 9am sharp.",
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "c8-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content: "Monday team standup meeting moved to 10am.",
			},
			verdict: cortexdb.ConflictVerdictUpdate, recommend: cortexdb.ConflictRecommendKeepNew,
			query: "Monday team standup meeting 9am 10am",
		},
	}

	decoys = []evalConflictPair{
		{
			name: "decoy-auth-lang-vs-jwt",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "d1-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Auth service is implemented in Go 1.25.",
				Entities: []cortexdb.ToolEntityInput{{Name: "auth-svc", Type: "Service"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "d1-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Auth service signs tokens with RS256 keys.",
				Entities: []cortexdb.ToolEntityInput{{Name: "auth-svc", Type: "Service"}},
			},
			verdict: cortexdb.ConflictVerdictCompatible,
		},
		{
			name: "decoy-search-port-vs-metrics",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "d2-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Search service listens on gRPC port 47821.",
				Entities: []cortexdb.ToolEntityInput{{Name: "search-svc", Type: "Service"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "d2-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Search service exports Prometheus metrics at /metrics.",
				Entities: []cortexdb.ToolEntityInput{{Name: "search-svc", Type: "Service"}},
			},
			verdict: cortexdb.ConflictVerdictCompatible,
		},
		{
			name: "decoy-ledger-storage-vs-audit",
			oldMem: cortexdb.MemorySaveRequest{
				MemoryID: "d3-v1", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Ledger stores entries in SQLite WAL mode.",
				Entities: []cortexdb.ToolEntityInput{{Name: "ledger-svc", Type: "Service"}},
			},
			newMem: cortexdb.MemorySaveRequest{
				MemoryID: "d3-v2", Scope: cortexdb.MemoryScopeGlobal,
				Content:  "Ledger writes an append-only audit trail for reviews.",
				Entities: []cortexdb.ToolEntityInput{{Name: "ledger-svc", Type: "Service"}},
			},
			verdict: cortexdb.ConflictVerdictCompatible,
		},
	}
	return conflicts, decoys
}

func activateEvalOntology(t *testing.T, db *cortexdb.DB) {
	t.Helper()
	str := cortexdb.OntologyDataType{Kind: cortexdb.OntologyDataString}
	if _, err := db.SaveOntologySchema(context.Background(), cortexdb.OntologySaveRequest{
		Schema: cortexdb.OntologySchema{
			SchemaID: "eval-ops",
			Name:     "Eval Ops",
			ObjectTypes: []cortexdb.OntologyObjectType{
				{APIName: "Service", PrimaryKey: "name", Properties: []cortexdb.OntologyProperty{{APIName: "name", DataType: str, Required: true}}},
				{APIName: "Tool", PrimaryKey: "name", Properties: []cortexdb.OntologyProperty{{APIName: "name", DataType: str, Required: true}}},
				{APIName: "Person", PrimaryKey: "name", Properties: []cortexdb.OntologyProperty{{APIName: "name", DataType: str, Required: true}}},
			},
			LinkTypes: []cortexdb.OntologyLinkType{
				{APIName: "deploys_with", A: cortexdb.OntologyLinkSide{APIName: "tool", ObjectTypeAPIName: "Service", Cardinality: cortexdb.OntologyCardinalityOne}, B: cortexdb.OntologyLinkSide{APIName: "services", ObjectTypeAPIName: "Tool", Cardinality: cortexdb.OntologyCardinalityMany}},
				{APIName: "hosted_on", A: cortexdb.OntologyLinkSide{APIName: "host", ObjectTypeAPIName: "Service", Cardinality: cortexdb.OntologyCardinalityOne}, B: cortexdb.OntologyLinkSide{APIName: "workloads", ObjectTypeAPIName: "Tool", Cardinality: cortexdb.OntologyCardinalityMany}},
				{APIName: "owned_by", A: cortexdb.OntologyLinkSide{APIName: "owner", ObjectTypeAPIName: "Service", Cardinality: cortexdb.OntologyCardinalityOne}, B: cortexdb.OntologyLinkSide{APIName: "services", ObjectTypeAPIName: "Person", Cardinality: cortexdb.OntologyCardinalityMany}},
			},
		},
		Activate: true,
	}); err != nil {
		t.Fatalf("SaveOntologySchema: %v", err)
	}
}

func TestMemoryConflictEvalParaphrased(t *testing.T) {
	conflicts, decoys := paraphrasedConflictFixture()
	allPairs := append(append([]evalConflictPair(nil), conflicts...), decoys...)

	pairIndex := map[[2]string]evalConflictPair{}
	for _, p := range allPairs {
		pairIndex[[2]string{p.oldMem.MemoryID, p.newMem.MemoryID}] = p
		pairIndex[[2]string{p.newMem.MemoryID, p.oldMem.MemoryID}] = p
	}

	refJudge := evalFuncJudge(func(_ context.Context, cand cortexdb.MemoryConflictCandidate) (cortexdb.MemoryConflictJudgment, error) {
		if p, ok := pairIndex[[2]string{cand.OldMemory.ID, cand.NewMemory.ID}]; ok {
			return cortexdb.MemoryConflictJudgment{
				Verdict:        p.verdict,
				Recommendation: p.recommend,
				Reason:         "reference judge: " + p.name,
			}, nil
		}
		return cortexdb.MemoryConflictJudgment{Verdict: cortexdb.ConflictVerdictCompatible, Reason: "unrelated pair"}, nil
	})

	for _, withOntology := range []bool{false, true} {
		modeName := "no_ontology"
		if withOntology {
			modeName = "with_ontology"
		}
		t.Run(modeName, func(t *testing.T) {
			ctx := context.Background()
			db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), modeName+".db")))
			if err != nil {
				t.Fatalf("open db: %v", err)
			}
			defer func() { _ = db.Close() }()

			if withOntology {
				activateEvalOntology(t, db)
			}

			// Seed old memories first, then new memories.
			for _, p := range allPairs {
				if _, err := db.SaveMemory(ctx, p.oldMem); err != nil {
					t.Fatalf("save old %s: %v", p.oldMem.MemoryID, err)
				}
			}
			for _, p := range allPairs {
				if _, err := db.SaveMemory(ctx, p.newMem); err != nil {
					t.Fatalf("save new %s: %v", p.newMem.MemoryID, err)
				}
			}

			// Axis 1: deterministic share caught BEFORE any judge runs (edge-closure reviews).
			preJudgeAtt, err := db.NeedsAttention(ctx, 100)
			if err != nil {
				t.Fatalf("pre-judge NeedsAttention: %v", err)
			}
			detCaught := map[string]bool{}
			for _, r := range preJudgeAtt {
				if r.State == cortexdb.StateNeedsReviewEdgeClosed {
					detCaught[r.Source] = true
				}
			}

			// Baseline: before review, count how many seeded stale facts are returned as current by recall.
			staleBefore := 0
			for _, p := range conflicts {
				rec, err := db.KnowledgeMemory().Recall(ctx, cortexdb.KnowledgeMemoryRecallRequest{Query: p.query, TopKMemories: 5})
				if err != nil {
					t.Fatalf("baseline recall %s: %v", p.name, err)
				}
				for _, h := range rec.Memories {
					if h.Memory.ID == p.oldMem.MemoryID {
						staleBefore++
						break
					}
				}
			}

			// Run conflict scan with reference judge.
			t0 := time.Now()
			scan, err := db.ScanMemoryConflicts(ctx, cortexdb.MemoryConflictsScanRequest{
				Judge: refJudge,
				Limit: 100,
			})
			elapsed := time.Since(t0)
			if err != nil {
				t.Fatalf("ScanMemoryConflicts: %v", err)
			}

			// Measure candidate recall and decoy ratio.
			foundConflict := map[string]bool{}
			decoyProposed := 0
			for _, f := range scan.Findings {
				p, ok := pairIndex[[2]string{f.OldMemoryID, f.NewMemoryID}]
				if !ok {
					decoyProposed++
					continue
				}
				if p.verdict == cortexdb.ConflictVerdictCompatible {
					decoyProposed++
				} else {
					foundConflict[p.name] = true
				}
			}
			// Include conflicts caught deterministically at write-time.
			for _, p := range conflicts {
				if detCaught["memory:"+p.oldMem.MemoryID] {
					foundConflict[p.name] = true
				}
			}

			// Resolve every raised finding via ResolveMemoryConflict (simulating human review).
			for _, f := range scan.Findings {
				if !f.Raised {
					continue
				}
				if _, err := db.ResolveMemoryConflict(ctx, cortexdb.MemoryConflictResolveRequest{
					ReviewID: f.ReviewID,
					Decision: "accept",
					Action:   string(cortexdb.ConflictRecommendKeepNew),
					Actor:    "eval-reviewer",
				}); err != nil {
					t.Fatalf("resolve %s: %v", f.ReviewID, err)
				}
			}
			for _, r := range preJudgeAtt {
				if r.State != cortexdb.StateNeedsReviewEdgeClosed {
					continue
				}
				// Find matching pair for the closed-edge review.
				for _, p := range conflicts {
					if r.Source == "memory:"+p.oldMem.MemoryID {
						if _, err := db.ResolveMemoryConflict(ctx, cortexdb.MemoryConflictResolveRequest{
							ReviewID:    r.ID,
							OldMemoryID: p.oldMem.MemoryID,
							NewMemoryID: p.newMem.MemoryID,
							Decision:    "accept",
							Action:      string(cortexdb.ConflictRecommendKeepNew),
							Actor:       "eval-reviewer",
						}); err != nil {
							t.Fatalf("resolve edge-closure %s: %v", r.ID, err)
						}
					}
				}
			}

			// After review: verify seeded stale facts are no longer returned as current,
			// and zero decoys were falsely superseded.
			staleAfter := 0
			for _, p := range conflicts {
				rec, err := db.KnowledgeMemory().Recall(ctx, cortexdb.KnowledgeMemoryRecallRequest{Query: p.query, TopKMemories: 5})
				if err != nil {
					t.Fatalf("post-review recall %s: %v", p.name, err)
				}
				for _, h := range rec.Memories {
					if h.Memory.ID == p.oldMem.MemoryID {
						staleAfter++
						break
					}
				}
			}
			falseSupersedes := 0
			for _, d := range decoys {
				m, err := db.GetMemory(ctx, cortexdb.MemoryGetRequest{MemoryID: d.oldMem.MemoryID})
				if err != nil {
					t.Fatalf("get decoy %s: %v", d.oldMem.MemoryID, err)
				}
				if sb, _ := m.Memory.Metadata["superseded_by"].(string); sb != "" {
					falseSupersedes++
				}
			}

			candidateRecall := float64(len(foundConflict)) / float64(len(conflicts))
			detShare := float64(len(detCaught)) / float64(len(conflicts))
			decoyRatio := float64(decoyProposed) / float64(max(1, len(foundConflict)))

			t.Logf("[%s] elapsed=%s det_pre_judge=%.1f%% (%d/%d) candidate_recall=%.1f%% (%d/%d) decoys_per_conflict=%.2f judge_calls=%d stale_in_recall=%d->%d false_supersedes=%d",
				modeName, elapsed.Round(time.Millisecond),
				detShare*100, len(detCaught), len(conflicts),
				candidateRecall*100, len(foundConflict), len(conflicts),
				decoyRatio, scan.JudgeCalls, staleBefore, staleAfter, falseSupersedes)

			if withOntology && len(detCaught) != 3 {
				t.Errorf("with ontology expected 3/3 single-valued conflicts caught before any judge runs, got %d", len(detCaught))
			}
			if candidateRecall < 1.0 {
				t.Errorf("candidate recall = %.2f (%d/%d), want 1.00", candidateRecall, len(foundConflict), len(conflicts))
			}
			if staleAfter != 0 {
				t.Errorf("stale facts still returned as current after review = %d (before=%d), want 0", staleAfter, staleBefore)
			}
			if falseSupersedes != 0 {
				t.Errorf("false supersedes on compatible decoys = %d, want 0", falseSupersedes)
			}
		})
	}
}
