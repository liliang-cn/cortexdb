package cortexdb

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const (
	// ExperienceNodeType is the vertical graph node type for action-level
	// operational experiences extracted from agent executions.
	ExperienceNodeType = "Experience"
	// ExperienceIDPrefix prefixes experience node IDs.
	ExperienceIDPrefix = "exp:"
	// ExperienceEdgeExtractedFrom links an Experience to the execution step that produced it.
	ExperienceEdgeExtractedFrom = "EXTRACTED_FROM"
	// ExperienceEdgePromotedTo links an Experience to the curated knowledge node it became.
	ExperienceEdgePromotedTo = "PROMOTED_TO"

	ProvenanceAutonomous = "autonomous"
	ProvenanceCurated    = "curated"

	defaultExperienceHalfLifeDays = 90.0
	defaultLearningGCTTLNDays     = 30
)

// AgentExperience is an action-level operational lesson captured from an
// execution step for inference-time knowledge augmentation.
type AgentExperience struct {
	ID             string  `json:"id"`
	TaskType       string  `json:"task_type"`
	ActionTaken    string  `json:"action_taken"`
	ContextSummary string  `json:"context_summary,omitempty"`
	Outcome        string  `json:"outcome"`
	Lesson         string  `json:"lesson"`
	SourceNodeID   string  `json:"source_node_id,omitempty"`
	Confidence     float64 `json:"confidence"`
	Provenance     string  `json:"provenance"`
	PromotedTo     string  `json:"promoted_to,omitempty"`
	SupersededBy   string  `json:"superseded_by,omitempty"`
	LastAccessedAt string  `json:"last_accessed_at,omitempty"`
	CreatedAt      string  `json:"created_at,omitempty"`
	Score          float64 `json:"score,omitempty"`
}

// ExperienceRecallRequest retrieves relevant operational experiences ranked by
// semantic/lexical similarity, confidence, and recency half-life decay.
type ExperienceRecallRequest struct {
	Query        string  `json:"query,omitempty"`
	TaskType     string  `json:"task_type,omitempty"`
	Outcome      string  `json:"outcome,omitempty"`
	Provenance   string  `json:"provenance,omitempty"`
	MinConf      float64 `json:"min_confidence,omitempty"`
	TopK         int     `json:"top_k,omitempty"`
	HalfLifeDays float64 `json:"half_life_days,omitempty"`
}

// ExperienceRecallResponse lists recalled operational experiences.
type ExperienceRecallResponse struct {
	Experiences []AgentExperience `json:"experiences"`
}

// LearningPromoteRequest promotes an autonomous experience into curated
// long-term knowledge and marks its provenance as curated.
type LearningPromoteRequest struct {
	ExperienceID string `json:"experience_id"`
	KnowledgeID  string `json:"knowledge_id,omitempty"`
	Title        string `json:"title,omitempty"`
}

// LearningPromoteResponse reports the promoted knowledge ID and updated record.
type LearningPromoteResponse struct {
	ExperienceID string `json:"experience_id"`
	KnowledgeID  string `json:"knowledge_id"`
	Provenance   string `json:"provenance"`
}

// LearningGCRequest configures garbage collection of stale, superseded, or
// already-promoted autonomous learning nodes.
type LearningGCRequest struct {
	MaxAgeDays int  `json:"max_age_days,omitempty"`
	DryRun     bool `json:"dry_run,omitempty"`
}

// LearningGCResponse summarizes autonomous learning garbage collection and the
// learnings-to-knowledge promotion rate.
type LearningGCResponse struct {
	TotalAutonomous   int      `json:"total_autonomous"`
	TotalCurated      int      `json:"total_curated"`
	PromotionRate     float64  `json:"promotion_rate"`
	RemovedPromoted   int      `json:"removed_promoted"`
	RemovedContradict int      `json:"removed_contradicted"`
	RemovedExpired    int      `json:"removed_expired"`
	RemovedIDs        []string `json:"removed_ids,omitempty"`
	DryRun            bool     `json:"dry_run,omitempty"`
}

