package cortexdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const (
	// SkillRevisionNodeType stores versioned snapshots of a Skill prior to an amendment.
	SkillRevisionNodeType = "SkillRevision"
	// SkillRevisionIDPrefix prefixes skill revision snapshot node IDs.
	SkillRevisionIDPrefix = "skill_rev:"
	// SkillEdgeAmendedFrom links a Skill to its prior SkillRevision snapshot.
	SkillEdgeAmendedFrom = "AMENDED_FROM"

	SkillRankByQuality     = "quality"
	SkillRankByPerformance = "performance"
)

// SkillObserveRequest attaches a runtime execution outcome to a Skill node so
// routing and automated amendment decisions use empirical performance.
type SkillObserveRequest struct {
	SkillName   string `json:"skill_name"`
	TaskPattern string `json:"task_pattern,omitempty"`
	Outcome     string `json:"outcome"` // "success" | "failure"
	Error       string `json:"error,omitempty"`
	ExecutionID string `json:"execution_id,omitempty"`
}

// SkillObserveResponse returns updated empirical statistics for the Skill.
type SkillObserveResponse struct {
	SkillName          string  `json:"skill_name"`
	ExecutionCount     int     `json:"execution_count"`
	SuccessCount       int     `json:"success_count"`
	FailureCount       int     `json:"failure_count"`
	SuccessRate        float64 `json:"success_rate"`
	PatternSuccessRate float64 `json:"pattern_success_rate,omitempty"`
	NeedsAmendment     bool    `json:"needs_amendment"`
}

// SkillAmendRequest creates a versioned, evidence-grounded amendment of an
// existing Skill node while archiving the prior revision for instant rollback.
type SkillAmendRequest struct {
	SkillName     string        `json:"skill_name"`
	Description   string        `json:"description,omitempty"`
	Instructions  string        `json:"instructions,omitempty"`
	Tags          []string      `json:"tags,omitempty"`
	RequiredTools []string      `json:"required_tools,omitempty"`
	Quality       *SkillQuality `json:"quality,omitempty"`
	Reason        string        `json:"reason,omitempty"`
	EvidenceIDs   []string      `json:"evidence_ids,omitempty"`
}

