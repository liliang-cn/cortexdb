package cortexdb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEvaluationInterventionAndForgettingCircuitBreaker(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "eval_evo.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 1. Deterministic intervention routing across failure classes.
	ctxFalse := false
	ctxTrue := true
	r1, err := db.RecordEvaluation(ctx, DiagnosticReport{
		ExecutionID:       "run:1",
		TaskCategory:      "incident_triage",
		OverallVerdict:    EvalVerdictFailure,
		ContextSufficient: &ctxFalse,
		FailureType:       EvalFailureContextual,
		Diagnosis:         "missing service methods",
	})
	if err != nil || r1.RecommendedIntervention != InterventionRetrievalFix {
		t.Fatalf("expected RETRIEVAL_FIX, got err=%v rep=%+v", err, r1)
	}

	r2, err := db.RecordEvaluation(ctx, DiagnosticReport{
		ExecutionID:         "run:2",
		TaskCategory:        "incident_triage",
		OverallVerdict:      EvalVerdictFailure,
		ContextSufficient:   &ctxTrue,
		FailureType:         EvalFailureReasoning,
		FaultNodeID:         "causal_attribution",
		KnowledgeIndex:      0.91,
		InfoGainTrace:       []float64{0.34, 0.29, 0.22, 0.03, -0.01, 0.19},
		LowInfoGainSteps:    []int{4, 5},
		TIRCorrectness:      0.0,
		TIRFormatCompliance: 1.0,
		TIRToolAccuracy:     1.0,
		Diagnosis:           "premature hypothesis closure",
	})
	if err != nil || r2.RecommendedIntervention != InterventionPromptRefinement || r2.TIRComposite != 0 {
		t.Fatalf("expected PROMPT_REFINEMENT & TIRComposite=0, got err=%v rep=%+v", err, r2)
	}

	r3, err := db.RecordEvaluation(ctx, DiagnosticReport{
		ExecutionID:       "run:3",
		TaskCategory:      "incident_triage",
		OverallVerdict:    EvalVerdictFailure,
		ContextSufficient: &ctxTrue,
		FailureType:       EvalFailureFormatViolation,
		FaultNodeID:       "json_emitter",
	})
	if err != nil || r3.RecommendedIntervention != InterventionStructuralConstraint {
		t.Fatalf("expected STRUCTURAL_CONSTRAINT, got err=%v rep=%+v", err, r3)
	}

	// 2. Forgetting metrics: seed category "deploy_check" with 2 baseline PASSes then 2 recent FAILs -> trips WF-k & CFR!
	base := time.Now().UTC().Add(-10 * time.Minute)
	for i, verdict := range []string{EvalVerdictPass, EvalVerdictPass, EvalVerdictFailure, EvalVerdictFailure} {
		if _, err := db.RecordEvaluation(ctx, DiagnosticReport{
			TaskCategory:   "deploy_check",
			OverallVerdict: verdict,
			CreatedAt:      base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339Nano),
		}); err != nil {
			t.Fatalf("record deploy_check %d: %v", i, err)
		}
	}
	metrics, err := db.ComputeForgettingMetrics(ctx, EvolutionMetricsRequest{WindowK: 5})
	if err != nil {
		t.Fatalf("compute metrics: %v", err)
	}
	if !metrics.CircuitBreakerTripped || metrics.WindowedForgetting <= 0.03 {
		t.Fatalf("expected forgetting circuit breaker tripped, got %+v", metrics)
	}

	// 3. Graduated Validation Protocol: propose candidate, verify promotion is halted by circuit breaker, then force & rollback!
	cand, err := db.ProposeEvolution(ctx, EvolutionCandidate{
		TargetType:    "prompt",
		TargetID:      "causal_attribution",
		Summary:       "Evaluate config defaults with equal weight to API deprecations",
		DiagnosticID:  r2.ID,
		Performance:   0.92,
		CostUSD:       0.05,
		LatencyMS:     1200,
		CostBudgetUSD: 1.0,
		TimeBudgetMS:  10000,
	})
	if err != nil || cand.RiskTier != RiskTierCanary || cand.UtilityScore <= 0.8 {
		t.Fatalf("unexpected candidate: err=%v cand=%+v", err, cand)
	}
	if _, err := db.PromoteEvolution(ctx, EvolutionPromoteRequest{CandidateID: cand.ID}); err == nil || !strings.Contains(err.Error(), "circuit breaker") {
		t.Fatalf("expected promotion blocked by circuit breaker, got %v", err)
	}
	promoted, err := db.PromoteEvolution(ctx, EvolutionPromoteRequest{CandidateID: cand.ID, Force: true, Reason: "manual override"})
	if err != nil || promoted.Status != EvolutionPromoted {
		t.Fatalf("forced promote failed: err=%v cand=%+v", err, promoted)
	}
	rolled, err := db.RollbackEvolution(ctx, EvolutionRollbackRequest{CandidateID: cand.ID, Reason: "regression in canary"})
	if err != nil || rolled.Status != EvolutionRolledBack {
		t.Fatalf("rollback failed: err=%v cand=%+v", err, rolled)
	}
}

