package cortexdb

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

const (
	// CapabilityNodeType is the vertical graph node type for a projected
	// workflow tool capability.
	CapabilityNodeType = "Capability"
	// CapabilityTargetNodeType is the vertical graph node type representing an
	// entity/object type a capability can operate on.
	CapabilityTargetNodeType = "ObjectType"
	// CapabilityDataTypeNodeType represents a semantic I/O data type node used
	// to model tool dependencies (e.g. ISO_3166_1_alpha_2, ServiceIdentifier).
	CapabilityDataTypeNodeType = "DataType"
	// CapabilityClusterNodeType groups functionally equivalent tools for
	// trust-ranked failover and discovery.
	CapabilityClusterNodeType = "ToolCluster"

	// CapabilityIDPrefix prefixes capability node IDs ("capability:<tool>").
	CapabilityIDPrefix = "capability:"
	// CapabilityTargetIDPrefix prefixes target object type node IDs
	// ("object_type:<lower_type>").
	CapabilityTargetIDPrefix = "object_type:"
	// CapabilityDataTypeIDPrefix prefixes semantic data type node IDs
	// ("data_type:<lower_type>").
	CapabilityDataTypeIDPrefix = "data_type:"
	// CapabilityClusterIDPrefix prefixes functional cluster node IDs
	// ("tool_cluster:<lower_cluster>").
	CapabilityClusterIDPrefix = "tool_cluster:"

	// CapabilityEdgeOperatesOn links a Capability node to an ObjectType node.
	CapabilityEdgeOperatesOn = "OPERATES_ON"
	// CapabilityEdgeRequiresInput links a Capability node to a DataType it needs.
	CapabilityEdgeRequiresInput = "REQUIRES_INPUT"
	// CapabilityEdgeProducesOutput links a Capability node to a DataType it produces.
	CapabilityEdgeProducesOutput = "PRODUCES_OUTPUT"
	// CapabilityEdgeInCluster links a Capability node to a ToolCluster node.
	CapabilityEdgeInCluster = "IN_CLUSTER"
	// CapabilityEdgeCoUsedWith links two Capability nodes frequently invoked together (COLT).
	CapabilityEdgeCoUsedWith = "CO_USED_WITH"
)

// CapabilityRecord describes one agent capability projected into the vertical
// knowledge graph, including its semantic I/O types, functional cluster, trust
// telemetry, and collaborative partner tools.
type CapabilityRecord struct {
	NodeID           string            `json:"node_id"`
	Name             string            `json:"name"`
	Version          int               `json:"version"`
	Kind             string            `json:"kind"`
	Effect           string            `json:"effect"`
	Description      string            `json:"description,omitempty"`
	OperatesOn       []string          `json:"operates_on,omitempty"`
	Cluster          string            `json:"cluster,omitempty"`
	DataTrust        string            `json:"data_trust,omitempty"`
	Inputs           map[string]string `json:"inputs,omitempty"`
	Outputs          map[string]string `json:"outputs,omitempty"`
	RequiresApproval bool              `json:"requires_approval"`
	UsageCount       int               `json:"usage_count,omitempty"`
	SuccessCount     int               `json:"success_count,omitempty"`
	FailureCount     int               `json:"failure_count,omitempty"`
	SuccessRate      float64           `json:"success_rate,omitempty"`
	AvgLatencyMS     float64           `json:"avg_latency_ms,omitempty"`
	TrustScore       float64           `json:"trust_score"`
	CoUsedWith       []string          `json:"co_used_with,omitempty"`
	InputSchema      map[string]any    `json:"input_schema,omitempty"`
	OutputSchema     map[string]any    `json:"output_schema,omitempty"`
}

