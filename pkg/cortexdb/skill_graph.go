package cortexdb

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const (
	// SkillNodeType is the vertical graph node type for a reusable agent skill
	// evaluated across SkillNet's five quality dimensions.
	SkillNodeType = "Skill"
	// SkillIDPrefix prefixes skill node IDs ("skill:<name>").
	SkillIDPrefix = "skill:"
	// SkillEdgeUsesTool links a Skill node to a Capability node it orchestrates.
	SkillEdgeUsesTool = "USES_TOOL"

	// DefaultSkillMinQuality is the default composite quality gate threshold.
	DefaultSkillMinQuality = 0.6
	// DefaultSkillTopK is the default optimal number of focused skills per task.
	DefaultSkillTopK = 3
)

// SkillQuality captures SkillNet's five-dimensional skill quality evaluation,
// where each score is in [0, 1].
type SkillQuality struct {
	Safety          float64 `json:"safety"`
	Completeness    float64 `json:"completeness"`
	Executability   float64 `json:"executability"`
	Maintainability float64 `json:"maintainability"`
	CostAwareness   float64 `json:"cost_awareness"`
}

// Validate checks that every quality dimension is a finite number in [0, 1].
func (q SkillQuality) Validate() error {
	dims := []struct {
		name string
		val  float64
	}{
		{"safety", q.Safety},
		{"completeness", q.Completeness},
		{"executability", q.Executability},
		{"maintainability", q.Maintainability},
		{"cost_awareness", q.CostAwareness},
	}
	for _, d := range dims {
		if math.IsNaN(d.val) || math.IsInf(d.val, 0) || d.val < 0 || d.val > 1 {
			return fmt.Errorf("quality.%s %.4f must be in [0, 1]", d.name, d.val)
		}
	}
	return nil
}

// Composite returns the weighted composite quality score with safety and
// executability weighted 2x relative to the other three dimensions.
func (q SkillQuality) Composite() float64 {
	raw := (q.Safety*2.0 + q.Completeness + q.Executability*2.0 + q.Maintainability + q.CostAwareness) / 7.0
	return math.Round(raw*10000) / 10000
}

// SkillSaveRequest upserts a quality-rated Skill node into the vertical
// knowledge graph and projects USES_TOOL edges to registered Capability nodes.
type SkillSaveRequest struct {
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	Instructions  string       `json:"instructions,omitempty"`
	Tags          []string     `json:"tags,omitempty"`
	RequiredTools []string     `json:"required_tools,omitempty"`
	Quality       SkillQuality `json:"quality"`
	Source        string       `json:"source,omitempty"`
	Version       string       `json:"version,omitempty"`
}

// SkillRecord is a Skill stored in the vertical knowledge graph.
type SkillRecord struct {
	NodeID           string       `json:"node_id"`
	Name             string       `json:"name"`
	Description      string       `json:"description"`
	Instructions     string       `json:"instructions,omitempty"`
	Tags             []string     `json:"tags,omitempty"`
	RequiredTools    []string     `json:"required_tools,omitempty"`
	Quality          SkillQuality `json:"quality"`
	CompositeQuality float64      `json:"composite_quality"`
	Source           string       `json:"source,omitempty"`
	Version          string       `json:"version,omitempty"`
	Revision         int          `json:"revision,omitempty"`
	ContentHash      string       `json:"content_hash,omitempty"`
	ExecutionCount   int          `json:"execution_count,omitempty"`
	SuccessRate      float64      `json:"success_rate,omitempty"`
	RecentFailures   []string     `json:"recent_failures,omitempty"`
	Relevance        float64      `json:"relevance,omitempty"`
	Score            float64      `json:"score,omitempty"`
	UpdatedAt        string       `json:"updated_at,omitempty"`
}

// SkillDiscoverRequest retrieves skills gated by quality and ranked by
// relevance * composite_quality (or empirical success rate when rank_by="performance")
// with L1/L2 progressive disclosure.
type SkillDiscoverRequest struct {
	Query               string   `json:"query,omitempty"`
	Tags                []string `json:"tags,omitempty"`
	Source              string   `json:"source,omitempty"`
	Tool                string   `json:"tool,omitempty"`
	TaskPattern         string   `json:"task_pattern,omitempty"`
	RankBy              string   `json:"rank_by,omitempty"` // "quality" (default) | "performance"
	MinQuality          *float64 `json:"min_quality,omitempty"`
	TopK                int      `json:"top_k,omitempty"`
	IncludeInstructions bool     `json:"include_instructions,omitempty"`
}

