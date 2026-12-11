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
	// DiagnosticNodeType is the vertical graph node type for a persisted
	// multi-layer execution evaluation report.
	DiagnosticNodeType = "DiagnosticReport"
	// DiagnosticIDPrefix prefixes diagnostic report node IDs.
	DiagnosticIDPrefix = "eval:"
	// DiagnosticEdgeDiagnosed links a DiagnosticReport to an AgentRun or step node.
	DiagnosticEdgeDiagnosed = "DIAGNOSED"
)

const (
	EvalVerdictPass    = "PASS"
	EvalVerdictFailure = "FAILURE"

	EvalFailureNone            = "NONE"
	EvalFailureContextual      = "CONTEXTUAL"
	EvalFailureKnowledge       = "KNOWLEDGE"
	EvalFailureReasoning       = "REASONING"
	EvalFailureFormatViolation = "FORMAT_VIOLATION"

	InterventionNone                  = "NONE"
	InterventionRetrievalFix          = "RETRIEVAL_FIX"
	InterventionStructuralConstraint  = "STRUCTURAL_CONSTRAINT"
	InterventionPromptRefinement      = "PROMPT_REFINEMENT"
	InterventionKnowledgeAugmentation = "KNOWLEDGE_AUGMENTATION"
	InterventionFineTune              = "FINE_TUNE"
)

// DiagnosticReport captures a multi-layered evaluation of one execution run or
// workflow instance, including grounding gate, context sufficiency, cognitive
// fault isolation, tool-verified quantitative reward, and the deterministic
// recommended intervention.
type DiagnosticReport struct {
	ID                      string    `json:"id"`
	ExecutionID             string    `json:"execution_id,omitempty"`
	InstanceID              string    `json:"instance_id,omitempty"`
	TaskCategory            string    `json:"task_category,omitempty"`
	OverallVerdict          string    `json:"overall_verdict"`
	Layer0Passed            *bool     `json:"layer0_passed,omitempty"`
	Layer0Confidence        float64   `json:"layer0_confidence,omitempty"`
	ContextSufficient       *bool     `json:"context_sufficient,omitempty"`
	ContextConfidence       float64   `json:"context_confidence,omitempty"`
	MissingInformation      []string  `json:"missing_information,omitempty"`
	ConflictingStatements   []string  `json:"conflicting_statements,omitempty"`
	FailureType             string    `json:"failure_type,omitempty"`
	FaultNodeID             string    `json:"fault_node_id,omitempty"`
	KnowledgeIndex          float64   `json:"knowledge_index,omitempty"`
	InfoGainTrace           []float64 `json:"infogain_trace,omitempty"`
	LowInfoGainSteps        []int     `json:"low_infogain_steps,omitempty"`
	TIRCorrectness          float64   `json:"tir_correctness,omitempty"`
	TIRFormatCompliance     float64   `json:"tir_format_compliance,omitempty"`
	TIRToolAccuracy         float64   `json:"tir_tool_accuracy,omitempty"`
	TIRComposite            float64   `json:"tir_composite,omitempty"`
	Diagnosis               string    `json:"diagnosis,omitempty"`
	TargetNodes             []string  `json:"target_nodes,omitempty"`
	RecommendedIntervention string    `json:"recommended_intervention"`
	CreatedAt               string    `json:"created_at,omitempty"`
}

// InterventionDecision is the deterministic output of SelectIntervention.
type InterventionDecision struct {
	Type    string   `json:"type"`
	Action  string   `json:"action"`
	Targets []string `json:"targets,omitempty"`
}

// SelectIntervention maps a DiagnosticReport deterministically to a concrete
// remediation action based on failure class, context sufficiency, Knowledge
// Index, and low-information-gain step count.
func SelectIntervention(r *DiagnosticReport) InterventionDecision {
	if r == nil || strings.EqualFold(r.OverallVerdict, EvalVerdictPass) {
		return InterventionDecision{Type: InterventionNone, Action: "No intervention required"}
	}
	if r.ContextSufficient != nil && !*r.ContextSufficient {
		return InterventionDecision{
			Type:    InterventionRetrievalFix,
			Action:  "Address knowledge graph or retrieval pipeline coverage gap",
			Targets: []string{"retrieval_pipeline"},
		}
	}
	if strings.EqualFold(r.FailureType, EvalFailureFormatViolation) {
		return InterventionDecision{
			Type:    InterventionStructuralConstraint,
			Action:  "Attach strict output schema constraint to target workflow nodes",
			Targets: r.TargetNodes,
		}
	}
	if strings.EqualFold(r.FailureType, EvalFailureReasoning) && len(r.LowInfoGainSteps) <= 2 && (r.KnowledgeIndex == 0 || r.KnowledgeIndex >= 0.8) {
		return InterventionDecision{
			Type:    InterventionPromptRefinement,
			Action:  "Refine prompt instructions on localized reasoning fault nodes",
			Targets: r.TargetNodes,
		}
	}
	if strings.EqualFold(r.FailureType, EvalFailureKnowledge) && r.KnowledgeIndex >= 0.6 {
		return InterventionDecision{
			Type:    InterventionKnowledgeAugmentation,
			Action:  "Record reusable experience/knowledge nodes for inference-time retrieval",
			Targets: r.TargetNodes,
		}
	}
	return InterventionDecision{
		Type:    InterventionFineTune,
		Action:  "Collect targeted curriculum examples for systematic model adaptation",
		Targets: r.TargetNodes,
	}
}

