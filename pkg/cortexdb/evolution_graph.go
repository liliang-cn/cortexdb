package cortexdb

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const (
	// EvolutionNodeType represents a versioned candidate self-improvement
	// governed by graduated risk-tier validation.
	EvolutionNodeType = "EvolutionCandidate"
	// EvolutionIDPrefix prefixes evolution candidate node IDs.
	EvolutionIDPrefix = "evo:"

	RiskTierCanary  = "tier1_canary"
	RiskTierStaging = "tier2_staging"
	RiskTierAirlock = "tier3_airlock"

	EvolutionProposed   = "proposed"
	EvolutionPromoted   = "promoted"
	EvolutionRolledBack = "rolled_back"
	EvolutionRejected   = "rejected"
)

// EvolutionCandidate tracks one proposed adaptation (prompt refinement, skill
// amendment, schema constraint, or tool update) through graduated validation
// and rollback provenance.
type EvolutionCandidate struct {
	ID            string         `json:"id"`
	TargetType    string         `json:"target_type"`
	TargetID      string         `json:"target_id"`
	Summary       string         `json:"summary"`
	RiskTier      string         `json:"risk_tier"`
	Status        string         `json:"status"`
	DiagnosticID  string         `json:"diagnostic_id,omitempty"`
	Performance   float64        `json:"performance,omitempty"`
	CostUSD       float64        `json:"cost_usd,omitempty"`
	LatencyMS     float64        `json:"latency_ms,omitempty"`
	CostBudgetUSD float64        `json:"cost_budget_usd,omitempty"`
	TimeBudgetMS  float64        `json:"time_budget_ms,omitempty"`
	UtilityScore  float64        `json:"utility_score,omitempty"`
	PreviousState map[string]any `json:"previous_state,omitempty"`
	ProposedState map[string]any `json:"proposed_state,omitempty"`
	Reason        string         `json:"reason,omitempty"`
	CreatedAt     string         `json:"created_at,omitempty"`
	UpdatedAt     string         `json:"updated_at,omitempty"`
}

// ComputeEvolutionUtility computes a balanced multi-objective utility score
// (50% performance, 25% cost headroom, 25% latency headroom) so candidates
// cannot game accuracy by spending unbounded tokens or latency.
func ComputeEvolutionUtility(perf, cost, latency, costBudget, timeBudget float64) float64 {
	if costBudget <= 0 {
		costBudget = 1.0
	}
	if timeBudget <= 0 {
		timeBudget = 30000.0
	}
	costScore := math.Max(0, 1.0-(cost/costBudget))
	timeScore := math.Max(0, 1.0-(latency/timeBudget))
	raw := 0.5*perf + 0.25*costScore + 0.25*timeScore
	return roundMetric4(raw)
}

// EvolutionPromoteRequest promotes a proposed evolution candidate if forgetting
// circuit breakers are clear (unless Force is set).
type EvolutionPromoteRequest struct {
	CandidateID string `json:"candidate_id"`
	Reason      string `json:"reason,omitempty"`
	Force       bool   `json:"force,omitempty"`
}

// EvolutionRollbackRequest marks an evolution candidate as rolled back and
// records an immutable decision entry.
type EvolutionRollbackRequest struct {
	CandidateID string `json:"candidate_id"`
	Reason      string `json:"reason,omitempty"`
}

// EvolutionMetricsRequest computes continual-learning forgetting and plasticity
// metrics from historical DiagnosticReport nodes grouped by task_category.
type EvolutionMetricsRequest struct {
	WindowK            int     `json:"window_k,omitempty"`
	MaxForgetting      float64 `json:"max_forgetting,omitempty"`
	MinResilience      float64 `json:"min_resilience,omitempty"`
}

// EvolutionCategoryStat summarizes baseline vs recent pass rates for one task category.
type EvolutionCategoryStat struct {
	TaskCategory string  `json:"task_category"`
	TotalReports int     `json:"total_reports"`
	BaselineRate float64 `json:"baseline_rate"`
	RecentRate   float64 `json:"recent_rate"`
	Delta        float64 `json:"delta"`
}