// SaveExperience persists an action-level operational experience node in the
// vertical graph and links it to its source execution step if present.
func (db *DB) SaveExperience(ctx context.Context, req AgentExperience) (*AgentExperience, error) {
	req.TaskType = strings.TrimSpace(req.TaskType)
	req.ActionTaken = strings.TrimSpace(req.ActionTaken)
	req.Lesson = strings.TrimSpace(req.Lesson)
	if req.TaskType == "" || req.Lesson == "" {
		return nil, fmt.Errorf("cortexdb: experience_save: task_type and lesson are required")
	}
	req.Outcome = strings.ToLower(strings.TrimSpace(req.Outcome))
	if req.Outcome == "" {
		req.Outcome = "failure"
	}
	if req.Outcome != "success" && req.Outcome != "failure" {
		return nil, fmt.Errorf("cortexdb: experience_save: outcome %q must be success or failure", req.Outcome)
	}
	if req.Confidence <= 0 {
		req.Confidence = 0.75
	}
	if req.Confidence > 1 {
		req.Confidence = 1
	}
	req.Provenance = strings.ToLower(strings.TrimSpace(req.Provenance))
	if req.Provenance == "" {
		req.Provenance = ProvenanceAutonomous
	}
	if req.Provenance != ProvenanceAutonomous && req.Provenance != ProvenanceCurated {
		return nil, fmt.Errorf("cortexdb: experience_save: provenance %q must be autonomous or curated", req.Provenance)
	}
	if strings.TrimSpace(req.ID) == "" {
		req.ID = ExperienceIDPrefix + generateID()
	} else if !strings.HasPrefix(req.ID, ExperienceIDPrefix) {
		req.ID = ExperienceIDPrefix + strings.TrimSpace(req.ID)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if req.CreatedAt == "" {
		req.CreatedAt = now
	}
	if req.LastAccessedAt == "" {
		req.LastAccessedAt = now
	}

	embedText := experienceEmbedText(req.TaskType, req.ActionTaken, req.ContextSummary, req.Lesson)
	var vec []float32
	if db.embedder != nil {
		if v, err := db.embedder.Embed(ctx, embedText); err == nil && len(v) > 0 {
			vec = v
		}
	}

	node := &graph.GraphNode{
		ID:       req.ID,
		Vector:   vec,
		NodeType: ExperienceNodeType,
		Content:  fmt.Sprintf("[%s/%s] %s: %s", req.TaskType, req.Outcome, req.ActionTaken, req.Lesson),
		Properties: map[string]any{
			"task_type":        req.TaskType,
			"action_taken":     req.ActionTaken,
			"context_summary":  req.ContextSummary,
			"outcome":          req.Outcome,
			"lesson":           req.Lesson,
			"source_node_id":   req.SourceNodeID,
			"confidence":       req.Confidence,
			"provenance":       req.Provenance,
			"promoted_to":      req.PromotedTo,
			"superseded_by":    req.SupersededBy,
			"last_accessed_at": req.LastAccessedAt,
			"created_at":       req.CreatedAt,
		},
	}
	if err := db.graph.UpsertNode(ctx, node); err != nil {
		return nil, fmt.Errorf("cortexdb: experience_save: upsert node: %w", err)
	}
	if req.SourceNodeID != "" {
		if src, err := db.graph.GetNode(ctx, req.SourceNodeID); err == nil && src != nil {
			_ = db.graph.UpsertEdge(ctx, &graph.GraphEdge{
				ID:         fmt.Sprintf("edge:exp:from:%s:%s", req.ID, req.SourceNodeID),
				FromNodeID: req.ID,
				ToNodeID:   req.SourceNodeID,
				EdgeType:   ExperienceEdgeExtractedFrom,
				Weight:     1.0,
			})
		}
	}
	return &req, nil
}

// RecallExperiences retrieves operational experiences without mutating storage,
// applying semantic/lexical similarity, confidence weighting, and exponential
// recency half-life decay while excluding superseded entries.
func (db *DB) RecallExperiences(ctx context.Context, req ExperienceRecallRequest) (*ExperienceRecallResponse, error) {
	topK := req.TopK
	if topK <= 0 {
		topK = 5
	}
	if topK > 50 {
		topK = 50
	}
	halfLife := req.HalfLifeDays
	if halfLife <= 0 {
		halfLife = defaultExperienceHalfLifeDays
	}

	nodes, err := db.graph.ListNodes(ctx, &graph.GraphFilter{
		NodeTypes: []string{ExperienceNodeType},
	})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: experience_recall: %w", err)
	}

	query := strings.TrimSpace(req.Query)
	var queryVec []float32
	if query != "" && db.embedder != nil {
		if v, err := embedQuery(ctx, db.embedder, query); err == nil && len(v) > 0 {
			queryVec = v
		}
	}
	queryTokens := tokenizeSkillText(query)
	now := time.Now().UTC()

	candidates := make([]AgentExperience, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.NodeType != ExperienceNodeType {
			continue
		}
		exp := experienceFromNode(n)
		if exp.SupersededBy != "" {
			continue
		}
		if req.TaskType != "" && !strings.EqualFold(exp.TaskType, req.TaskType) {
			continue
		}
		if req.Outcome != "" && !strings.EqualFold(exp.Outcome, req.Outcome) {
			continue
		}
		if req.Provenance != "" && !strings.EqualFold(exp.Provenance, req.Provenance) {
			continue
		}
		if req.MinConf > 0 && exp.Confidence < req.MinConf {
			continue
		}

		rel := computeExperienceRelevance(query, queryTokens, queryVec, n, exp)
		if query != "" && rel <= 0 {
			continue
		}
		ageDays := experienceAgeDays(now, exp.LastAccessedAt, exp.CreatedAt)
		decay := math.Pow(0.5, ageDays/halfLife)
		exp.Score = math.Round((rel*exp.Confidence*decay)*10000) / 10000
		candidates = append(candidates, exp)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		return candidates[i].CreatedAt > candidates[j].CreatedAt
	})
	if len(candidates) > topK {
		candidates = candidates[:topK]
	}
	return &ExperienceRecallResponse{Experiences: candidates}, nil
}