// SkillRollbackRequest reverts a Skill node to its previous revision (or a
// specific revision number).
type SkillRollbackRequest struct {
	SkillName       string `json:"skill_name"`
	TargetRevision  int    `json:"target_revision,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// ObserveSkill records one execution outcome against a Skill node, updating
// overall and per-task-pattern success rates and retaining recent failure notes.
func (db *DB) ObserveSkill(ctx context.Context, req SkillObserveRequest) (*SkillObserveResponse, error) {
	name := strings.TrimSpace(req.SkillName)
	if name == "" {
		return nil, fmt.Errorf("cortexdb: skill_observe: skill_name is required")
	}
	outcome := strings.ToLower(strings.TrimSpace(req.Outcome))
	if outcome != "success" && outcome != "failure" {
		return nil, fmt.Errorf("cortexdb: skill_observe: outcome %q must be success or failure", req.Outcome)
	}
	nodeID := skillNodeID(name)
	node, err := db.graph.GetNode(ctx, nodeID)
	if err != nil || node == nil || node.NodeType != SkillNodeType {
		return nil, fmt.Errorf("cortexdb: skill_observe: skill %q not found", name)
	}
	if node.Properties == nil {
		node.Properties = map[string]any{}
	}

	execCount := propInt(node.Properties, "execution_count") + 1
	succCount := propInt(node.Properties, "success_count")
	failCount := propInt(node.Properties, "failure_count")
	if outcome == "success" {
		succCount++
	} else {
		failCount++
	}
	rate := roundMetric4(float64(succCount) / float64(execCount))

	node.Properties["execution_count"] = execCount
	node.Properties["success_count"] = succCount
	node.Properties["failure_count"] = failCount
	node.Properties["success_rate"] = rate

	pattern := strings.ToLower(strings.TrimSpace(req.TaskPattern))
	var patternRate float64
	if pattern != "" {
		stats := extractPatternStats(node.Properties["pattern_stats"])
		ps := stats[pattern]
		ps.total++
		if outcome == "success" {
			ps.success++
		}
		stats[pattern] = ps
		patternRate = roundMetric4(float64(ps.success) / float64(ps.total))
		encoded := make(map[string]any, len(stats))
		for k, v := range stats {
			encoded[k] = map[string]any{"total": v.total, "success": v.success}
		}
		node.Properties["pattern_stats"] = encoded
	}

	if outcome == "failure" {
		failures := propStringSlice(node.Properties, "recent_failures")
		entry := strings.TrimSpace(req.Error)
		if entry == "" {
			entry = "failed"
		}
		if req.ExecutionID != "" {
			entry = req.ExecutionID + ": " + entry
		}
		failures = append(failures, entry)
		if len(failures) > 10 {
			failures = failures[len(failures)-10:]
		}
		node.Properties["recent_failures"] = failures
	}
	node.Properties["updated_at"] = time.Now().UTC().Format(time.RFC3339)
	node.ValidFrom = time.Time{}

	if err := db.graph.UpsertNode(ctx, node); err != nil {
		return nil, fmt.Errorf("cortexdb: skill_observe: update node: %w", err)
	}
	return &SkillObserveResponse{
		SkillName:          name,
		ExecutionCount:     execCount,
		SuccessCount:       succCount,
		FailureCount:       failCount,
		SuccessRate:        rate,
		PatternSuccessRate: patternRate,
		NeedsAmendment:     execCount >= 3 && rate < 0.6,
	}, nil
}

// AmendSkill snapshots the current Skill into a SkillRevision node, links
// AMENDED_FROM, increments revision, computes a new content hash, and updates
// the active Skill definition.
func (db *DB) AmendSkill(ctx context.Context, req SkillAmendRequest) (*SkillRecord, error) {
	name := strings.TrimSpace(req.SkillName)
	if name == "" {
		return nil, fmt.Errorf("cortexdb: skill_amend: skill_name is required")
	}
	nodeID := skillNodeID(name)
	node, err := db.graph.GetNode(ctx, nodeID)
	if err != nil || node == nil || node.NodeType != SkillNodeType {
		return nil, fmt.Errorf("cortexdb: skill_amend: skill %q not found", name)
	}
	prev := skillRecordFromNode(node, true)
	prevRev := propInt(node.Properties, "revision")
	if prevRev <= 0 {
		prevRev = 1
	}

	// Snapshot prior state before applying amendment.
	revID := fmt.Sprintf("%s%s:v%d", SkillRevisionIDPrefix, name, prevRev)
	revProps := map[string]any{
		"skill_name":           name,
		"revision":             prevRev,
		"description":          prev.Description,
		"instructions":         prev.Instructions,
		"tags":                 prev.Tags,
		"required_tools":       prev.RequiredTools,
		"eval_safety":          prev.Quality.Safety,
		"eval_completeness":    prev.Quality.Completeness,
		"eval_executability":   prev.Quality.Executability,
		"eval_maintainability": prev.Quality.Maintainability,
		"eval_cost_awareness":  prev.Quality.CostAwareness,
		"content_hash":         skillContentHash(prev.Description, prev.Instructions),
		"archived_at":          time.Now().UTC().Format(time.RFC3339),
	}
	if err := db.graph.UpsertNode(ctx, &graph.GraphNode{
		ID:         revID,
		NodeType:   SkillRevisionNodeType,
		Content:    fmt.Sprintf("%s revision %d", name, prevRev),
		Properties: revProps,
	}); err != nil {
		return nil, fmt.Errorf("cortexdb: skill_amend: archive revision: %w", err)
	}

	saveReq := SkillSaveRequest{
		Name:          name,
		Description:   firstNonEmpty(strings.TrimSpace(req.Description), prev.Description),
		Instructions:  firstNonEmpty(req.Instructions, prev.Instructions),
		Tags:          prev.Tags,
		RequiredTools: prev.RequiredTools,
		Quality:       prev.Quality,
		Source:        prev.Source,
		Version:       fmt.Sprintf("v%d", prevRev+1),
	}
	if len(req.Tags) > 0 {
		saveReq.Tags = req.Tags
	}
	if len(req.RequiredTools) > 0 {
		saveReq.RequiredTools = req.RequiredTools
	}
	if req.Quality != nil {
		saveReq.Quality = *req.Quality
	}

	updated, err := db.SaveSkill(ctx, saveReq)
	if err != nil {
		return nil, err
	}

	// Re-attach runtime stats, new revision number, content hash, and amendment lineage.
	if freshNode, err := db.graph.GetNode(ctx, nodeID); err == nil && freshNode != nil {
		freshNode.Properties["revision"] = prevRev + 1
		freshNode.Properties["content_hash"] = skillContentHash(updated.Description, updated.Instructions)
		freshNode.Properties["last_amend_reason"] = strings.TrimSpace(req.Reason)
		freshNode.Properties["last_amend_evidence"] = req.EvidenceIDs
		for _, k := range []string{"execution_count", "success_count", "failure_count", "success_rate", "pattern_stats", "recent_failures"} {
			if v, ok := node.Properties[k]; ok {
				freshNode.Properties[k] = v
			}
		}
		freshNode.ValidFrom = time.Time{}
		_ = db.graph.UpsertNode(ctx, freshNode)
	}
	_ = db.graph.UpsertEdge(ctx, &graph.GraphEdge{
		ID:         fmt.Sprintf("edge:skill:amended:%s:v%d", name, prevRev),
		FromNodeID: nodeID,
		ToNodeID:   revID,
		EdgeType:   SkillEdgeAmendedFrom,
		Weight:     1.0,
		Properties: map[string]any{
			"from_revision": prevRev,
			"to_revision":   prevRev + 1,
			"reason":        strings.TrimSpace(req.Reason),
			"evidence_ids":  req.EvidenceIDs,
		},
	})
	updated.Revision = prevRev + 1
	updated.ContentHash = skillContentHash(updated.Description, updated.Instructions)
	return updated, nil
}

// RollbackSkill restores a Skill node from its archived SkillRevision snapshot.
func (db *DB) RollbackSkill(ctx context.Context, req SkillRollbackRequest) (*SkillRecord, error) {
	name := strings.TrimSpace(req.SkillName)
	if name == "" {
		return nil, fmt.Errorf("cortexdb: skill_rollback: skill_name is required")
	}
	nodeID := skillNodeID(name)
	node, err := db.graph.GetNode(ctx, nodeID)
	if err != nil || node == nil || node.NodeType != SkillNodeType {
		return nil, fmt.Errorf("cortexdb: skill_rollback: skill %q not found", name)
	}
	curRev := propInt(node.Properties, "revision")
	targetRev := req.TargetRevision
	if targetRev <= 0 {
		targetRev = curRev - 1
	}
	if targetRev <= 0 {
		return nil, fmt.Errorf("cortexdb: skill_rollback: skill %q has no prior revision to roll back to", name)
	}
	revID := fmt.Sprintf("%s%s:v%d", SkillRevisionIDPrefix, name, targetRev)
	revNode, err := db.graph.GetNode(ctx, revID)
	if err != nil || revNode == nil {
		return nil, fmt.Errorf("cortexdb: skill_rollback: revision %d of %q not found", targetRev, name)
	}
	rp := revNode.Properties
	restored, err := db.SaveSkill(ctx, SkillSaveRequest{
		Name:          name,
		Description:   propString(rp, "description"),
		Instructions:  propString(rp, "instructions"),
		Tags:          propStringSlice(rp, "tags"),
		RequiredTools: propStringSlice(rp, "required_tools"),
		Quality: SkillQuality{
			Safety:          propFloat(rp, "eval_safety"),
			Completeness:    propFloat(rp, "eval_completeness"),
			Executability:   propFloat(rp, "eval_executability"),
			Maintainability: propFloat(rp, "eval_maintainability"),
			CostAwareness:   propFloat(rp, "eval_cost_awareness"),
		},
		Source:  propString(node.Properties, "source"),
		Version: fmt.Sprintf("v%d", targetRev),
	})
	if err != nil {
		return nil, err
	}
	if freshNode, err := db.graph.GetNode(ctx, nodeID); err == nil && freshNode != nil {
		freshNode.Properties["revision"] = targetRev
		freshNode.Properties["content_hash"] = skillContentHash(restored.Description, restored.Instructions)
		freshNode.Properties["last_rollback_reason"] = strings.TrimSpace(req.Reason)
		for _, k := range []string{"execution_count", "success_count", "failure_count", "success_rate", "pattern_stats"} {
			if v, ok := node.Properties[k]; ok {
				freshNode.Properties[k] = v
			}
		}
		freshNode.ValidFrom = time.Time{}
		_ = db.graph.UpsertNode(ctx, freshNode)
	}
	restored.Revision = targetRev
	restored.ContentHash = skillContentHash(restored.Description, restored.Instructions)
	return restored, nil
}

type patternStat struct {
	total   int
	success int
}

func extractPatternStats(raw any) map[string]patternStat {
	out := map[string]patternStat{}
	m, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			out[k] = patternStat{
				total:   propInt(sub, "total"),
				success: propInt(sub, "success"),
			}
		}
	}
	return out
}

func skillEmpiricalScore(props map[string]any, taskPattern string, fallbackQuality float64) float64 {
	if pattern := strings.ToLower(strings.TrimSpace(taskPattern)); pattern != "" {
		stats := extractPatternStats(props["pattern_stats"])
		if ps, ok := stats[pattern]; ok && ps.total > 0 {
			// Laplace-smoothed pattern success rate so small-sample perfect runs beat flaky high-volume ones.
			return math.Round(((float64(ps.success)+1.0)/(float64(ps.total)+2.0))*10000) / 10000
		}
	}
	execCount := propInt(props, "execution_count")
	if execCount > 0 {
		succCount := propInt(props, "success_count")
		return math.Round(((float64(succCount)+1.0)/(float64(execCount)+2.0))*10000) / 10000
	}
	return fallbackQuality
}

func skillContentHash(description, instructions string) string {
	h := sha256.Sum256([]byte(description + "\n---\n" + instructions))
	return hex.EncodeToString(h[:8])
}