// CapabilityDiscoverRequest asks the vertical knowledge graph which
// capabilities apply to a specific entity, object type, cluster, trust floor,
// or effect class.
type CapabilityDiscoverRequest struct {
	// Entity is an optional entity node ID or name (e.g. "checkout-service" or
	// "svc:checkout"). When set, CortexDB resolves the node in the vertical
	// graph and discovers capabilities matching its node type and any ontology
	// interfaces it implements.
	Entity string `json:"entity,omitempty"`
	// ObjectType is an optional entity/object type (e.g. "Service").
	ObjectType string `json:"object_type,omitempty"`
	// Cluster filters to capabilities belonging to a functional equivalence
	// cluster (e.g. "web_search", "metrics_query"), ordered by TrustScore DESC.
	Cluster string `json:"cluster,omitempty"`
	// Effect optionally filters by "read", "write", or "external".
	Effect string `json:"effect,omitempty"`
	// MinTrust excludes capabilities whose verification-based trust_score is
	// below this floor (0..1). Unused tools start at neutral 0.5.
	MinTrust float64 `json:"min_trust,omitempty"`
	// ExcludeApprovalRequired omits capabilities with requires_approval=true.
	ExcludeApprovalRequired bool `json:"exclude_approval_required,omitempty"`
	// IncludeCollaborators (COLT) also populates Collaborators with tools
	// frequently co-used with the matched capabilities.
	IncludeCollaborators bool `json:"include_collaborators,omitempty"`
	// IncludeSchemas includes input_schema and output_schema on each record.
	IncludeSchemas bool `json:"include_schemas,omitempty"`
}

// CapabilityDiscoverResponse returns the capabilities discovered from the
// vertical knowledge graph.
type CapabilityDiscoverResponse struct {
	ResolvedEntityID   string             `json:"resolved_entity_id,omitempty"`
	ResolvedEntityName string             `json:"resolved_entity_name,omitempty"`
	ResolvedObjectType string             `json:"resolved_object_type,omitempty"`
	MatchedTypes       []string           `json:"matched_types,omitempty"`
	Capabilities       []CapabilityRecord `json:"capabilities"`
	Collaborators      []CapabilityRecord `json:"collaborators,omitempty"`
}

func capabilityNodeID(toolName string) string {
	return CapabilityIDPrefix + strings.TrimSpace(toolName)
}

func capabilityTargetNodeID(objectType string) string {
	return CapabilityTargetIDPrefix + strings.ToLower(strings.TrimSpace(objectType))
}

func capabilityDataTypeNodeID(dataType string) string {
	return CapabilityDataTypeIDPrefix + strings.ToLower(strings.TrimSpace(dataType))
}

func capabilityClusterNodeID(cluster string) string {
	return CapabilityClusterIDPrefix + strings.ToLower(strings.TrimSpace(cluster))
}

func capabilityEdgeID(toolName, objectType string) string {
	return fmt.Sprintf("edge:capability:%s:operates_on:%s", strings.TrimSpace(toolName), strings.ToLower(strings.TrimSpace(objectType)))
}

func capabilityInputEdgeID(toolName, param, dataType string) string {
	return fmt.Sprintf("edge:capability:%s:requires_input:%s:%s",
		strings.TrimSpace(toolName), strings.ToLower(strings.TrimSpace(param)), strings.ToLower(strings.TrimSpace(dataType)))
}

func capabilityOutputEdgeID(toolName, field, dataType string) string {
	return fmt.Sprintf("edge:capability:%s:produces_output:%s:%s",
		strings.TrimSpace(toolName), strings.ToLower(strings.TrimSpace(field)), strings.ToLower(strings.TrimSpace(dataType)))
}

func capabilityClusterEdgeID(toolName, cluster string) string {
	return fmt.Sprintf("edge:capability:%s:in_cluster:%s", strings.TrimSpace(toolName), strings.ToLower(strings.TrimSpace(cluster)))
}

func capabilityCoUsedEdgeID(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a > b {
		a, b = b, a
	}
	return fmt.Sprintf("edge:capability:co_used:%s:%s", a, b)
}

func normalizeCapabilityTargets(targets []string) []string {
	if len(targets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(targets))
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		key := strings.ToLower(t)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
	}
	return out
}