// SkillDiscoverResponse returns the quality-gated ranked skills along with
// diagnostics showing how many candidates were filtered out by the quality gate.
type SkillDiscoverResponse struct {
	MinQuality   float64       `json:"min_quality"`
	TotalMatched int           `json:"total_matched"`
	GatedOut     int           `json:"gated_out"`
	Skills       []SkillRecord `json:"skills"`
}

func skillNodeID(name string) string {
	return SkillIDPrefix + strings.TrimSpace(name)
}

func skillUsesToolEdgeID(skillName, toolName string) string {
	return fmt.Sprintf("edge:skill:uses_tool:%s:%s", strings.TrimSpace(skillName), strings.TrimSpace(toolName))
}

// SaveSkill upserts a Skill node with its five-dimensional SkillNet quality
// ratings and projects USES_TOOL edges to matching Capability nodes.
func (db *DB) SaveSkill(ctx context.Context, req SkillSaveRequest) (*SkillRecord, error) {
	name := strings.TrimSpace(req.Name)
	if !workflowNamePattern.MatchString(name) {
		return nil, fmt.Errorf("cortexdb: skill_save: invalid skill name %q", req.Name)
	}
	desc := strings.TrimSpace(req.Description)
	if desc == "" {
		return nil, fmt.Errorf("cortexdb: skill_save: description is required")
	}
	if err := req.Quality.Validate(); err != nil {
		return nil, fmt.Errorf("cortexdb: skill_save: %w", err)
	}

	tags := normalizeCapabilityTargets(req.Tags)
	reqTools := normalizeCapabilityTargets(req.RequiredTools)
	source := strings.TrimSpace(req.Source)
	version := strings.TrimSpace(req.Version)
	composite := req.Quality.Composite()
	now := time.Now().UTC().Format(time.RFC3339)

	embedText := skillEmbedText(name, desc, tags)
	var vec []float32
	if db.embedder != nil {
		if v, err := db.embedder.Embed(ctx, embedText); err == nil && len(v) > 0 {
			vec = v
		}
	}

	nodeID := skillNodeID(name)
	node := &graph.GraphNode{
		ID:       nodeID,
		Vector:   vec,
		Content:  name + ": " + desc,
		NodeType: SkillNodeType,
		Properties: map[string]any{
			"name":                 name,
			"description":          desc,
			"instructions":         req.Instructions,
			"tags":                 tags,
			"required_tools":       reqTools,
			"source":               source,
			"version":              version,
			"eval_safety":          req.Quality.Safety,
			"eval_completeness":    req.Quality.Completeness,
			"eval_executability":   req.Quality.Executability,
			"eval_maintainability": req.Quality.Maintainability,
			"eval_cost_awareness":  req.Quality.CostAwareness,
			"composite_quality":    composite,
			"updated_at":           now,
		},
	}
	if err := db.graph.UpsertNode(ctx, node); err != nil {
		return nil, fmt.Errorf("cortexdb: skill_save: upsert node: %w", err)
	}

	// Project USES_TOOL edges to existing Capability nodes and prune stale ones.
	desiredEdges := make(map[string]struct{}, len(reqTools))
	for _, toolName := range reqTools {
		capID := capabilityNodeID(toolName)
		capNode, err := db.graph.GetNode(ctx, capID)
		if err != nil || capNode == nil {
			continue
		}
		edgeID := skillUsesToolEdgeID(name, toolName)
		desiredEdges[edgeID] = struct{}{}
		if err := db.graph.UpsertEdge(ctx, &graph.GraphEdge{
			ID:         edgeID,
			FromNodeID: nodeID,
			ToNodeID:   capID,
			EdgeType:   SkillEdgeUsesTool,
			Weight:     1.0,
			Properties: map[string]any{
				"skill": name,
				"tool":  toolName,
			},
		}); err != nil {
			return nil, fmt.Errorf("cortexdb: skill_save: upsert USES_TOOL edge: %w", err)
		}
	}
	if existing, err := db.graph.GetEdges(ctx, nodeID, "out"); err == nil {
		for _, e := range existing {
			if e == nil || e.EdgeType != SkillEdgeUsesTool {
				continue
			}
			if _, keep := desiredEdges[e.ID]; !keep {
				_ = db.graph.DeleteEdge(ctx, e.ID)
			}
		}
	}

	return &SkillRecord{
		NodeID:           nodeID,
		Name:             name,
		Description:      desc,
		Instructions:     req.Instructions,
		Tags:             tags,
		RequiredTools:    reqTools,
		Quality:          req.Quality,
		CompositeQuality: composite,
		Source:           source,
		Version:          version,
		UpdatedAt:        now,
	}, nil
}

