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

// CapabilityPlanChainRequest asks the vertical capability graph for an ordered
// multi-step tool execution chain that satisfies a target tool or produces a
// target semantic DataType from the caller's currently available DataTypes.
type CapabilityPlanChainRequest struct {
	// TargetTool names the final tool to invoke (e.g. "get_covid_stats").
	// Exactly one of TargetTool or TargetType must be provided.
	TargetTool string `json:"target_tool,omitempty"`
	// TargetType names the desired output DataType (e.g. "CovidStats").
	TargetType string `json:"target_type,omitempty"`
	// AvailableTypes lists semantic DataTypes already held by the caller
	// (e.g. ["CountryName"]).
	AvailableTypes []string `json:"available_types,omitempty"`
	// MaxDepth limits the chain length (default 5, max 10).
	MaxDepth int `json:"max_depth,omitempty"`
	// MinTrust excludes tools below this trust score floor (0..1).
	MinTrust float64 `json:"min_trust,omitempty"`
	// ExcludeApprovalRequired omits tools requiring human approval.
	ExcludeApprovalRequired bool `json:"exclude_approval_required,omitempty"`
}

// CapabilityChainStep is one planned tool invocation in a dependency chain.
type CapabilityChainStep struct {
	Step             int               `json:"step"`
	Tool             string            `json:"tool"`
	Version          int               `json:"version"`
	Cluster          string            `json:"cluster,omitempty"`
	TrustScore       float64           `json:"trust_score"`
	RequiresApproval bool              `json:"requires_approval"`
	Inputs           map[string]string `json:"inputs,omitempty"`
	Outputs          map[string]string `json:"outputs,omitempty"`
	// Bindings maps each required input parameter to its data source:
	// "input:<DataType>" or "<prior_tool>.<output_field>".
	Bindings map[string]string `json:"bindings,omitempty"`
}

// CapabilityPlanChainResponse returns the planned tool chain or reports why
// the target could not be satisfied.
type CapabilityPlanChainResponse struct {
	Found         bool                  `json:"found"`
	TargetTool    string                `json:"target_tool,omitempty"`
	TargetType    string                `json:"target_type,omitempty"`
	Steps         []CapabilityChainStep `json:"steps"`
	MissingTypes  []string              `json:"missing_types,omitempty"`
	AvgTrustScore float64               `json:"avg_trust_score,omitempty"`
}

// CapabilitySuggestCompositesRequest queries the COLT co-use graph for tool
// pairs frequently invoked together that are good candidates for composite
// tools or reusable workflow subgraphs.
type CapabilitySuggestCompositesRequest struct {
	// MinCount is the minimum co-occurrence count across workflow instances
	// (default 2).
	MinCount int `json:"min_count,omitempty"`
	// Limit caps the number of returned suggestions (default 10).
	Limit int `json:"limit,omitempty"`
}

// CapabilityCompositeSuggestion describes one frequently co-used tool pair.
type CapabilityCompositeSuggestion struct {
	ToolA         string   `json:"tool_a"`
	ToolB         string   `json:"tool_b"`
	CoUseCount    int      `json:"co_use_count"`
	SharedTypes   []string `json:"shared_types,omitempty"`
	SuggestedName string   `json:"suggested_name"`
}

// CapabilitySuggestCompositesResponse lists ranked composite candidates.
type CapabilitySuggestCompositesResponse struct {
	Suggestions []CapabilityCompositeSuggestion `json:"suggestions"`
}