// mergeCapabilityDataTypes merges explicit param/field -> DataType bindings
// with any "x-data-type" annotations declared inside a JSON Schema's properties.
func mergeCapabilityDataTypes(explicit map[string]string, schema map[string]any) map[string]string {
	out := map[string]string{}
	if props, ok := schema["properties"].(map[string]any); ok {
		for k, raw := range props {
			if m, ok := raw.(map[string]any); ok {
				if dt, ok := m["x-data-type"].(string); ok && strings.TrimSpace(dt) != "" {
					out[strings.TrimSpace(k)] = strings.TrimSpace(dt)
				}
			}
		}
	}
	for k, v := range explicit {
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// computeTrustScore returns a Laplace-smoothed reliability score in (0, 1).
// Unused tools start at neutral 0.5; sustained successes approach 1.0 while
// failures push the score down.
func computeTrustScore(successCount, usageCount int) float64 {
	raw := (float64(successCount) + 2.0) / (float64(usageCount) + 4.0)
	return math.Round(raw*10000) / 10000
}

// ProjectWorkflowToolCapability projects a registered WorkflowTool into the
// vertical knowledge graph as a Capability node linked via OPERATES_ON,
// REQUIRES_INPUT, PRODUCES_OUTPUT, and IN_CLUSTER edges.
func (db *DB) ProjectWorkflowToolCapability(ctx context.Context, tool WorkflowTool) error {
	if db == nil || db.graph == nil {
		return nil
	}
	capID := capabilityNodeID(tool.Name)
	content := tool.Name
	if desc := strings.TrimSpace(tool.Description); desc != "" {
		content = tool.Name + ": " + desc
	}
	operatesOn := normalizeCapabilityTargets(tool.OperatesOn)
	inputs := mergeCapabilityDataTypes(tool.Inputs, tool.InputSchema)
	outputs := mergeCapabilityDataTypes(tool.Outputs, tool.OutputSchema)
	cluster := strings.TrimSpace(tool.Cluster)
	dataTrust := strings.ToLower(strings.TrimSpace(tool.DataTrust))

	// Preserve accumulated runtime trust/usage telemetry across tool re-registrations.
	usageCount, successCount, failureCount := 0, 0, 0
	var avgLatencyMS float64
	var lastUsedAt string
	if prev, err := db.graph.GetNode(ctx, capID); err == nil && prev != nil {
		usageCount = propInt(prev.Properties, "usage_count")
		successCount = propInt(prev.Properties, "success_count")
		failureCount = propInt(prev.Properties, "failure_count")
		avgLatencyMS = propFloat(prev.Properties, "avg_latency_ms")
		lastUsedAt, _ = prev.Properties["last_used_at"].(string)
	}
	trustScore := computeTrustScore(successCount, usageCount)
	var successRate float64
	if usageCount > 0 {
		successRate = math.Round(float64(successCount)/float64(usageCount)*10000) / 10000
	}

	props := map[string]any{
		"name":              tool.Name,
		"version":           tool.Version,
		"kind":              tool.Kind,
		"effect":            tool.Effect,
		"description":       tool.Description,
		"requires_approval": tool.RequiresApproval,
		"operates_on":       operatesOn,
		"usage_count":       usageCount,
		"success_count":     successCount,
		"failure_count":     failureCount,
		"success_rate":      successRate,
		"avg_latency_ms":    avgLatencyMS,
		"trust_score":       trustScore,
		"source":            "workflow_registry",
	}
	if cluster != "" {
		props["cluster"] = cluster
	}
	if dataTrust != "" {
		props["data_trust"] = dataTrust
	}
	if len(inputs) > 0 {
		props["inputs"] = inputs
	}
	if len(outputs) > 0 {
		props["outputs"] = outputs
	}
	if lastUsedAt != "" {
		props["last_used_at"] = lastUsedAt
	}
	if len(tool.InputSchema) > 0 {
		props["input_schema"] = tool.InputSchema
	}
	if len(tool.OutputSchema) > 0 {
		props["output_schema"] = tool.OutputSchema
	}
	if err := db.graph.UpsertNode(ctx, &graph.GraphNode{
		ID:         capID,
		NodeType:   CapabilityNodeType,
		Content:    content,
		Properties: props,
	}); err != nil {
		return fmt.Errorf("project capability node %s: %w", tool.Name, err)
	}

	// Build desired projected edges so stale edges from earlier versions are pruned.
	desiredEdges := map[string]struct{}{}
	for _, targetType := range operatesOn {
		desiredEdges[capabilityEdgeID(tool.Name, targetType)] = struct{}{}
	}
	for param, dt := range inputs {
		desiredEdges[capabilityInputEdgeID(tool.Name, param, dt)] = struct{}{}
	}
	for field, dt := range outputs {
		desiredEdges[capabilityOutputEdgeID(tool.Name, field, dt)] = struct{}{}
	}
	if cluster != "" {
		desiredEdges[capabilityClusterEdgeID(tool.Name, cluster)] = struct{}{}
	}

	if existing, err := db.graph.GetEdges(ctx, capID, "out"); err == nil {
		for _, e := range existing {
			switch e.EdgeType {
			case CapabilityEdgeOperatesOn, CapabilityEdgeRequiresInput, CapabilityEdgeProducesOutput, CapabilityEdgeInCluster:
				if _, keep := desiredEdges[e.ID]; !keep {
					_ = db.graph.DeleteEdge(ctx, e.ID)
				}
			}
		}
	}

	for _, targetType := range operatesOn {
		targetID := capabilityTargetNodeID(targetType)
		if err := db.graph.UpsertNode(ctx, &graph.GraphNode{
			ID:       targetID,
			NodeType: CapabilityTargetNodeType,
			Content:  targetType,
			Properties: map[string]any{
				"name":        targetType,
				"object_type": targetType,
				"source":      "capability_projection",
			},
		}); err != nil {
			return fmt.Errorf("project capability target %s: %w", targetType, err)
		}
		if err := db.graph.UpsertEdge(ctx, &graph.GraphEdge{
			ID:         capabilityEdgeID(tool.Name, targetType),
			FromNodeID: capID,
			ToNodeID:   targetID,
			EdgeType:   CapabilityEdgeOperatesOn,
			Weight:     1.0,
			Properties: map[string]any{
				"tool":              tool.Name,
				"version":           tool.Version,
				"object_type":       targetType,
				"effect":            tool.Effect,
				"requires_approval": tool.RequiresApproval,
			},
		}); err != nil {
			return fmt.Errorf("project capability edge %s -> %s: %w", tool.Name, targetType, err)
		}
	}

	for param, dt := range inputs {
		dtID := capabilityDataTypeNodeID(dt)
		if err := db.graph.UpsertNode(ctx, &graph.GraphNode{
			ID:       dtID,
			NodeType: CapabilityDataTypeNodeType,
			Content:  dt,
			Properties: map[string]any{
				"name":      dt,
				"data_type": dt,
				"source":    "capability_projection",
			},
		}); err != nil {
			return fmt.Errorf("project input data type %s: %w", dt, err)
		}
		if err := db.graph.UpsertEdge(ctx, &graph.GraphEdge{
			ID:         capabilityInputEdgeID(tool.Name, param, dt),
			FromNodeID: capID,
			ToNodeID:   dtID,
			EdgeType:   CapabilityEdgeRequiresInput,
			Weight:     1.0,
			Properties: map[string]any{
				"tool":      tool.Name,
				"parameter": param,
				"data_type": dt,
			},
		}); err != nil {
			return fmt.Errorf("project requires_input edge %s(%s) -> %s: %w", tool.Name, param, dt, err)
		}
	}

	for field, dt := range outputs {
		dtID := capabilityDataTypeNodeID(dt)
		if err := db.graph.UpsertNode(ctx, &graph.GraphNode{
			ID:       dtID,
			NodeType: CapabilityDataTypeNodeType,
			Content:  dt,
			Properties: map[string]any{
				"name":      dt,
				"data_type": dt,
				"source":    "capability_projection",
			},
		}); err != nil {
			return fmt.Errorf("project output data type %s: %w", dt, err)
		}
		if err := db.graph.UpsertEdge(ctx, &graph.GraphEdge{
			ID:         capabilityOutputEdgeID(tool.Name, field, dt),
			FromNodeID: capID,
			ToNodeID:   dtID,
			EdgeType:   CapabilityEdgeProducesOutput,
			Weight:     1.0,
			Properties: map[string]any{
				"tool":      tool.Name,
				"field":     field,
				"data_type": dt,
			},
		}); err != nil {
			return fmt.Errorf("project produces_output edge %s.%s -> %s: %w", tool.Name, field, dt, err)
		}
	}

	if cluster != "" {
		clID := capabilityClusterNodeID(cluster)
		if err := db.graph.UpsertNode(ctx, &graph.GraphNode{
			ID:       clID,
			NodeType: CapabilityClusterNodeType,
			Content:  cluster,
			Properties: map[string]any{
				"name":    cluster,
				"cluster": cluster,
				"source":  "capability_projection",
			},
		}); err != nil {
			return fmt.Errorf("project tool cluster %s: %w", cluster, err)
		}
		if err := db.graph.UpsertEdge(ctx, &graph.GraphEdge{
			ID:         capabilityClusterEdgeID(tool.Name, cluster),
			FromNodeID: capID,
			ToNodeID:   clID,
			EdgeType:   CapabilityEdgeInCluster,
			Weight:     1.0,
			Properties: map[string]any{
				"tool":    tool.Name,
				"cluster": cluster,
			},
		}); err != nil {
			return fmt.Errorf("project in_cluster edge %s -> %s: %w", tool.Name, cluster, err)
		}
	}
	return nil
}

// DiscoverCapabilities queries the vertical knowledge graph for Capability
// nodes matching an entity, object type, functional cluster, effect class,
// minimum trust score, and approval policy.
func (db *DB) DiscoverCapabilities(ctx context.Context, req CapabilityDiscoverRequest) (*CapabilityDiscoverResponse, error) {
	if req.Effect != "" {
		switch req.Effect {
		case WorkflowEffectRead, WorkflowEffectWrite, WorkflowEffectExternal:
		default:
			return nil, fmt.Errorf("cortexdb: capability_discover: invalid effect %q (want read, write, or external)", req.Effect)
		}
	}
	if req.MinTrust < 0 || req.MinTrust > 1 {
		return nil, fmt.Errorf("cortexdb: capability_discover: min_trust %.2f must be in [0, 1]", req.MinTrust)
	}
	resp := &CapabilityDiscoverResponse{
		Capabilities: []CapabilityRecord{},
	}

	targetTypes := []string{}
	addType := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" {
			return
		}
		for _, existing := range targetTypes {
			if strings.EqualFold(existing, t) {
				return
			}
		}
		targetTypes = append(targetTypes, t)
	}

	if entityRef := strings.TrimSpace(req.Entity); entityRef != "" {
		node, err := db.resolveCapabilityEntity(ctx, entityRef)
		if err != nil {
			return nil, err
		}
		if node != nil {
			resp.ResolvedEntityID = node.ID
			if name, _ := node.Properties["name"].(string); strings.TrimSpace(name) != "" {
				resp.ResolvedEntityName = name
			} else {
				resp.ResolvedEntityName = node.Content
			}
			resp.ResolvedObjectType = node.NodeType
			addType(node.NodeType)
		}
	}
	if ot := strings.TrimSpace(req.ObjectType); ot != "" {
		addType(ot)
	}

	if len(targetTypes) > 0 {
		if compiled, err := db.activeCompiledOntology(ctx); err == nil && compiled != nil {
			for _, t := range append([]string(nil), targetTypes...) {
				if obj, ok := compiled.objectType(t); ok {
					addType(obj.APIName)
					for _, iface := range obj.Implements {
						addType(iface)
					}
				}
				if _, ok := compiled.interfaceType(t); ok {
					for _, impl := range compiled.implementingObjectTypes(t) {
						addType(impl)
					}
				}
			}
		}
		resp.MatchedTypes = targetTypes
	}

	clusterFilter := strings.TrimSpace(req.Cluster)

	// Gather candidate Capability nodes from the vertical graph.
	var capNodes []*graph.GraphNode
	switch {
	case len(targetTypes) > 0:
		capIDs := map[string]struct{}{}
		for _, t := range targetTypes {
			edges, err := db.graph.GetEdges(ctx, capabilityTargetNodeID(t), "in")
			if err != nil {
				continue
			}
			for _, e := range edges {
				if e.EdgeType == CapabilityEdgeOperatesOn {
					capIDs[e.FromNodeID] = struct{}{}
				}
			}
		}
		if len(capIDs) > 0 {
			ids := make([]string, 0, len(capIDs))
			for id := range capIDs {
				ids = append(ids, id)
			}
			loaded, err := db.graph.GetNodesBatch(ctx, ids)
			if err != nil {
				return nil, fmt.Errorf("cortexdb: capability_discover: load capabilities: %w", err)
			}
			capNodes = loaded
		}
	case clusterFilter != "":
		edges, err := db.graph.GetEdges(ctx, capabilityClusterNodeID(clusterFilter), "in")
		if err == nil && len(edges) > 0 {
			ids := make([]string, 0, len(edges))
			for _, e := range edges {
				if e.EdgeType == CapabilityEdgeInCluster {
					ids = append(ids, e.FromNodeID)
				}
			}
			if len(ids) > 0 {
				loaded, err := db.graph.GetNodesBatch(ctx, ids)
				if err != nil {
					return nil, fmt.Errorf("cortexdb: capability_discover: load cluster capabilities: %w", err)
				}
				capNodes = loaded
			}
		}
	default:
		loaded, err := db.graph.ListNodes(ctx, &graph.GraphFilter{
			NodeTypes: []string{CapabilityNodeType},
		})
		if err != nil {
			return nil, fmt.Errorf("cortexdb: capability_discover: list capabilities: %w", err)
		}
		capNodes = loaded
	}

	matchedIDs := map[string]struct{}{}
	for _, node := range capNodes {
		if node == nil || node.NodeType != CapabilityNodeType {
			continue
		}
		rec := capabilityRecordFromNode(node, req.IncludeSchemas)
		if clusterFilter != "" && !strings.EqualFold(rec.Cluster, clusterFilter) {
			continue
		}
		if req.Effect != "" && !strings.EqualFold(rec.Effect, req.Effect) {
			continue
		}
		if req.ExcludeApprovalRequired && rec.RequiresApproval {
			continue
		}
		if req.MinTrust > 0 && rec.TrustScore < req.MinTrust {
			continue
		}
		rec.CoUsedWith = db.capabilityCollaboratorNames(ctx, node.ID)
		matchedIDs[node.ID] = struct{}{}
		resp.Capabilities = append(resp.Capabilities, rec)
	}

	sortByTrust := clusterFilter != "" || req.MinTrust > 0
	sort.Slice(resp.Capabilities, func(i, j int) bool {
		if sortByTrust && resp.Capabilities[i].TrustScore != resp.Capabilities[j].TrustScore {
			return resp.Capabilities[i].TrustScore > resp.Capabilities[j].TrustScore
		}
		return resp.Capabilities[i].Name < resp.Capabilities[j].Name
	})

	if req.IncludeCollaborators && len(matchedIDs) > 0 {
		partnerScores := map[string]int{}
		for capID := range matchedIDs {
			edges, err := db.graph.GetEdges(ctx, capID, "both")
			if err != nil {
				continue
			}
			for _, e := range edges {
				if e.EdgeType != CapabilityEdgeCoUsedWith {
					continue
				}
				other := farEnd(e, capID)
				if _, already := matchedIDs[other]; already {
					continue
				}
				partnerScores[other] += max(1, propInt(e.Properties, "count"))
			}
		}
		if len(partnerScores) > 0 {
			ids := make([]string, 0, len(partnerScores))
			for id := range partnerScores {
				ids = append(ids, id)
			}
			if nodes, err := db.graph.GetNodesBatch(ctx, ids); err == nil {
				for _, node := range nodes {
					if node == nil || node.NodeType != CapabilityNodeType {
						continue
					}
					rec := capabilityRecordFromNode(node, req.IncludeSchemas)
					if req.ExcludeApprovalRequired && rec.RequiresApproval {
						continue
					}
					if req.MinTrust > 0 && rec.TrustScore < req.MinTrust {
						continue
					}
					resp.Collaborators = append(resp.Collaborators, rec)
				}
				sort.Slice(resp.Collaborators, func(i, j int) bool {
					ci, cj := partnerScores[resp.Collaborators[i].NodeID], partnerScores[resp.Collaborators[j].NodeID]
					if ci != cj {
						return ci > cj
					}
					return resp.Collaborators[i].Name < resp.Collaborators[j].Name
				})
			}
		}
	}

	return resp, nil
}

