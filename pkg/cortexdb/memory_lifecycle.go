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
	MemoryTierCore     = "core"
	MemoryTierArchival = "archival"
	MemoryTierCold     = "cold"

	GraphLayerDomain  = "domain"
	GraphLayerSubject = "subject"
	GraphLayerLexical = "lexical"

	EdgeCorrespondsTo = "CORRESPONDS_TO"
	EdgeDerivedFrom   = "DERIVED_FROM"
)

// MemoryTieringRequest enforces a bounded hot core-memory tier by demoting
// lower-utility memories to archival storage and promoting frequently recalled
// archival memories back to core.
type MemoryTieringRequest struct {
	CoreLimit         int     `json:"core_limit,omitempty"`
	PromoteMinRecalls int     `json:"promote_min_recalls,omitempty"`
	HalfLifeDays      float64 `json:"half_life_days,omitempty"`
	DryRun            bool    `json:"dry_run,omitempty"`
}

// MemoryTieringResponse summarizes memory tiering transitions.
type MemoryTieringResponse struct {
	TotalMemories int      `json:"total_memories"`
	CoreCount     int      `json:"core_count"`
	ArchivalCount int      `json:"archival_count"`
	PromotedIDs   []string `json:"promoted_ids,omitempty"`
	DemotedIDs    []string `json:"demoted_ids,omitempty"`
	DryRun        bool     `json:"dry_run,omitempty"`
}

// MemoryEvolveNeighborsRequest links a newly saved/updated memory to related
// 1-hop neighbor memories sharing entities or lexical overlap and optionally
// flags contradicted neighbors for review.
type MemoryEvolveNeighborsRequest struct {
	MemoryID     string  `json:"memory_id"`
	RelationType string  `json:"relation_type,omitempty"` // refines | contradicts | supports | related_memory
	TopK         int     `json:"top_k,omitempty"`
	MinScore     float64 `json:"min_score,omitempty"`
}

// MemoryEvolveNeighborsResponse lists linked neighbor memory IDs.
type MemoryEvolveNeighborsResponse struct {
	MemoryID       string   `json:"memory_id"`
	RelationType   string   `json:"relation_type"`
	LinkedNeighbors []string `json:"linked_neighbors,omitempty"`
	FlaggedReview  []string `json:"flagged_review,omitempty"`
}

// IdleMaintenanceRequest runs background consolidation, memory tiering,
// autonomous learning GC, and graph analytics cache refresh off the hot path.
type IdleMaintenanceRequest struct {
	CoreLimit        int  `json:"core_limit,omitempty"`
	LearningMaxDays  int  `json:"learning_max_age_days,omitempty"`
	MinClusterSize   int  `json:"min_cluster_size,omitempty"`
	RefreshPageRank  bool `json:"refresh_pagerank,omitempty"`
	DryRun           bool `json:"dry_run,omitempty"`
}

// IdleMaintenanceResponse summarizes all off-hot-path maintenance work.
type IdleMaintenanceResponse struct {
	Tiering              *MemoryTieringResponse `json:"tiering,omitempty"`
	LearningGC           *LearningGCResponse    `json:"learning_gc,omitempty"`
	ConsolidatedPatterns []string               `json:"consolidated_patterns,omitempty"`
	PageRankRefreshed    bool                   `json:"pagerank_refreshed,omitempty"`
	DryRun               bool                   `json:"dry_run,omitempty"`
}

// SubjectLinkRequest links extracted subject-layer nodes (_layer="subject") to
// curated domain-layer nodes (_layer="domain") via non-destructive
// CORRESPONDS_TO edges scored by Jaro-Winkler similarity, type agreement, and
// shared neighborhood overlap.
type SubjectLinkRequest struct {
	MinConfidence float64 `json:"min_confidence,omitempty"` // default 0.85
	DryRun        bool    `json:"dry_run,omitempty"`
}

// SubjectDomainLink describes one proposed or created CORRESPONDS_TO edge.
type SubjectDomainLink struct {
	SubjectNodeID string  `json:"subject_node_id"`
	DomainNodeID  string  `json:"domain_node_id"`
	Confidence    float64 `json:"confidence"`
	NameSim       float64 `json:"name_similarity"`
	TypeMatch     bool    `json:"type_match"`
	SharedNbrs    int     `json:"shared_neighbors"`
}