// DiscoverSkills retrieves Skill nodes from the vertical knowledge graph,
// enforcing safety > 0, executability > 0, and composite_quality >= min_quality,
// then ranking by relevance * composite_quality.
func (db *DB) DiscoverSkills(ctx context.Context, req SkillDiscoverRequest) (*SkillDiscoverResponse, error) {
	minQuality := DefaultSkillMinQuality
	if req.MinQuality != nil {
		minQuality = *req.MinQuality
	}
	if math.IsNaN(minQuality) || minQuality < 0 || minQuality > 1 {
		return nil, fmt.Errorf("cortexdb: skill_discover: min_quality %.2f must be in [0, 1]", minQuality)
	}
	topK := req.TopK
	if topK <= 0 {
		topK = DefaultSkillTopK
	}
	if topK > 50 {
		topK = 50
	}

	nodes, err := db.graph.ListNodes(ctx, &graph.GraphFilter{
		NodeTypes: []string{SkillNodeType},
	})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: skill_discover: list skills: %w", err)
	}

	query := strings.TrimSpace(req.Query)
	var queryVec []float32
	if query != "" && db.embedder != nil {
		if v, err := embedQuery(ctx, db.embedder, query); err == nil && len(v) > 0 {
			queryVec = v
		}
	}
	queryTokens := tokenizeSkillText(query)
	wantSource := strings.ToLower(strings.TrimSpace(req.Source))
	wantTool := strings.ToLower(strings.TrimSpace(req.Tool))
	wantTags := make([]string, 0, len(req.Tags))
	for _, t := range req.Tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" {
			wantTags = append(wantTags, t)
		}
	}

	gatedOut := 0
	candidates := make([]SkillRecord, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.NodeType != SkillNodeType {
			continue
		}
		rec := skillRecordFromNode(n, req.IncludeInstructions)

		if wantSource != "" && !strings.EqualFold(rec.Source, wantSource) {
			continue
		}
		if wantTool != "" && !sliceContainsFold(rec.RequiredTools, wantTool) {
			continue
		}
		if len(wantTags) > 0 && !sliceContainsAllFold(rec.Tags, wantTags) {
			continue
		}

		// Quality gate: require non-zero safety and executability plus composite threshold.
		if rec.Quality.Safety <= 0 || rec.Quality.Executability <= 0 || rec.CompositeQuality < minQuality {
			gatedOut++
			continue
		}

		rel := computeSkillRelevance(query, queryTokens, queryVec, n, rec)
		if query != "" && rel <= 0 {
			continue
		}
		rec.Relevance = math.Round(rel*10000) / 10000
		weight := rec.CompositeQuality
		if strings.EqualFold(strings.TrimSpace(req.RankBy), SkillRankByPerformance) {
			weight = skillEmpiricalScore(n.Properties, req.TaskPattern, rec.CompositeQuality)
		}
		rec.Score = math.Round((rel*weight)*10000) / 10000
		candidates = append(candidates, rec)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		if candidates[i].CompositeQuality != candidates[j].CompositeQuality {
			return candidates[i].CompositeQuality > candidates[j].CompositeQuality
		}
		return candidates[i].Name < candidates[j].Name
	})

	totalMatched := len(candidates)
	if len(candidates) > topK {
		candidates = candidates[:topK]
	}

	return &SkillDiscoverResponse{
		MinQuality:   minQuality,
		TotalMatched: totalMatched,
		GatedOut:     gatedOut,
		Skills:       candidates,
	}, nil
}