// PlanCapabilityChain performs a deterministic shortest-path search over the
// vertical capability I/O DataType graph (REQUIRES_INPUT / PRODUCES_OUTPUT) to
// resolve nested tool dependencies.
func (db *DB) PlanCapabilityChain(ctx context.Context, req CapabilityPlanChainRequest) (*CapabilityPlanChainResponse, error) {
	targetTool := strings.TrimSpace(req.TargetTool)
	targetType := strings.TrimSpace(req.TargetType)
	if (targetTool == "" && targetType == "") || (targetTool != "" && targetType != "") {
		return nil, fmt.Errorf("cortexdb: capability_plan_chain: provide exactly one of target_tool or target_type")
	}
	if req.MinTrust < 0 || req.MinTrust > 1 {
		return nil, fmt.Errorf("cortexdb: capability_plan_chain: min_trust %.2f must be in [0, 1]", req.MinTrust)
	}
	maxDepth := req.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 5
	}
	if maxDepth > 10 {
		maxDepth = 10
	}

	nodes, err := db.graph.ListNodes(ctx, &graph.GraphFilter{
		NodeTypes: []string{CapabilityNodeType},
	})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: capability_plan_chain: list capabilities: %w", err)
	}

	allCaps := make([]CapabilityRecord, 0, len(nodes))
	byName := make(map[string]CapabilityRecord, len(nodes))
	for _, n := range nodes {
		if n == nil || n.NodeType != CapabilityNodeType {
			continue
		}
		rec := capabilityRecordFromNode(n, false)
		if req.ExcludeApprovalRequired && rec.RequiresApproval {
			continue
		}
		if req.MinTrust > 0 && rec.TrustScore < req.MinTrust {
			continue
		}
		allCaps = append(allCaps, rec)
		byName[rec.Name] = rec
	}
	// Prefer higher trust_score first so BFS naturally picks more reliable tools on equal depth.
	sort.Slice(allCaps, func(i, j int) bool {
		if allCaps[i].TrustScore != allCaps[j].TrustScore {
			return allCaps[i].TrustScore > allCaps[j].TrustScore
		}
		return allCaps[i].Name < allCaps[j].Name
	})

	if targetTool != "" {
		if _, ok := byName[targetTool]; !ok {
			return &CapabilityPlanChainResponse{
				Found:      false,
				TargetTool: targetTool,
				Steps:      []CapabilityChainStep{},
			}, nil
		}
	}

	type typeSource struct {
		source string // "input:<Type>" or "<tool>.<field>"
	}
	initAvail := map[string]typeSource{}
	for _, t := range req.AvailableTypes {
		t = strings.TrimSpace(t)
		if t != "" {
			initAvail[strings.ToLower(t)] = typeSource{source: "input:" + t}
		}
	}

	type searchState struct {
		avail map[string]typeSource
		used  map[string]bool
		steps []CapabilityChainStep
	}

	stateKey := func(avail map[string]typeSource) string {
		keys := make([]string, 0, len(avail))
		for k := range avail {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return strings.Join(keys, ",")
	}

	canInvoke := func(rec CapabilityRecord, avail map[string]typeSource) (map[string]string, bool) {
		if len(rec.Inputs) == 0 {
			return nil, true
		}
		bindings := make(map[string]string, len(rec.Inputs))
		for param, dt := range rec.Inputs {
			src, ok := avail[strings.ToLower(dt)]
			if !ok {
				return nil, false
			}
			bindings[param] = src.source
		}
		return bindings, true
	}

	// Quick check: if TargetType is already in AvailableTypes, 0 steps needed.
	if targetType != "" {
		if _, ok := initAvail[strings.ToLower(targetType)]; ok {
			return &CapabilityPlanChainResponse{
				Found:      true,
				TargetType: targetType,
				Steps:      []CapabilityChainStep{},
			}, nil
		}
	}

	queue := []searchState{{avail: initAvail, used: map[string]bool{}}}
	visited := map[string]bool{stateKey(initAvail): true}

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		if len(curr.steps) >= maxDepth {
			continue
		}

		for _, rec := range allCaps {
			if curr.used[rec.Name] {
				continue
			}
			bindings, ok := canInvoke(rec, curr.avail)
			if !ok {
				continue
			}

			step := CapabilityChainStep{
				Step:             len(curr.steps) + 1,
				Tool:             rec.Name,
				Version:          rec.Version,
				Cluster:          rec.Cluster,
				TrustScore:       rec.TrustScore,
				RequiresApproval: rec.RequiresApproval,
				Inputs:           rec.Inputs,
				Outputs:          rec.Outputs,
				Bindings:         bindings,
			}
			nextSteps := append(append([]CapabilityChainStep(nil), curr.steps...), step)

			// Check goal satisfaction.
			goalReached := false
			if targetTool != "" && rec.Name == targetTool {
				goalReached = true
			}
			if targetType != "" {
				for _, outDT := range rec.Outputs {
					if strings.EqualFold(outDT, targetType) {
						goalReached = true
						break
					}
				}
			}
			if goalReached {
				var sumTrust float64
				for _, s := range nextSteps {
					sumTrust += s.TrustScore
				}
				avgTrust := math.Round((sumTrust/float64(len(nextSteps)))*10000) / 10000
				return &CapabilityPlanChainResponse{
					Found:         true,
					TargetTool:    targetTool,
					TargetType:    targetType,
					Steps:         nextSteps,
					AvgTrustScore: avgTrust,
				}, nil
			}

			// Only expand intermediate steps that actually add at least one new DataType.
			nextAvail := make(map[string]typeSource, len(curr.avail)+len(rec.Outputs))
			for k, v := range curr.avail {
				nextAvail[k] = v
			}
			addedNew := false
			// Sort output fields for deterministic bindings.
			outFields := make([]string, 0, len(rec.Outputs))
			for f := range rec.Outputs {
				outFields = append(outFields, f)
			}
			sort.Strings(outFields)
			for _, field := range outFields {
				dtKey := strings.ToLower(rec.Outputs[field])
				if _, exists := nextAvail[dtKey]; !exists {
					nextAvail[dtKey] = typeSource{source: rec.Name + "." + field}
					addedNew = true
				}
			}
			if !addedNew {
				continue
			}
			key := stateKey(nextAvail)
			if visited[key] {
				continue
			}
			visited[key] = true
			nextUsed := make(map[string]bool, len(curr.used)+1)
			for k, v := range curr.used {
				nextUsed[k] = v
			}
			nextUsed[rec.Name] = true
			queue = append(queue, searchState{avail: nextAvail, used: nextUsed, steps: nextSteps})
		}
	}

	// Report missing required input types when target_tool could not be reached.
	var missing []string
	if targetTool != "" {
		if rec, ok := byName[targetTool]; ok {
			for _, dt := range rec.Inputs {
				if _, have := initAvail[strings.ToLower(dt)]; !have {
					missing = append(missing, dt)
				}
			}
			sort.Strings(missing)
		}
	} else if targetType != "" {
		missing = []string{targetType}
	}

	return &CapabilityPlanChainResponse{
		Found:        false,
		TargetTool:   targetTool,
		TargetType:   targetType,
		Steps:        []CapabilityChainStep{},
		MissingTypes: missing,
	}, nil
}