// SubjectLinkResponse summarizes non-destructive Subject->Domain linking.
type SubjectLinkResponse struct {
	SubjectsInspected int                 `json:"subjects_inspected"`
	DomainsInspected  int                 `json:"domains_inspected"`
	LinkedCount       int                 `json:"linked_count"`
	LinkingRate       float64             `json:"linking_rate"`
	AvgConfidence     float64             `json:"avg_confidence"`
	Links             []SubjectDomainLink `json:"links"`
	DryRun            bool                `json:"dry_run,omitempty"`
}

// RunMemoryTiering enforces a bounded core working memory tier and migrates
// excess records to archival storage without deleting them.
func (db *DB) RunMemoryTiering(ctx context.Context, req MemoryTieringRequest) (*MemoryTieringResponse, error) {
	coreLimit := req.CoreLimit
	if coreLimit <= 0 {
		coreLimit = 20
	}
	promoteMin := req.PromoteMinRecalls
	if promoteMin <= 0 {
		promoteMin = 3
	}
	halfLife := req.HalfLifeDays
	if halfLife <= 0 {
		halfLife = 30.0
	}
	all, err := db.ListAllMemories(ctx)
	if err != nil {
		return nil, fmt.Errorf("cortexdb: memory_tiering: %w", err)
	}
	now := time.Now().UTC()
	type scoredMem struct {
		rec   MemoryRecord
		tier  string
		score float64
	}
	scored := make([]scoredMem, 0, len(all))
	for _, m := range all {
		ageDays := math.Max(0, now.Sub(m.CreatedAt).Hours()/24.0)
		decay := math.Pow(0.5, ageDays/halfLife)
		imp := m.Importance
		if imp <= 0 {
			imp = 0.5
		}
		recalls := propInt(m.Metadata, "recall_count")
		u := decay * imp * (1.0 + math.Log1p(float64(recalls)))
		tier := strings.ToLower(strings.TrimSpace(propString(m.Metadata, "tier")))
		if tier == "" {
			tier = MemoryTierCore
		}
		if tier == MemoryTierArchival && recalls >= promoteMin {
			u += 1.0 // boost promoted archival memories into core contention
		}
		scored = append(scored, scoredMem{rec: m, tier: tier, score: u})
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].rec.CreatedAt.After(scored[j].rec.CreatedAt)
	})

	resp := &MemoryTieringResponse{TotalMemories: len(scored), DryRun: req.DryRun}
	for i, s := range scored {
		targetTier := MemoryTierArchival
		if i < coreLimit {
			targetTier = MemoryTierCore
			resp.CoreCount++
		} else {
			resp.ArchivalCount++
		}
		if s.tier == targetTier {
			continue
		}
		if targetTier == MemoryTierCore {
			resp.PromotedIDs = append(resp.PromotedIDs, s.rec.ID)
		} else {
			resp.DemotedIDs = append(resp.DemotedIDs, s.rec.ID)
		}
		if !req.DryRun {
			meta := map[string]any{}
			for k, v := range s.rec.Metadata {
				meta[k] = v
			}
			meta["tier"] = targetTier
			_, _ = db.UpdateMemory(ctx, MemoryUpdateRequest{
				MemoryID: s.rec.ID,
				Metadata: meta,
			})
		}
	}
	return resp, nil
}

