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

// ExecutionCostStatsRequest queries cost-per-successful-completion, escalation
// rates, and latency percentiles across execution graph steps.
type ExecutionCostStatsRequest struct {
	// Agent optionally filters runs by Agent name.
	Agent string `json:"agent,omitempty"`
	// Kind optionally filters steps by Kind (e.g. "LLMCall", "ToolCall").
	Kind string `json:"kind,omitempty"`
	// ModelID optionally filters steps by recorded model_id.
	ModelID string `json:"model_id,omitempty"`
	// Since optionally excludes steps started before this RFC 3339 timestamp.
	Since string `json:"since,omitempty"`
	// Until optionally excludes steps started after this RFC 3339 timestamp.
	Until string `json:"until,omitempty"`
	// Limit caps the number of runs inspected (default 200, max 2000).
	Limit int `json:"limit,omitempty"`
}

// ExecutionCostGroup aggregates cost, reliability, escalation, and latency
// statistics for one (Name, Kind, ModelID) slice.
type ExecutionCostGroup struct {
	Name              string  `json:"name"`
	Kind              string  `json:"kind"`
	ModelID           string  `json:"model_id,omitempty"`
	TotalCalls        int     `json:"total_calls"`
	SucceededCalls    int     `json:"succeeded_calls"`
	FailedCalls       int     `json:"failed_calls"`
	SuccessRate       float64 `json:"success_rate"`
	TotalTokens       int64   `json:"total_tokens"`
	TotalCostUSD      float64 `json:"total_cost_usd"`
	CostPerSuccessUSD float64 `json:"cost_per_success_usd"`
	TotalEscalations  int     `json:"total_escalations,omitempty"`
	EscalationRate    float64 `json:"escalation_rate,omitempty"`
	AvgLatencyMS      float64 `json:"avg_latency_ms"`
	P50LatencyMS      int64   `json:"p50_latency_ms"`
	P95LatencyMS      int64   `json:"p95_latency_ms"`
}

// ExecutionCostStatsResponse reports overall and per-node/model cost efficiency.
type ExecutionCostStatsResponse struct {
	RunsInspected     int                  `json:"runs_inspected"`
	TotalCalls        int                  `json:"total_calls"`
	SucceededCalls    int                  `json:"succeeded_calls"`
	FailedCalls       int                  `json:"failed_calls"`
	SuccessRate       float64              `json:"success_rate"`
	TotalTokens       int64                `json:"total_tokens"`
	TotalCostUSD      float64              `json:"total_cost_usd"`
	CostPerSuccessUSD float64              `json:"cost_per_success_usd"`
	TotalEscalations  int                  `json:"total_escalations,omitempty"`
	EscalationRate    float64              `json:"escalation_rate,omitempty"`
	Groups            []ExecutionCostGroup `json:"groups"`
}