func (db *DB) capabilityCollaboratorNames(ctx context.Context, capID string) []string {
	edges, err := db.graph.GetEdges(ctx, capID, "both")
	if err != nil || len(edges) == 0 {
		return nil
	}
	type pair struct {
		name  string
		count int
	}
	var pairs []pair
	for _, e := range edges {
		if e.EdgeType != CapabilityEdgeCoUsedWith {
			continue
		}
		other := farEnd(e, capID)
		name := strings.TrimPrefix(other, CapabilityIDPrefix)
		if name == "" {
			continue
		}
		pairs = append(pairs, pair{name: name, count: max(1, propInt(e.Properties, "count"))})
	}
	if len(pairs) == 0 {
		return nil
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].count != pairs[j].count {
			return pairs[i].count > pairs[j].count
		}
		return pairs[i].name < pairs[j].name
	})
	out := make([]string, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, p.name)
	}
	return out
}

func (db *DB) resolveCapabilityEntity(ctx context.Context, entityRef string) (*graph.GraphNode, error) {
	if node, err := db.graph.GetNode(ctx, entityRef); err == nil && node != nil {
		return node, nil
	}
	found, err := db.GraphRAGTools().FindNodes(ctx, ToolFindNodesRequest{
		Names:      []string{entityRef},
		Limit:      1,
		SkipChunks: true,
	})
	if err != nil {
		return nil, fmt.Errorf("cortexdb: capability_discover: find entity %q: %w", entityRef, err)
	}
	if found != nil && len(found.Matches) > 0 && len(found.Matches[0].Nodes) > 0 {
		return found.Matches[0].Nodes[0], nil
	}
	return nil, nil
}