// EvolveMemoryNeighbors connects a memory node to related 1-hop neighbor
// memories via typed evolution edges and flags contradicted neighbors for review.
func (db *DB) EvolveMemoryNeighbors(ctx context.Context, req MemoryEvolveNeighborsRequest) (*MemoryEvolveNeighborsResponse, error) {
	memID := strings.TrimSpace(req.MemoryID)
	if memID == "" {
		return nil, fmt.Errorf("cortexdb: memory_evolve_neighbors: memory_id is required")
	}
	relType := strings.ToLower(strings.TrimSpace(req.RelationType))
	if relType == "" {
		relType = "refines"
	}
	switch relType {
	case "refines", "contradicts", "supports", "related_memory":
	default:
		return nil, fmt.Errorf("cortexdb: memory_evolve_neighbors: invalid relation_type %q", req.RelationType)
	}
	topK := req.TopK
	if topK <= 0 {
		topK = 5
	}
	minScore := req.MinScore
	if minScore <= 0 {
		minScore = 0.2
	}

	got, err := db.GetMemory(ctx, MemoryGetRequest{MemoryID: memID})
	if err != nil || got == nil {
		return nil, fmt.Errorf("cortexdb: memory_evolve_neighbors: memory %q not found", memID)
	}
	all, err := db.ListAllMemories(ctx)
	if err != nil {
		return nil, err
	}
	srcTokens := tokenizeSkillText(got.Memory.Content)
	srcSet := make(map[string]struct{}, len(srcTokens))
	for _, tok := range srcTokens {
		srcSet[tok] = struct{}{}
	}

	type cand struct {
		rec   MemoryRecord
		score float64
	}
	var matches []cand
	for _, other := range all {
		if other.ID == memID {
			continue
		}
		otherTokens := tokenizeSkillText(other.Content)
		if len(otherTokens) == 0 || len(srcSet) == 0 {
			continue
		}
		inter := 0
		for _, tok := range otherTokens {
			if _, ok := srcSet[tok]; ok {
				inter++
			}
		}
		union := len(srcSet) + len(otherTokens) - inter
		if union == 0 {
			continue
		}
		jacc := float64(inter) / float64(union)
		if jacc >= minScore {
			matches = append(matches, cand{rec: other, score: jacc})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	if len(matches) > topK {
		matches = matches[:topK]
	}

	// Ensure source memory graph node exists.
	srcNodeID := memoryGraphNodeID(memID)
	_ = db.graph.UpsertNode(ctx, &graph.GraphNode{
		ID:       srcNodeID,
		NodeType: "Memory",
		Content:  got.Memory.Content,
		Properties: map[string]any{
			"memory_id": memID,
		},
	})

	resp := &MemoryEvolveNeighborsResponse{MemoryID: memID, RelationType: relType}
	for _, m := range matches {
		dstNodeID := memoryGraphNodeID(m.rec.ID)
		_ = db.graph.UpsertNode(ctx, &graph.GraphNode{
			ID:       dstNodeID,
			NodeType: "Memory",
			Content:  m.rec.Content,
			Properties: map[string]any{
				"memory_id": m.rec.ID,
			},
		})
		_ = db.graph.UpsertEdge(ctx, &graph.GraphEdge{
			ID:         fmt.Sprintf("edge:mem_evolve:%s:%s:%s", relType, memID, m.rec.ID),
			FromNodeID: srcNodeID,
			ToNodeID:   dstNodeID,
			EdgeType:   relType,
			Weight:     roundMetric4(m.score),
			Properties: map[string]any{
				"similarity": roundMetric4(m.score),
				"updated_at": time.Now().UTC().Format(time.RFC3339),
			},
		})
		resp.LinkedNeighbors = append(resp.LinkedNeighbors, m.rec.ID)
		if relType == "contradicts" {
			meta := map[string]any{}
			for k, v := range m.rec.Metadata {
				meta[k] = v
			}
			meta["needs_review"] = true
			meta["contradicted_by"] = memID
			_, _ = db.UpdateMemory(ctx, MemoryUpdateRequest{MemoryID: m.rec.ID, Metadata: meta})
			resp.FlaggedReview = append(resp.FlaggedReview, m.rec.ID)
		}
	}
	return resp, nil
}

// RunIdleMaintenance performs off-hot-path consolidation: memory tiering,
// autonomous learning GC, episode-cluster pattern synthesis (with DERIVED_FROM
// edges), and optional PageRank cache refresh.
func (db *DB) RunIdleMaintenance(ctx context.Context, req IdleMaintenanceRequest) (*IdleMaintenanceResponse, error) {
	minCluster := req.MinClusterSize
	if minCluster <= 0 {
		minCluster = 3
	}
	tiering, err := db.RunMemoryTiering(ctx, MemoryTieringRequest{
		CoreLimit: req.CoreLimit,
		DryRun:    req.DryRun,
	})
	if err != nil {
		return nil, err
	}
	gc, err := db.RunLearningGC(ctx, LearningGCRequest{
		MaxAgeDays: req.LearningMaxDays,
		DryRun:     req.DryRun,
	})
	if err != nil {
		return nil, err
	}
	resp := &IdleMaintenanceResponse{
		Tiering:    tiering,
		LearningGC: gc,
		DryRun:     req.DryRun,
	}

	// Cluster unconsolidated experiences by task_type when >= MinClusterSize and synthesize a pattern node.
	exps, err := db.RecallExperiences(ctx, ExperienceRecallRequest{TopK: 50})
	if err == nil && exps != nil {
		byTask := map[string][]AgentExperience{}
		for _, e := range exps.Experiences {
			if e.Provenance == ProvenanceAutonomous && !strings.HasPrefix(e.ActionTaken, "consolidated_pattern") {
				byTask[e.TaskType] = append(byTask[e.TaskType], e)
			}
		}
		for taskType, group := range byTask {
			if len(group) < minCluster {
				continue
			}
			lessons := make([]string, 0, len(group))
			for _, g := range group {
				lessons = append(lessons, g.Lesson)
			}
			patternID := "exp:pattern:" + slugish(taskType)
			resp.ConsolidatedPatterns = append(resp.ConsolidatedPatterns, patternID)
			if !req.DryRun {
				_, _ = db.SaveExperience(ctx, AgentExperience{
					ID:             patternID,
					TaskType:       taskType,
					ActionTaken:    "consolidated_pattern",
					ContextSummary: fmt.Sprintf("Synthesized from %d experiences", len(group)),
					Outcome:        "success",
					Lesson:         strings.Join(lessons, " | "),
					Confidence:     0.9,
					Provenance:     ProvenanceCurated,
				})
				for _, g := range group {
					_ = db.graph.UpsertEdge(ctx, &graph.GraphEdge{
						ID:         fmt.Sprintf("edge:derived:%s:%s", patternID, g.ID),
						FromNodeID: patternID,
						ToNodeID:   g.ID,
						EdgeType:   EdgeDerivedFrom,
						Weight:     1.0,
					})
				}
			}
		}
		sort.Strings(resp.ConsolidatedPatterns)
	}

	if req.RefreshPageRank && !req.DryRun {
		if _, err := db.GraphRAGTools().RankGraphNodes(ctx, ToolRankGraphNodesRequest{}); err == nil {
			resp.PageRankRefreshed = true
		}
	}
	return resp, nil
}

// LinkSubjectToDomain creates non-destructive CORRESPONDS_TO edges from
// extracted subject-layer nodes (_layer="subject") to curated domain-layer
// nodes (_layer="domain") based on Jaro-Winkler similarity, type agreement,
// and shared neighbor overlap.
func (db *DB) LinkSubjectToDomain(ctx context.Context, req SubjectLinkRequest) (*SubjectLinkResponse, error) {
	minConf := req.MinConfidence
	if minConf <= 0 {
		minConf = 0.85
	}
	nodes, err := db.graph.ListNodes(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("cortexdb: graph_link_subject_domain: %w", err)
	}
	var subjects, domains []*graph.GraphNode
	for _, n := range nodes {
		if n == nil {
			continue
		}
		switch strings.ToLower(propString(n.Properties, "_layer")) {
		case GraphLayerSubject:
			subjects = append(subjects, n)
		case GraphLayerDomain:
			domains = append(domains, n)
		}
	}

	resp := &SubjectLinkResponse{
		SubjectsInspected: len(subjects),
		DomainsInspected:  len(domains),
		Links:             []SubjectDomainLink{},
		DryRun:            req.DryRun,
	}
	if len(subjects) == 0 || len(domains) == 0 {
		return resp, nil
	}

	neighborSet := func(nodeID string) map[string]struct{} {
		set := map[string]struct{}{}
		edges, err := db.graph.GetEdges(ctx, nodeID, "both")
		if err != nil {
			return set
		}
		for _, e := range edges {
			if e == nil || e.EdgeType == EdgeCorrespondsTo {
				continue
			}
			other := e.ToNodeID
			if other == nodeID {
				other = e.FromNodeID
			}
			set[other] = struct{}{}
		}
		return set
	}
	domainNbrs := make(map[string]map[string]struct{}, len(domains))
	for _, d := range domains {
		domainNbrs[d.ID] = neighborSet(d.ID)
	}

	var confSum float64
	for _, s := range subjects {
		sName := strings.ToLower(strings.TrimSpace(firstNonEmpty(propString(s.Properties, "name"), s.Content)))
		if sName == "" {
			continue
		}
		sNbrs := neighborSet(s.ID)
		var best SubjectDomainLink
		for _, d := range domains {
			dName := strings.ToLower(strings.TrimSpace(firstNonEmpty(propString(d.Properties, "name"), d.Content)))
			if dName == "" {
				continue
			}
			nameSim := jaroWinkler(sName, dName)
			typeMatch := strings.EqualFold(s.NodeType, d.NodeType)
			shared := 0
			for nb := range sNbrs {
				if _, ok := domainNbrs[d.ID][nb]; ok {
					shared++
				}
			}
			conf := nameSim * 0.85
			if typeMatch {
				conf += 0.10
			}
			if shared > 0 {
				conf += math.Min(0.10, float64(shared)*0.05)
			}
			if conf > 1.0 {
				conf = 1.0
			}
			conf = roundMetric4(conf)
			if conf > best.Confidence {
				best = SubjectDomainLink{
					SubjectNodeID: s.ID,
					DomainNodeID:  d.ID,
					Confidence:    conf,
					NameSim:       roundMetric4(nameSim),
					TypeMatch:     typeMatch,
					SharedNbrs:    shared,
				}
			}
		}
		if best.Confidence >= minConf {
			resp.Links = append(resp.Links, best)
			confSum += best.Confidence
			if !req.DryRun {
				_ = db.graph.UpsertEdge(ctx, &graph.GraphEdge{
					ID:         fmt.Sprintf("edge:corresponds:%s:%s", best.SubjectNodeID, best.DomainNodeID),
					FromNodeID: best.SubjectNodeID,
					ToNodeID:   best.DomainNodeID,
					EdgeType:   EdgeCorrespondsTo,
					Weight:     best.Confidence,
					Properties: map[string]any{
						"confidence":       best.Confidence,
						"name_similarity":  best.NameSim,
						"type_match":       best.TypeMatch,
						"shared_neighbors": best.SharedNbrs,
					},
				})
			}
		}
	}
	resp.LinkedCount = len(resp.Links)
	resp.LinkingRate = roundMetric4(float64(resp.LinkedCount) / float64(len(subjects)))
	if resp.LinkedCount > 0 {
		resp.AvgConfidence = roundMetric4(confSum / float64(resp.LinkedCount))
	}
	return resp, nil
}

// jaroWinkler computes Jaro-Winkler similarity in [0, 1] for entity name matching.
func jaroWinkler(s1, s2 string) float64 {
	if s1 == s2 {
		return 1.0
	}
	r1, r2 := []rune(s1), []rune(s2)
	l1, l2 := len(r1), len(r2)
	if l1 == 0 || l2 == 0 {
		return 0.0
	}
	matchDist := max(l1, l2)/2 - 1
	if matchDist < 0 {
		matchDist = 0
	}
	m1 := make([]bool, l1)
	m2 := make([]bool, l2)
	matches := 0
	for i := 0; i < l1; i++ {
		start := max(0, i-matchDist)
		end := min(l2, i+matchDist+1)
		for j := start; j < end; j++ {
			if m2[j] || r1[i] != r2[j] {
				continue
			}
			m1[i], m2[j] = true, true
			matches++
			break
		}
	}
	if matches == 0 {
		return 0.0
	}
	trans := 0
	k := 0
	for i := 0; i < l1; i++ {
		if !m1[i] {
			continue
		}
		for !m2[k] {
			k++
		}
		if r1[i] != r2[k] {
			trans++
		}
		k++
	}
	m := float64(matches)
	jaro := (m/float64(l1) + m/float64(l2) + (m-float64(trans)/2.0)/m) / 3.0
	prefix := 0
	for i := 0; i < min(4, min(l1, l2)); i++ {
		if r1[i] == r2[i] {
			prefix++
		} else {
			break
		}
	}
	return jaro + float64(prefix)*0.1*(1.0-jaro)
}