// ExecutionCostStats computes cost-performance analytics (including cost per
// successful completion, cascade escalation rate, and p50/p95 latency) across
// execution graph steps.
func (db *DB) ExecutionCostStats(ctx context.Context, req ExecutionCostStatsRequest) (*ExecutionCostStatsResponse, error) {
	var sinceTime, untilTime time.Time
	if s := strings.TrimSpace(req.Since); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, fmt.Errorf("cortexdb: execution_cost_stats: invalid since %q: %w", s, err)
		}
		sinceTime = t
	}
	if u := strings.TrimSpace(req.Until); u != "" {
		t, err := time.Parse(time.RFC3339Nano, u)
		if err != nil {
			return nil, fmt.Errorf("cortexdb: execution_cost_stats: invalid until %q: %w", u, err)
		}
		untilTime = t
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}

	runs, err := db.ListRuns(ctx, RunQuery{Agent: req.Agent, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: execution_cost_stats: %w", err)
	}

	wantKind := strings.TrimSpace(req.Kind)
	wantModel := strings.TrimSpace(req.ModelID)

	type groupKey struct {
		name    string
		kind    string
		modelID string
	}
	type acc struct {
		key       groupKey
		total     int
		succeeded int
		failed    int
		tokens    int64
		cost      float64
		esc       int
		latencies []int64
	}
	groups := map[groupKey]*acc{}
	resp := &ExecutionCostStatsResponse{
		RunsInspected: len(runs),
		Groups:        []ExecutionCostGroup{},
	}

	for _, run := range runs {
		steps, err := db.runSteps(ctx, run.ID)
		if err != nil {
			return nil, fmt.Errorf("cortexdb: execution_cost_stats: steps for %s: %w", run.ID, err)
		}
		for _, st := range steps {
			if st.Status == ExecutionRunning {
				continue
			}
			if wantKind != "" && !strings.EqualFold(st.Kind, wantKind) {
				continue
			}
			if wantModel != "" && !strings.EqualFold(st.ModelID, wantModel) {
				continue
			}
			if !sinceTime.IsZero() && !st.StartedAt.IsZero() && st.StartedAt.Before(sinceTime) {
				continue
			}
			if !untilTime.IsZero() && !st.StartedAt.IsZero() && st.StartedAt.After(untilTime) {
				continue
			}

			k := groupKey{name: st.Name, kind: st.Kind, modelID: st.ModelID}
			g := groups[k]
			if g == nil {
				g = &acc{key: k}
				groups[k] = g
			}
			g.total++
			resp.TotalCalls++
			if st.Status == ExecutionDone {
				g.succeeded++
				resp.SucceededCalls++
			} else {
				g.failed++
				resp.FailedCalls++
			}
			g.tokens += st.Tokens
			resp.TotalTokens += st.Tokens
			g.cost += st.CostUSD
			resp.TotalCostUSD += st.CostUSD
			g.esc += st.Escalations
			resp.TotalEscalations += st.Escalations
			if st.LatencyMS > 0 {
				g.latencies = append(g.latencies, st.LatencyMS)
			}
		}
	}

	if resp.TotalCalls > 0 {
		resp.SuccessRate = roundMetric4(float64(resp.SucceededCalls) / float64(resp.TotalCalls))
		resp.EscalationRate = roundMetric4(float64(resp.TotalEscalations) / float64(resp.TotalCalls))
	}
	resp.TotalCostUSD = roundMetric6(resp.TotalCostUSD)
	if resp.SucceededCalls > 0 {
		resp.CostPerSuccessUSD = roundMetric6(resp.TotalCostUSD / float64(resp.SucceededCalls))
	}

	out := make([]ExecutionCostGroup, 0, len(groups))
	for _, g := range groups {
		row := ExecutionCostGroup{
			Name:             g.key.name,
			Kind:             g.key.kind,
			ModelID:          g.key.modelID,
			TotalCalls:       g.total,
			SucceededCalls:   g.succeeded,
			FailedCalls:      g.failed,
			TotalTokens:      g.tokens,
			TotalCostUSD:     roundMetric6(g.cost),
			TotalEscalations: g.esc,
		}
		if g.total > 0 {
			row.SuccessRate = roundMetric4(float64(g.succeeded) / float64(g.total))
			row.EscalationRate = roundMetric4(float64(g.esc) / float64(g.total))
		}
		if g.succeeded > 0 {
			row.CostPerSuccessUSD = roundMetric6(g.cost / float64(g.succeeded))
		}
		if len(g.latencies) > 0 {
			sort.Slice(g.latencies, func(i, j int) bool { return g.latencies[i] < g.latencies[j] })
			var sum int64
			for _, l := range g.latencies {
				sum += l
			}
			row.AvgLatencyMS = roundMetric4(float64(sum) / float64(len(g.latencies)))
			row.P50LatencyMS = percentileInt64(g.latencies, 0.50)
			row.P95LatencyMS = percentileInt64(g.latencies, 0.95)
		}
		out = append(out, row)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalCostUSD != out[j].TotalCostUSD {
			return out[i].TotalCostUSD > out[j].TotalCostUSD
		}
		if out[i].TotalCalls != out[j].TotalCalls {
			return out[i].TotalCalls > out[j].TotalCalls
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ModelID < out[j].ModelID
	})
	resp.Groups = out
	return resp, nil
}

func percentileInt64(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func roundMetric4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func roundMetric6(v float64) float64 {
	return math.Round(v*1000000) / 1000000
}

// Suppress unused import check if graph is needed in future extensions.
var _ = (*graph.GraphNode)(nil)