// PromoteLearning promotes an autonomous Experience into curated Knowledge and
// records the PROMOTED_TO provenance link.
func (db *DB) PromoteLearning(ctx context.Context, req LearningPromoteRequest) (*LearningPromoteResponse, error) {
	expID := strings.TrimSpace(req.ExperienceID)
	if expID == "" {
		return nil, fmt.Errorf("cortexdb: learning_promote: experience_id is required")
	}
	if !strings.HasPrefix(expID, ExperienceIDPrefix) {
		expID = ExperienceIDPrefix + expID
	}
	node, err := db.graph.GetNode(ctx, expID)
	if err != nil || node == nil || node.NodeType != ExperienceNodeType {
		return nil, fmt.Errorf("cortexdb: learning_promote: experience %q not found", expID)
	}
	exp := experienceFromNode(node)

	kid := strings.TrimSpace(req.KnowledgeID)
	if kid == "" {
		kid = "learning:" + strings.TrimPrefix(expID, ExperienceIDPrefix)
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("Operational lesson (%s): %s", exp.TaskType, exp.ActionTaken)
	}
	if _, err := db.SaveKnowledge(ctx, KnowledgeSaveRequest{
		KnowledgeID: kid,
		Title:       title,
		Content:     fmt.Sprintf("Task: %s\nAction: %s\nContext: %s\nLesson: %s", exp.TaskType, exp.ActionTaken, exp.ContextSummary, exp.Lesson),
		Metadata: map[string]string{
			"provenance":           ProvenanceCurated,
			"promoted_from":        expID,
			"experience_task_type": exp.TaskType,
		},
	}); err != nil {
		return nil, fmt.Errorf("cortexdb: learning_promote: save knowledge: %w", err)
	}

	node.Properties["provenance"] = ProvenanceCurated
	node.Properties["promoted_to"] = kid
	node.Properties["last_accessed_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	node.ValidFrom = time.Time{}
	if err := db.graph.UpsertNode(ctx, node); err != nil {
		return nil, fmt.Errorf("cortexdb: learning_promote: update experience: %w", err)
	}
	if kn, err := db.graph.GetNode(ctx, graphDocumentNodeID(kid)); err == nil && kn != nil {
		_ = db.graph.UpsertEdge(ctx, &graph.GraphEdge{
			ID:         fmt.Sprintf("edge:exp:promoted:%s:%s", expID, kn.ID),
			FromNodeID: expID,
			ToNodeID:   kn.ID,
			EdgeType:   ExperienceEdgePromotedTo,
			Weight:     1.0,
		})
	}
	return &LearningPromoteResponse{
		ExperienceID: expID,
		KnowledgeID:  kid,
		Provenance:   ProvenanceCurated,
	}, nil
}

// RunLearningGC sweeps autonomous Experience nodes that are already promoted,
// contradicted by a newer higher-confidence experience, or unaccessed past TTL,
// returning garbage-collection counts and the promotion rate.
func (db *DB) RunLearningGC(ctx context.Context, req LearningGCRequest) (*LearningGCResponse, error) {
	maxAgeDays := req.MaxAgeDays
	if maxAgeDays <= 0 {
		maxAgeDays = defaultLearningGCTTLNDays
	}
	nodes, err := db.graph.ListNodes(ctx, &graph.GraphFilter{
		NodeTypes: []string{ExperienceNodeType},
	})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: learning_gc: %w", err)
	}

	all := make([]AgentExperience, 0, len(nodes))
	resp := &LearningGCResponse{DryRun: req.DryRun}
	for _, n := range nodes {
		if n == nil || n.NodeType != ExperienceNodeType {
			continue
		}
		exp := experienceFromNode(n)
		all = append(all, exp)
		if exp.Provenance == ProvenanceCurated || exp.PromotedTo != "" {
			resp.TotalCurated++
		} else {
			resp.TotalAutonomous++
		}
	}
	total := resp.TotalAutonomous + resp.TotalCurated
	if total > 0 {
		resp.PromotionRate = roundMetric4(float64(resp.TotalCurated) / float64(total))
	}

	// Build best newer conflicting record per (task_type, action_taken).
	now := time.Now().UTC()
	for _, exp := range all {
		remove := false
		if exp.PromotedTo != "" {
			resp.RemovedPromoted++
			remove = true
		} else if exp.Provenance == ProvenanceAutonomous {
			if exp.SupersededBy != "" || isContradictedByNewer(exp, all) {
				resp.RemovedContradict++
				remove = true
			} else if experienceAgeDays(now, exp.LastAccessedAt, exp.CreatedAt) >= float64(maxAgeDays) {
				resp.RemovedExpired++
				remove = true
			}
		}
		if remove {
			resp.RemovedIDs = append(resp.RemovedIDs, exp.ID)
			if !req.DryRun {
				_ = db.graph.DeleteNode(ctx, exp.ID)
			}
		}
	}
	sort.Strings(resp.RemovedIDs)
	return resp, nil
}