func skillRecordFromNode(n *graph.GraphNode, includeInstructions bool) SkillRecord {
	props := n.Properties
	rec := SkillRecord{
		NodeID:        n.ID,
		Tags:          propStringSlice(props, "tags"),
		RequiredTools: propStringSlice(props, "required_tools"),
		Quality: SkillQuality{
			Safety:          propFloat(props, "eval_safety"),
			Completeness:    propFloat(props, "eval_completeness"),
			Executability:   propFloat(props, "eval_executability"),
			Maintainability: propFloat(props, "eval_maintainability"),
			CostAwareness:   propFloat(props, "eval_cost_awareness"),
		},
	}
	if v, ok := props["name"].(string); ok {
		rec.Name = v
	}
	if rec.Name == "" {
		rec.Name = strings.TrimPrefix(n.ID, SkillIDPrefix)
	}
	if v, ok := props["description"].(string); ok {
		rec.Description = v
	}
	if includeInstructions {
		if v, ok := props["instructions"].(string); ok {
			rec.Instructions = v
		}
	}
	if v, ok := props["source"].(string); ok {
		rec.Source = v
	}
	if v, ok := props["version"].(string); ok {
		rec.Version = v
	}
	if v, ok := props["updated_at"].(string); ok {
		rec.UpdatedAt = v
	}
	rec.Revision = propInt(props, "revision")
	if rec.Revision == 0 {
		rec.Revision = 1
	}
	rec.ContentHash = propString(props, "content_hash")
	if rec.ContentHash == "" {
		rec.ContentHash = skillContentHash(rec.Description, propString(props, "instructions"))
	}
	rec.ExecutionCount = propInt(props, "execution_count")
	rec.SuccessRate = propFloat(props, "success_rate")
	rec.RecentFailures = propStringSlice(props, "recent_failures")
	rec.CompositeQuality = rec.Quality.Composite()
	return rec
}

// skillEmbedText is what a skill's vector is made from.
func skillEmbedText(name, description string, tags []string) string {
	text := name + "\n" + description
	if len(tags) > 0 {
		text += "\n" + strings.Join(tags, " ")
	}
	return text
}

func computeSkillRelevance(query string, queryTokens []string, queryVec []float32, n *graph.GraphNode, rec SkillRecord) float64 {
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

	lexSim := skillLexicalSimilarity(query, queryTokens, rec)
	if hasVec {
		if lexSim > 0 {
			return 0.65*vecSim + 0.35*lexSim
		}
		return vecSim
	}
	return lexSim
}

func skillLexicalSimilarity(query string, queryTokens []string, rec SkillRecord) float64 {
	doc := strings.ToLower(rec.Name + " " + rec.Description + " " + strings.Join(rec.Tags, " ") + " " + strings.Join(rec.RequiredTools, " "))
	qLower := strings.ToLower(query)
	if strings.Contains(doc, qLower) {
		return 1.0
	}
	if len(queryTokens) == 0 {
		return 0
	}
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
		// Prefix match for stems (e.g. "rollback" / "rollbacks", "incident" / "incidents").
		if len(qt) >= 4 {
			for dt := range docSet {
				if strings.HasPrefix(dt, qt) || strings.HasPrefix(qt, dt) {
					hits++
					break
				}
			}
		}
	}
	if hits == 0 {
		return 0
	}
	return float64(hits) / float64(len(queryTokens))
}

func tokenizeSkillText(s string) []string {
	parts := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) < 2 {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func propStringSlice(props map[string]any, key string) []string {
	if props == nil {
		return nil
	}
	switch raw := props[key].(type) {
	case []string:
		if len(raw) == 0 {
			return nil
		}
		return append([]string(nil), raw...)
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}

func sliceContainsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

func sliceContainsAllFold(list []string, want []string) bool {
	for _, w := range want {
		if !sliceContainsFold(list, w) {
			return false
		}
	}
	return true
}