func TestExperienceAccumulationPromotionAndLearningGC(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "exp_gc.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 1. Save an experience to promote.
	exp1, err := db.SaveExperience(ctx, AgentExperience{
		TaskType:    "json_parsing",
		ActionTaken: "jq_recursive",
		Outcome:     "success",
		Lesson:      "Use recursive descent when parsing nested JSON with optional fields",
		Confidence:  0.9,
	})
	if err != nil {
		t.Fatalf("save exp1: %v", err)
	}

	// 2. Save an old stale experience (45 days old).
	staleTS := time.Now().UTC().Add(-45 * 24 * time.Hour).Format(time.RFC3339Nano)
	expStale, err := db.SaveExperience(ctx, AgentExperience{
		TaskType:       "legacy_check",
		ActionTaken:    "poll_v1",
		Outcome:        "failure",
		Lesson:         "Legacy endpoint times out on Mondays",
		Confidence:     0.6,
		CreatedAt:      staleTS,
		LastAccessedAt: staleTS,
	})
	if err != nil {
		t.Fatalf("save expStale: %v", err)
	}

	// 3. Save two contradicting experiences on the same (task_type, action_taken).
	t1 := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
	t2 := time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339Nano)
	expOld, err := db.SaveExperience(ctx, AgentExperience{
		TaskType:       "pool_tuning",
		ActionTaken:    "increase_timeout",
		Outcome:        "failure",
		Lesson:         "Increasing timeout alone did not help",
		Confidence:     0.65,
		CreatedAt:      t1,
		LastAccessedAt: t1,
	})
	if err != nil {
		t.Fatalf("save expOld: %v", err)
	}
	expNew, err := db.SaveExperience(ctx, AgentExperience{
		TaskType:       "pool_tuning",
		ActionTaken:    "increase_timeout",
		Outcome:        "success",
		Lesson:         "Increasing timeout from 10s to 30s resolved pool exhaustion",
		Confidence:     0.92,
		CreatedAt:      t2,
		LastAccessedAt: t2,
	})
	if err != nil {
		t.Fatalf("save expNew: %v", err)
	}

	// Recall should rank expNew high for pool exhaustion.
	recalled, err := db.RecallExperiences(ctx, ExperienceRecallRequest{Query: "pool exhaustion timeout"})
	if err != nil || len(recalled.Experiences) == 0 || recalled.Experiences[0].ID != expNew.ID {
		t.Fatalf("expected expNew recalled first, got err=%v resp=%+v", err, recalled)
	}

	// Promote exp1 -> curated Knowledge.
	if _, err := db.PromoteLearning(ctx, LearningPromoteRequest{ExperienceID: exp1.ID}); err != nil {
		t.Fatalf("promote exp1: %v", err)
	}

	// RunLearningGC should remove exp1 (promoted), expOld (contradicted), and expStale (expired), keeping expNew!
	gc, err := db.RunLearningGC(ctx, LearningGCRequest{MaxAgeDays: 30})
	if err != nil {
		t.Fatalf("learning gc: %v", err)
	}
	if gc.RemovedPromoted != 1 || gc.RemovedContradict != 1 || gc.RemovedExpired != 1 || gc.PromotionRate != 0.25 {
		t.Fatalf("unexpected GC report: %+v", gc)
	}
	_ = expStale
	_ = expOld

	afterGC, err := db.RecallExperiences(ctx, ExperienceRecallRequest{})
	if err != nil || len(afterGC.Experiences) != 1 || afterGC.Experiences[0].ID != expNew.ID {
		t.Fatalf("expected only expNew surviving GC, got %+v", afterGC)
	}
}