// recordCapabilityExecutionQuietly updates the projected Capability node's
// runtime performance & trust score and increments COLT CO_USED_WITH edges
// with sibling tools invoked in the same workflow instance.
func (db *DB) recordCapabilityExecutionQuietly(ctx context.Context, instanceID, toolName string, success bool, durationMS int64) {
	if db == nil || db.graph == nil || strings.TrimSpace(toolName) == "" {
		return
	}
	bgCtx := context.WithoutCancel(ctx)
	capID := capabilityNodeID(toolName)
	node, err := db.graph.GetNode(bgCtx, capID)
	if err != nil || node == nil {
		return
	}
	if node.Properties == nil {
		node.Properties = map[string]any{}
	}
	usage := propInt(node.Properties, "usage_count") + 1
	succ := propInt(node.Properties, "success_count")
	fail := propInt(node.Properties, "failure_count")
	if success {
		succ++
	} else {
		fail++
	}
	prevAvg := propFloat(node.Properties, "avg_latency_ms")
	dur := float64(max(durationMS, 0))
	newAvg := (prevAvg*float64(usage-1) + dur) / float64(usage)

	node.Properties["usage_count"] = usage
	node.Properties["success_count"] = succ
	node.Properties["failure_count"] = fail
	node.Properties["success_rate"] = math.Round(float64(succ)/float64(usage)*10000) / 10000
	node.Properties["avg_latency_ms"] = math.Round(newAvg*100) / 100
	node.Properties["trust_score"] = computeTrustScore(succ, usage)
	node.Properties["last_used_at"] = time.Now().UTC().Format(time.RFC3339)
	_ = db.graph.UpsertNode(bgCtx, node)

	// Maintain COLT CO_USED_WITH edges against distinct sibling tools already
	// executed in this workflow instance.
	if instanceID == "" {
		return
	}
	obs, err := db.ListWorkflowObservations(bgCtx, WorkflowObservationsRequest{
		InstanceID: instanceID,
		Kind:       WorkflowObsToolEnded,
		Limit:      200,
	})
	if err != nil || len(obs.Observations) < 2 {
		return
	}
	// Only count the current tool once per instance against each distinct peer.
	seenCurrent := 0
	peers := map[string]struct{}{}
	for _, o := range obs.Observations {
		ref, _ := o.Data["tool"].(string)
		peerName, _, _ := strings.Cut(strings.TrimSpace(ref), "@")
		if peerName == "" {
			continue
		}
		if peerName == toolName {
			seenCurrent++
			continue
		}
		peers[peerName] = struct{}{}
	}
	if seenCurrent > 1 || len(peers) == 0 {
		return
	}
	for peerName := range peers {
		peerID := capabilityNodeID(peerName)
		if peerNode, err := db.graph.GetNode(bgCtx, peerID); err != nil || peerNode == nil {
			continue
		}
		a, b := capID, peerID
		if a > b {
			a, b = b, a
		}
		edgeID := capabilityCoUsedEdgeID(toolName, peerName)
		count := 1
		var existing *graph.GraphEdge
		if outEdges, err := db.graph.GetEdges(bgCtx, a, "out"); err == nil {
			for _, e := range outEdges {
				if e != nil && e.ID == edgeID {
					existing = e
					break
				}
			}
		}
		if existing != nil {
			if lastInst, _ := existing.Properties["last_instance_id"].(string); lastInst == instanceID {
				continue
			}
			count = propInt(existing.Properties, "count") + 1
		}
		_ = db.graph.UpsertEdge(bgCtx, &graph.GraphEdge{
			ID:         edgeID,
			FromNodeID: a,
			ToNodeID:   b,
			EdgeType:   CapabilityEdgeCoUsedWith,
			Weight:     float64(count),
			Properties: map[string]any{
				"count":            count,
				"last_instance_id": instanceID,
				"updated_at":       time.Now().UTC().Format(time.RFC3339),
			},
		})
	}
}