func propInt(props map[string]any, key string) int {
	if props == nil {
		return 0
	}
	switch v := props[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}

func propFloat(props map[string]any, key string) float64 {
	if props == nil {
		return 0
	}
	switch v := props[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return 0
}

func propStringMap(props map[string]any, key string) map[string]string {
	if props == nil {
		return nil
	}
	switch m := props[key].(type) {
	case map[string]string:
		if len(m) == 0 {
			return nil
		}
		cp := make(map[string]string, len(m))
		for k, v := range m {
			cp[k] = v
		}
		return cp
	case map[string]any:
		if len(m) == 0 {
			return nil
		}
		cp := make(map[string]string, len(m))
		for k, v := range m {
			if s, ok := v.(string); ok && s != "" {
				cp[k] = s
			}
		}
		if len(cp) == 0 {
			return nil
		}
		return cp
	}
	return nil
}

func capabilityRecordFromNode(node *graph.GraphNode, includeSchemas bool) CapabilityRecord {
	rec := CapabilityRecord{
		NodeID: node.ID,
	}
	if name, _ := node.Properties["name"].(string); name != "" {
		rec.Name = name
	} else {
		rec.Name = strings.TrimPrefix(node.ID, CapabilityIDPrefix)
	}
	rec.Version = propInt(node.Properties, "version")
	rec.Kind, _ = node.Properties["kind"].(string)
	rec.Effect, _ = node.Properties["effect"].(string)
	rec.Description, _ = node.Properties["description"].(string)
	rec.Cluster, _ = node.Properties["cluster"].(string)
	rec.DataTrust, _ = node.Properties["data_trust"].(string)
	rec.Inputs = propStringMap(node.Properties, "inputs")
	rec.Outputs = propStringMap(node.Properties, "outputs")
	rec.RequiresApproval, _ = node.Properties["requires_approval"].(bool)
	rec.UsageCount = propInt(node.Properties, "usage_count")
	rec.SuccessCount = propInt(node.Properties, "success_count")
	rec.FailureCount = propInt(node.Properties, "failure_count")
	rec.SuccessRate = propFloat(node.Properties, "success_rate")
	rec.AvgLatencyMS = propFloat(node.Properties, "avg_latency_ms")
	if _, hasTrust := node.Properties["trust_score"]; hasTrust {
		rec.TrustScore = propFloat(node.Properties, "trust_score")
	} else {
		rec.TrustScore = computeTrustScore(rec.SuccessCount, rec.UsageCount)
	}
	switch raw := node.Properties["operates_on"].(type) {
	case []string:
		rec.OperatesOn = append([]string(nil), raw...)
	case []any:
		for _, item := range raw {
			if s, ok := item.(string); ok && s != "" {
				rec.OperatesOn = append(rec.OperatesOn, s)
			}
		}
	}
	if includeSchemas {
		if m, ok := node.Properties["input_schema"].(map[string]any); ok {
			rec.InputSchema = m
		}
		if m, ok := node.Properties["output_schema"].(map[string]any); ok {
			rec.OutputSchema = m
		}
	}
	return rec
}