// EvolutionMetricsResponse reports continual-learning forgetting circuit
// breakers and plasticity indicators.
type EvolutionMetricsResponse struct {
	WindowK                          int                     `json:"window_k"`
	WindowedForgetting               float64                 `json:"windowed_forgetting"`
	CatastrophicForgettingResilience float64                 `json:"catastrophic_forgetting_resilience"`
	ExpandedBackwardTransfer         float64                 `json:"expanded_backward_transfer"`
	IncrementalPlasticity            float64                 `json:"incremental_plasticity"`
	CircuitBreakerTripped            bool                    `json:"circuit_breaker_tripped"`
	HaltReasons                      []string                `json:"halt_reasons,omitempty"`
	Categories                       []EvolutionCategoryStat `json:"categories"`
}

// ProposeEvolution persists an EvolutionCandidate node with risk tier,
// multi-objective utility score, and causal link to its triggering diagnostic.
func (db *DB) ProposeEvolution(ctx context.Context, req EvolutionCandidate) (*EvolutionCandidate, error) {
	req.TargetType = strings.ToLower(strings.TrimSpace(req.TargetType))
	req.TargetID = strings.TrimSpace(req.TargetID)
	req.Summary = strings.TrimSpace(req.Summary)
	if req.TargetType == "" || req.TargetID == "" || req.Summary == "" {
		return nil, fmt.Errorf("cortexdb: evolution_propose: target_type, target_id and summary are required")
	}
	req.RiskTier = strings.ToLower(strings.TrimSpace(req.RiskTier))
	if req.RiskTier == "" {
		switch req.TargetType {
		case "prompt":
			req.RiskTier = RiskTierCanary
		case "skill", "schema":
			req.RiskTier = RiskTierStaging
		default:
			req.RiskTier = RiskTierAirlock
		}
	}
	switch req.RiskTier {
	case RiskTierCanary, RiskTierStaging, RiskTierAirlock:
	default:
		return nil, fmt.Errorf("cortexdb: evolution_propose: invalid risk_tier %q", req.RiskTier)
	}
	if strings.TrimSpace(req.ID) == "" {
		req.ID = EvolutionIDPrefix + generateID()
	} else if !strings.HasPrefix(req.ID, EvolutionIDPrefix) {
		req.ID = EvolutionIDPrefix + strings.TrimSpace(req.ID)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	req.Status = EvolutionProposed
	req.CreatedAt = now
	req.UpdatedAt = now
	if req.UtilityScore == 0 && req.Performance > 0 {
		req.UtilityScore = ComputeEvolutionUtility(req.Performance, req.CostUSD, req.LatencyMS, req.CostBudgetUSD, req.TimeBudgetMS)
	}

	if err := db.upsertEvolutionNode(ctx, req); err != nil {
		return nil, fmt.Errorf("cortexdb: evolution_propose: %w", err)
	}
	return &req, nil
}

// PromoteEvolution promotes a candidate after checking continual-learning
// forgetting circuit breakers (WF-k <= 0.03 and CFR >= 0.90 unless forced).
func (db *DB) PromoteEvolution(ctx context.Context, req EvolutionPromoteRequest) (*EvolutionCandidate, error) {
	cand, err := db.getEvolutionCandidate(ctx, req.CandidateID)
	if err != nil {
		return nil, fmt.Errorf("cortexdb: evolution_promote: %w", err)
	}
	if !req.Force {
		metrics, err := db.ComputeForgettingMetrics(ctx, EvolutionMetricsRequest{})
		if err == nil && metrics.CircuitBreakerTripped {
			return nil, fmt.Errorf("cortexdb: evolution_promote: halted by anti-forgetting circuit breaker: %s", strings.Join(metrics.HaltReasons, "; "))
		}
	}
	cand.Status = EvolutionPromoted
	cand.Reason = strings.TrimSpace(req.Reason)
	cand.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err := db.upsertEvolutionNode(ctx, *cand); err != nil {
		return nil, fmt.Errorf("cortexdb: evolution_promote: %w", err)
	}
	_, _ = db.RecordDecision(ctx, DecisionRecordRequest{
		Kind:    "evolution",
		Verdict: EvolutionPromoted,
		Note:    fmt.Sprintf("promoted %s (%s/%s, tier=%s, utility=%.4f): %s", cand.ID, cand.TargetType, cand.TargetID, cand.RiskTier, cand.UtilityScore, cand.Reason),
		Subject: cand.ID,
	})
	return cand, nil
}

// RollbackEvolution reverts a candidate's status to rolled_back and records an
// immutable rollback decision in the provenance ledger.
func (db *DB) RollbackEvolution(ctx context.Context, req EvolutionRollbackRequest) (*EvolutionCandidate, error) {
	cand, err := db.getEvolutionCandidate(ctx, req.CandidateID)
	if err != nil {
		return nil, fmt.Errorf("cortexdb: evolution_rollback: %w", err)
	}
	cand.Status = EvolutionRolledBack
	cand.Reason = strings.TrimSpace(req.Reason)
	cand.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err := db.upsertEvolutionNode(ctx, *cand); err != nil {
		return nil, fmt.Errorf("cortexdb: evolution_rollback: %w", err)
	}
	_, _ = db.RecordDecision(ctx, DecisionRecordRequest{
		Kind:    "evolution",
		Verdict: EvolutionRolledBack,
		Note:    fmt.Sprintf("rolled back %s (%s/%s): %s", cand.ID, cand.TargetType, cand.TargetID, cand.Reason),
		Subject: cand.ID,
	})
	return cand, nil
}

// ComputeForgettingMetrics computes Windowed Forgetting (WF-k), Catastrophic
// Forgetting Resilience (CFR), Expanded Backward Transfer (EBWT), and
// Incremental Plasticity (IP) across historical DiagnosticReport categories.
func (db *DB) ComputeForgettingMetrics(ctx context.Context, req EvolutionMetricsRequest) (*EvolutionMetricsResponse, error) {
	windowK := req.WindowK
	if windowK <= 0 {
		windowK = 5
	}
	maxForgetting := req.MaxForgetting
	if maxForgetting <= 0 {
		maxForgetting = 0.03
	}
	minResilience := req.MinResilience
	if minResilience <= 0 {
		minResilience = 0.90
	}

	listed, err := db.ListEvaluations(ctx, EvalListRequest{Limit: 500})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: evolution_metrics: %w", err)
	}
	// Group chronologically (oldest -> newest) by task_category.
	byCat := map[string][]DiagnosticReport{}
	catFirstSeen := map[string]string{}
	for i := len(listed.Reports) - 1; i >= 0; i-- {
		rep := listed.Reports[i]
		cat := rep.TaskCategory
		if cat == "" {
			cat = "default"
		}
		byCat[cat] = append(byCat[cat], rep)
		if _, ok := catFirstSeen[cat]; !ok {
			catFirstSeen[cat] = rep.CreatedAt
		}
	}

	cats := make([]string, 0, len(byCat))
	for c := range byCat {
		cats = append(cats, c)
	}
	sort.Slice(cats, func(i, j int) bool {
		if catFirstSeen[cats[i]] != catFirstSeen[cats[j]] {
			return catFirstSeen[cats[i]] < catFirstSeen[cats[j]]
		}
		return cats[i] < cats[j]
	})

	resp := &EvolutionMetricsResponse{
		WindowK:                          windowK,
		CatastrophicForgettingResilience: 1.0,
		Categories:                       make([]EvolutionCategoryStat, 0, len(cats)),
	}
	if len(cats) == 0 {
		return resp, nil
	}

	var (
		sumBaseline float64
		sumRecent   float64
		priorCount  int
		sumBWT      float64
		newRateSum  float64
		newCount    int
	)
	for idx, cat := range cats {
		reps := byCat[cat]
		split := len(reps) / 2
		if split == 0 {
			// Single-sample or newly introduced category contributes to Incremental Plasticity.
			rate := passRate(reps)
			resp.Categories = append(resp.Categories, EvolutionCategoryStat{
				TaskCategory: cat,
				TotalReports: len(reps),
				BaselineRate: rate,
				RecentRate:   rate,
				Delta:        0,
			})
			newRateSum += rate
			newCount++
			continue
		}
		baseRate := passRate(reps[:split])
		recRate := passRate(reps[split:])
		delta := roundMetric4(recRate - baseRate)
		resp.Categories = append(resp.Categories, EvolutionCategoryStat{
			TaskCategory: cat,
			TotalReports: len(reps),
			BaselineRate: baseRate,
			RecentRate:   recRate,
			Delta:        delta,
		})
		sumBaseline += baseRate
		sumRecent += recRate
		priorCount++
		if delta > 0 {
			sumBWT += delta
		}
		if idx == len(cats)-1 && newCount == 0 {
			newRateSum += recRate
			newCount++
		}
	}

	// Compute Windowed Forgetting over the last k multi-sample categories.
	var multiStats []EvolutionCategoryStat
	for _, st := range resp.Categories {
		if st.TotalReports >= 2 {
			multiStats = append(multiStats, st)
		}
	}
	if len(multiStats) > 0 {
		start := len(multiStats) - windowK
		if start < 0 {
			start = 0
		}
		window := multiStats[start:]
		var dropSum float64
		for _, st := range window {
			if st.Delta < 0 {
				dropSum += -st.Delta
			}
		}
		resp.WindowedForgetting = roundMetric4(dropSum / float64(len(window)))
	}
	if sumBaseline > 0 {
		resp.CatastrophicForgettingResilience = roundMetric4(sumRecent / sumBaseline)
	}
	if priorCount > 0 {
		resp.ExpandedBackwardTransfer = roundMetric4(sumBWT / float64(priorCount))
	}
	if newCount > 0 {
		resp.IncrementalPlasticity = roundMetric4(newRateSum / float64(newCount))
	}

	if resp.WindowedForgetting > maxForgetting {
		resp.CircuitBreakerTripped = true
		resp.HaltReasons = append(resp.HaltReasons, fmt.Sprintf("windowed_forgetting %.4f exceeds %.4f", resp.WindowedForgetting, maxForgetting))
	}
	if priorCount > 0 && resp.CatastrophicForgettingResilience < minResilience {
		resp.CircuitBreakerTripped = true
		resp.HaltReasons = append(resp.HaltReasons, fmt.Sprintf("catastrophic_forgetting_resilience %.4f below %.4f", resp.CatastrophicForgettingResilience, minResilience))
	}
	return resp, nil
}