// EvalListRequest filters persisted DiagnosticReport nodes.
type EvalListRequest struct {
	ExecutionID  string `json:"execution_id,omitempty"`
	InstanceID   string `json:"instance_id,omitempty"`
	TaskCategory string `json:"task_category,omitempty"`
	FailureType  string `json:"failure_type,omitempty"`
	Verdict      string `json:"verdict,omitempty"`
	Limit        int    `json:"limit,omitempty"`
}

// EvalListResponse returns matching diagnostic reports, newest first.
type EvalListResponse struct {
	Reports []DiagnosticReport `json:"reports"`
}

// RecordEvaluation persists a DiagnosticReport node into the vertical graph,
// computes its deterministic RecommendedIntervention when unset, and links
// DIAGNOSED edges to the referenced execution run and fault node if present.
func (db *DB) RecordEvaluation(ctx context.Context, req DiagnosticReport) (*DiagnosticReport, error) {
	verdict := strings.ToUpper(strings.TrimSpace(req.OverallVerdict))
	if verdict == "" {
		verdict = EvalVerdictFailure
	}
	if verdict != EvalVerdictPass && verdict != EvalVerdictFailure {
		return nil, fmt.Errorf("cortexdb: eval_record: overall_verdict %q must be PASS or FAILURE", req.OverallVerdict)
	}
	req.OverallVerdict = verdict
	req.ExecutionID = strings.TrimSpace(req.ExecutionID)
	req.InstanceID = strings.TrimSpace(req.InstanceID)
	req.TaskCategory = strings.TrimSpace(req.TaskCategory)
	req.FailureType = strings.ToUpper(strings.TrimSpace(req.FailureType))
	req.FaultNodeID = strings.TrimSpace(req.FaultNodeID)

	if req.FaultNodeID != "" && len(req.TargetNodes) == 0 {
		req.TargetNodes = []string{req.FaultNodeID}
	}
	if req.TIRComposite == 0 && (req.TIRCorrectness > 0 || req.TIRFormatCompliance > 0 || req.TIRToolAccuracy > 0) {
		req.TIRComposite = math.Round((req.TIRCorrectness*req.TIRFormatCompliance*req.TIRToolAccuracy)*10000) / 10000
	}
	if strings.TrimSpace(req.RecommendedIntervention) == "" {
		req.RecommendedIntervention = SelectIntervention(&req).Type
	}
	if strings.TrimSpace(req.ID) == "" {
		req.ID = DiagnosticIDPrefix + generateID()
	} else if !strings.HasPrefix(req.ID, DiagnosticIDPrefix) {
		req.ID = DiagnosticIDPrefix + strings.TrimSpace(req.ID)
	}
	if strings.TrimSpace(req.CreatedAt) == "" {
		req.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}

	props := map[string]any{
		"execution_id":             req.ExecutionID,
		"instance_id":              req.InstanceID,
		"task_category":            req.TaskCategory,
		"overall_verdict":          req.OverallVerdict,
		"layer0_confidence":        req.Layer0Confidence,
		"context_confidence":       req.ContextConfidence,
		"missing_information":      req.MissingInformation,
		"conflicting_statements":   req.ConflictingStatements,
		"failure_type":             req.FailureType,
		"fault_node_id":            req.FaultNodeID,
		"knowledge_index":          req.KnowledgeIndex,
		"infogain_trace":           req.InfoGainTrace,
		"low_infogain_steps":       req.LowInfoGainSteps,
		"tir_correctness":          req.TIRCorrectness,
		"tir_format_compliance":    req.TIRFormatCompliance,
		"tir_tool_accuracy":        req.TIRToolAccuracy,
		"tir_composite":            req.TIRComposite,
		"diagnosis":                req.Diagnosis,
		"target_nodes":             req.TargetNodes,
		"recommended_intervention": req.RecommendedIntervention,
		"created_at":               req.CreatedAt,
	}
	if req.Layer0Passed != nil {
		props["layer0_passed"] = *req.Layer0Passed
	}
	if req.ContextSufficient != nil {
		props["context_sufficient"] = *req.ContextSufficient
	}

	content := fmt.Sprintf("Diagnostic %s [%s/%s]: %s", req.ID, req.OverallVerdict, req.FailureType, req.Diagnosis)
	if err := db.graph.UpsertNode(ctx, &graph.GraphNode{
		ID:         req.ID,
		NodeType:   DiagnosticNodeType,
		Content:    content,
		Properties: props,
	}); err != nil {
		return nil, fmt.Errorf("cortexdb: eval_record: upsert node: %w", err)
	}

	for _, targetID := range []string{req.ExecutionID, req.FaultNodeID} {
		if targetID == "" {
			continue
		}
		if targetNode, err := db.graph.GetNode(ctx, targetID); err == nil && targetNode != nil {
			_ = db.graph.UpsertEdge(ctx, &graph.GraphEdge{
				ID:         fmt.Sprintf("edge:eval:diagnosed:%s:%s", req.ID, targetID),
				FromNodeID: req.ID,
				ToNodeID:   targetID,
				EdgeType:   DiagnosticEdgeDiagnosed,
				Weight:     1.0,
				Properties: map[string]any{
					"verdict":      req.OverallVerdict,
					"failure_type": req.FailureType,
				},
			})
		}
	}

	return &req, nil
}