func isContradictedByNewer(cand AgentExperience, all []AgentExperience) bool {
	for _, other := range all {
		if other.ID == cand.ID {
			continue
		}
		if !strings.EqualFold(other.TaskType, cand.TaskType) || !strings.EqualFold(other.ActionTaken, cand.ActionTaken) {
			continue
		}
		if other.Outcome != cand.Outcome && other.CreatedAt > cand.CreatedAt && other.Confidence >= cand.Confidence {
			return true
		}
	}
	return false
}

func experienceFromNode(n *graph.GraphNode) AgentExperience {
	p := n.Properties
	return AgentExperience{
		ID:             n.ID,
		TaskType:       propString(p, "task_type"),
		ActionTaken:    propString(p, "action_taken"),
		ContextSummary: propString(p, "context_summary"),
		Outcome:        propString(p, "outcome"),
		Lesson:         propString(p, "lesson"),
		SourceNodeID:   propString(p, "source_node_id"),
		Confidence:     propFloat(p, "confidence"),
		Provenance:     firstNonEmpty(propString(p, "provenance"), ProvenanceAutonomous),
		PromotedTo:     propString(p, "promoted_to"),
		SupersededBy:   propString(p, "superseded_by"),
		LastAccessedAt: propString(p, "last_accessed_at"),
		CreatedAt:      propString(p, "created_at"),
	}
}

func experienceAgeDays(now time.Time, lastAccessed, created string) float64 {
	ts := firstNonEmpty(lastAccessed, created)
	if ts == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		if t2, err2 := time.Parse(time.RFC3339, ts); err2 == nil {
			t = t2
		} else {
			return 0
		}
	}
	days := now.Sub(t).Hours() / 24.0
	if days < 0 {
		return 0
	}
	return days
}

// experienceEmbedText is what an experience's vector is made from.
func experienceEmbedText(taskType, action, situation, lesson string) string {
	return taskType + "\n" + action + "\n" + situation + "\n" + lesson
}

func computeExperienceRelevance(query string, queryTokens []string, queryVec []float32, n *graph.GraphNode, exp AgentExperience) float64 {
	if query == "" {
		return 1.0
	}
	var vecSim float64
	hasVec := len(queryVec) > 0 && len(n.Vector) == len(queryVec)
	if hasVec {
		if s := core.CosineSimilarity(queryVec, n.Vector); s > 0 {
			vecSim = s
		}
	}
	doc := strings.ToLower(exp.TaskType + " " + exp.ActionTaken + " " + exp.ContextSummary + " " + exp.Lesson)
	lexSim := 0.0
	if strings.Contains(doc, strings.ToLower(query)) {
		lexSim = 1.0
	} else if len(queryTokens) > 0 {
		docTokens := tokenizeSkillText(doc)
		docSet := make(map[string]struct{}, len(docTokens))
		for _, t := range docTokens {
			docSet[t] = struct{}{}
		}
		hits := 0
		for _, qt := range queryTokens {
			if _, ok := docSet[qt]; ok {
				hits++
				continue
			}
			if len(qt) >= 4 {
				for dt := range docSet {
					if strings.HasPrefix(dt, qt) || strings.HasPrefix(qt, dt) {
						hits++
						break
					}
				}
			}
		}
		lexSim = float64(hits) / float64(len(queryTokens))
	}
	if hasVec {
		if lexSim > 0 {
			return 0.65*vecSim + 0.35*lexSim
		}
		return vecSim
	}
	return lexSim
}