func passRate(reps []DiagnosticReport) float64 {
	if len(reps) == 0 {
		return 0
	}
	passed := 0
	for _, r := range reps {
		if r.OverallVerdict == EvalVerdictPass {
			passed++
		}
	}
	return roundMetric4(float64(passed) / float64(len(reps)))
}

func (db *DB) upsertEvolutionNode(ctx context.Context, cand EvolutionCandidate) error {
	props := map[string]any{
		"target_type":     cand.TargetType,
		"target_id":       cand.TargetID,
		"summary":         cand.Summary,
		"risk_tier":       cand.RiskTier,
		"status":          cand.Status,
		"diagnostic_id":   cand.DiagnosticID,
		"performance":     cand.Performance,
		"cost_usd":        cand.CostUSD,
		"latency_ms":      cand.LatencyMS,
		"cost_budget_usd": cand.CostBudgetUSD,
		"time_budget_ms":  cand.TimeBudgetMS,
		"utility_score":   cand.UtilityScore,
		"previous_state":  cand.PreviousState,
		"proposed_state":  cand.ProposedState,
		"reason":          cand.Reason,
		"created_at":      cand.CreatedAt,
		"updated_at":      cand.UpdatedAt,
	}
	return db.graph.UpsertNode(ctx, &graph.GraphNode{
		ID:         cand.ID,
		NodeType:   EvolutionNodeType,
		Content:    fmt.Sprintf("[%s/%s] %s (%s)", cand.RiskTier, cand.Status, cand.Summary, cand.TargetID),
		Properties: props,
	})
}