func TestSkillSelfImprovementRoutingAmendAndRollback(t *testing.T) {
	ctx := context.Background()
	db, err := Open(DefaultConfig(filepath.Join(t.TempDir(), "skill_evolve.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	highQ := SkillQuality{Safety: 0.9, Completeness: 0.9, Executability: 0.9, Maintainability: 0.9, CostAwareness: 0.9}
	_, _ = db.SaveSkill(ctx, SkillSaveRequest{
		Name:         "generic_deploy",
		Description:  "Deploy service updates to production cluster",
		Instructions: "Apply deployment manifest directly.",
		Quality:      highQ,
	})
	_, _ = db.SaveSkill(ctx, SkillSaveRequest{
		Name:         "canary_deploy",
		Description:  "Deploy service updates using progressive canary rollout",
		Instructions: "Roll out 1% canary, verify error budget, then promote.",
		Quality:      highQ,
	})

	// Observe generic_deploy failing 3 times on "canary_rollout", while canary_deploy succeeds 3 times!
	for i := 0; i < 3; i++ {
		obs, err := db.ObserveSkill(ctx, SkillObserveRequest{
			SkillName:   "generic_deploy",
			TaskPattern: "canary_rollout",
			Outcome:     "failure",
			Error:       "skipped canary metrics check",
		})
		if err != nil {
			t.Fatalf("observe generic_deploy: %v", err)
		}
		if i == 2 && !obs.NeedsAmendment {
			t.Fatalf("expected NeedsAmendment=true after 3 failures, got %+v", obs)
		}
		if _, err := db.ObserveSkill(ctx, SkillObserveRequest{
			SkillName:   "canary_deploy",
			TaskPattern: "canary_rollout",
			Outcome:     "success",
		}); err != nil {
			t.Fatalf("observe canary_deploy: %v", err)
		}
	}

	// Performance-based routing must rank canary_deploy ahead of generic_deploy on task_pattern="canary_rollout".
	routed, err := db.DiscoverSkills(ctx, SkillDiscoverRequest{
		Query:       "deploy service updates",
		TaskPattern: "canary_rollout",
		RankBy:      SkillRankByPerformance,
	})
	if err != nil || len(routed.Skills) != 2 || routed.Skills[0].Name != "canary_deploy" {
		t.Fatalf("expected canary_deploy ranked first by empirical performance, got err=%v skills=%+v", err, routed.Skills)
	}

	// Amend generic_deploy and verify revision bump + rollback restores v1 instructions!
	amended, err := db.AmendSkill(ctx, SkillAmendRequest{
		SkillName:    "generic_deploy",
		Instructions: "Check canary error rate before full rollout.",
		Reason:       "3 consecutive failures missing canary check",
		EvidenceIDs:  []string{"eval:1"},
	})
	if err != nil || amended.Revision != 2 || amended.Instructions != "Check canary error rate before full rollout." {
		t.Fatalf("amend skill failed: err=%v rec=%+v", err, amended)
	}
	rolled, err := db.RollbackSkill(ctx, SkillRollbackRequest{SkillName: "generic_deploy", Reason: "rollback test"})
	if err != nil || rolled.Revision != 1 || rolled.Instructions != "Apply deployment manifest directly." {
		t.Fatalf("rollback skill failed: err=%v rec=%+v", err, rolled)
	}
}