// SuggestCompositeCapabilities scans COLT CO_USED_WITH edges in the vertical
// graph and returns frequently co-invoked tool pairs that are candidates for
// composite tools or reusable sub-workflows.
func (db *DB) SuggestCompositeCapabilities(ctx context.Context, req CapabilitySuggestCompositesRequest) (*CapabilitySuggestCompositesResponse, error) {
	minCount := req.MinCount
	if minCount <= 0 {
		minCount = 2
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}

	nodes, err := db.graph.ListNodes(ctx, &graph.GraphFilter{
		NodeTypes: []string{CapabilityNodeType},
	})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: capability_suggest_composites: list capabilities: %w", err)
	}
	byID := make(map[string]CapabilityRecord, len(nodes))
	for _, n := range nodes {
		if n != nil && n.NodeType == CapabilityNodeType {
			byID[n.ID] = capabilityRecordFromNode(n, false)
		}
	}

	seenEdges := map[string]struct{}{}
	suggestions := []CapabilityCompositeSuggestion{}
	for capID := range byID {
		edges, err := db.graph.GetEdges(ctx, capID, "both")
		if err != nil {
			continue
		}
		for _, e := range edges {
			if e.EdgeType != CapabilityEdgeCoUsedWith {
				continue
			}
			if _, ok := seenEdges[e.ID]; ok {
				continue
			}
			seenEdges[e.ID] = struct{}{}
			count := max(1, propInt(e.Properties, "count"))
			if count < minCount {
				continue
			}
			recA, okA := byID[e.FromNodeID]
			recB, okB := byID[e.ToNodeID]
			if !okA || !okB {
				continue
			}
			shared := sharedDataTypes(recA, recB)
			nameA, nameB := recA.Name, recB.Name
			if nameA > nameB {
				nameA, nameB = nameB, nameA
			}
			suggestions = append(suggestions, CapabilityCompositeSuggestion{
				ToolA:         nameA,
				ToolB:         nameB,
				CoUseCount:    count,
				SharedTypes:   shared,
				SuggestedName: nameA + "_and_" + nameB,
			})
		}
	}

	sort.Slice(suggestions, func(i, j int) bool {
		if suggestions[i].CoUseCount != suggestions[j].CoUseCount {
			return suggestions[i].CoUseCount > suggestions[j].CoUseCount
		}
		if len(suggestions[i].SharedTypes) != len(suggestions[j].SharedTypes) {
			return len(suggestions[i].SharedTypes) > len(suggestions[j].SharedTypes)
		}
		return suggestions[i].SuggestedName < suggestions[j].SuggestedName
	})
	if len(suggestions) > limit {
		suggestions = suggestions[:limit]
	}
	return &CapabilitySuggestCompositesResponse{Suggestions: suggestions}, nil
}

func sharedDataTypes(a, b CapabilityRecord) []string {
	set := map[string]string{}
	check := func(outs, ins map[string]string) {
		for _, ot := range outs {
			for _, it := range ins {
				if strings.EqualFold(ot, it) {
					set[strings.ToLower(ot)] = ot
				}
			}
		}
	}
	check(a.Outputs, b.Inputs)
	check(b.Outputs, a.Inputs)
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for _, v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}