func (db *DB) getEvolutionCandidate(ctx context.Context, id string) (*EvolutionCandidate, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("candidate_id is required")
	}
	if !strings.HasPrefix(id, EvolutionIDPrefix) {
		id = EvolutionIDPrefix + id
	}
	n, err := db.graph.GetNode(ctx, id)
	if err != nil || n == nil || n.NodeType != EvolutionNodeType {
		return nil, fmt.Errorf("candidate %q not found", id)
	}
	p := n.Properties
	cand := &EvolutionCandidate{
		ID:            n.ID,
		TargetType:    propString(p, "target_type"),
		TargetID:      propString(p, "target_id"),
		Summary:       propString(p, "summary"),
		RiskTier:      propString(p, "risk_tier"),
		Status:        propString(p, "status"),
		DiagnosticID:  propString(p, "diagnostic_id"),
		Performance:   propFloat(p, "performance"),
		CostUSD:       propFloat(p, "cost_usd"),
		LatencyMS:     propFloat(p, "latency_ms"),
		CostBudgetUSD: propFloat(p, "cost_budget_usd"),
		TimeBudgetMS:  propFloat(p, "time_budget_ms"),
		UtilityScore:  propFloat(p, "utility_score"),
		Reason:        propString(p, "reason"),
		CreatedAt:     propString(p, "created_at"),
		UpdatedAt:     propString(p, "updated_at"),
	}
	if m, ok := p["previous_state"].(map[string]any); ok {
		cand.PreviousState = m
	}
	if m, ok := p["proposed_state"].(map[string]any); ok {
		cand.ProposedState = m
	}
	return cand, nil
}