// ListEvaluations lists persisted DiagnosticReport nodes matching the request
// filters, ordered newest first.
func (db *DB) ListEvaluations(ctx context.Context, req EvalListRequest) (*EvalListResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	nodes, err := db.graph.ListNodes(ctx, &graph.GraphFilter{
		NodeTypes: []string{DiagnosticNodeType},
	})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: eval_list: %w", err)
	}

	out := make([]DiagnosticReport, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.NodeType != DiagnosticNodeType {
			continue
		}
		rep := diagnosticReportFromNode(n)
		if req.ExecutionID != "" && rep.ExecutionID != req.ExecutionID {
			continue
		}
		if req.InstanceID != "" && rep.InstanceID != req.InstanceID {
			continue
		}
		if req.TaskCategory != "" && !strings.EqualFold(rep.TaskCategory, req.TaskCategory) {
			continue
		}
		if req.FailureType != "" && !strings.EqualFold(rep.FailureType, req.FailureType) {
			continue
		}
		if req.Verdict != "" && !strings.EqualFold(rep.OverallVerdict, req.Verdict) {
			continue
		}
		out = append(out, rep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return &EvalListResponse{Reports: out}, nil
}

func diagnosticReportFromNode(n *graph.GraphNode) DiagnosticReport {
	p := n.Properties
	rep := DiagnosticReport{
		ID:                      n.ID,
		ExecutionID:             propString(p, "execution_id"),
		InstanceID:              propString(p, "instance_id"),
		TaskCategory:            propString(p, "task_category"),
		OverallVerdict:          propString(p, "overall_verdict"),
		Layer0Confidence:        propFloat(p, "layer0_confidence"),
		ContextConfidence:       propFloat(p, "context_confidence"),
		MissingInformation:      propStringSlice(p, "missing_information"),
		ConflictingStatements:   propStringSlice(p, "conflicting_statements"),
		FailureType:             propString(p, "failure_type"),
		FaultNodeID:             propString(p, "fault_node_id"),
		KnowledgeIndex:          propFloat(p, "knowledge_index"),
		InfoGainTrace:           propFloatSlice(p, "infogain_trace"),
		LowInfoGainSteps:        propIntSlice(p, "low_infogain_steps"),
		TIRCorrectness:          propFloat(p, "tir_correctness"),
		TIRFormatCompliance:     propFloat(p, "tir_format_compliance"),
		TIRToolAccuracy:         propFloat(p, "tir_tool_accuracy"),
		TIRComposite:            propFloat(p, "tir_composite"),
		Diagnosis:               propString(p, "diagnosis"),
		TargetNodes:             propStringSlice(p, "target_nodes"),
		RecommendedIntervention: propString(p, "recommended_intervention"),
		CreatedAt:               propString(p, "created_at"),
	}
	if b, ok := p["layer0_passed"].(bool); ok {
		rep.Layer0Passed = &b
	}
	if b, ok := p["context_sufficient"].(bool); ok {
		rep.ContextSufficient = &b
	}
	return rep
}

func propFloatSlice(props map[string]any, key string) []float64 {
	if props == nil {
		return nil
	}
	switch raw := props[key].(type) {
	case []float64:
		return append([]float64(nil), raw...)
	case []any:
		out := make([]float64, 0, len(raw))
		for _, v := range raw {
			switch n := v.(type) {
			case float64:
				out = append(out, n)
			case int:
				out = append(out, float64(n))
			}
		}
		return out
	}
	return nil
}

func propIntSlice(props map[string]any, key string) []int {
	if props == nil {
		return nil
	}
	switch raw := props[key].(type) {
	case []int:
		return append([]int(nil), raw...)
	case []any:
		out := make([]int, 0, len(raw))
		for _, v := range raw {
			switch n := v.(type) {
			case float64:
				out = append(out, int(n))
			case int:
				out = append(out, n)
			}
		}
		return out
	}
	return nil
}
