package cortexdb

import (
	"context"
	"fmt"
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
	// CapabilityIDPrefix prefixes capability node IDs ("capability:<tool>").
	CapabilityIDPrefix = "capability:"
	// CapabilityTargetIDPrefix prefixes target object type node IDs
	// ("object_type:<lower_type>").
	CapabilityTargetIDPrefix = "object_type:"
	// CapabilityEdgeOperatesOn links a Capability node to an ObjectType node.
	CapabilityEdgeOperatesOn = "OPERATES_ON"
)

// CapabilityRecord describes one agent capability projected into the vertical
// knowledge graph.
type CapabilityRecord struct {
	NodeID           string         `json:"node_id"`
	Name             string         `json:"name"`
	Version          int            `json:"version"`
	Kind             string         `json:"kind"`
	Effect           string         `json:"effect"`
	Description      string         `json:"description,omitempty"`
	OperatesOn       []string       `json:"operates_on,omitempty"`
	RequiresApproval bool           `json:"requires_approval"`
	InputSchema      map[string]any `json:"input_schema,omitempty"`
	OutputSchema     map[string]any `json:"output_schema,omitempty"`
}

// CapabilityDiscoverRequest asks the vertical knowledge graph which
// capabilities apply to a specific entity, object type, or effect class.
type CapabilityDiscoverRequest struct {
	// Entity is an optional entity node ID or name (e.g. "checkout-service" or
	// "svc:checkout"). When set, CortexDB resolves the node in the vertical
	// graph and discovers capabilities matching its node type and any ontology
	// interfaces it implements.
	Entity string `json:"entity,omitempty"`
	// ObjectType is an optional entity/object type (e.g. "Service").
	ObjectType string `json:"object_type,omitempty"`
	// Effect optionally filters by "read", "write", or "external".
	Effect string `json:"effect,omitempty"`
	// ExcludeApprovalRequired omits capabilities with requires_approval=true.
	ExcludeApprovalRequired bool `json:"exclude_approval_required,omitempty"`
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
}

func capabilityNodeID(toolName string) string {
	return CapabilityIDPrefix + strings.TrimSpace(toolName)
}

func capabilityTargetNodeID(objectType string) string {
	return CapabilityTargetIDPrefix + strings.ToLower(strings.TrimSpace(objectType))
}

func capabilityEdgeID(toolName, objectType string) string {
	return fmt.Sprintf("edge:capability:%s:operates_on:%s", strings.TrimSpace(toolName), strings.ToLower(strings.TrimSpace(objectType)))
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

// ProjectWorkflowToolCapability projects a registered WorkflowTool into the
// vertical knowledge graph as a Capability node linked via OPERATES_ON edges
// to its declared ObjectType targets.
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
	props := map[string]any{
		"name":              tool.Name,
		"version":           tool.Version,
		"kind":              tool.Kind,
		"effect":            tool.Effect,
		"description":       tool.Description,
		"requires_approval": tool.RequiresApproval,
		"operates_on":       operatesOn,
		"source":            "workflow_registry",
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

	// Remove stale OPERATES_ON edges if a newer version narrowed operates_on.
	desiredEdges := make(map[string]struct{}, len(operatesOn))
	for _, targetType := range operatesOn {
		desiredEdges[capabilityEdgeID(tool.Name, targetType)] = struct{}{}
	}
	if existing, err := db.graph.GetEdges(ctx, capID, "out"); err == nil {
		for _, e := range existing {
			if e.EdgeType == CapabilityEdgeOperatesOn {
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
	return nil
}

// DiscoverCapabilities queries the vertical knowledge graph for Capability
// nodes matching an entity, object type, effect class, and approval policy.
func (db *DB) DiscoverCapabilities(ctx context.Context, req CapabilityDiscoverRequest) (*CapabilityDiscoverResponse, error) {
	if req.Effect != "" {
		switch req.Effect {
		case WorkflowEffectRead, WorkflowEffectWrite, WorkflowEffectExternal:
		default:
			return nil, fmt.Errorf("cortexdb: capability_discover: invalid effect %q (want read, write, or external)", req.Effect)
		}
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

	// Expand with ontology interfaces implemented by any matched concrete type,
	// or concrete types implementing an interface, so a capability declared on
	// an interface (e.g. "Component") matches its implementors ("Service").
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

	// Gather candidate Capability nodes from the vertical graph.
	var capNodes []*graph.GraphNode
	if len(targetTypes) > 0 {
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
	} else {
		loaded, err := db.graph.ListNodes(ctx, &graph.GraphFilter{
			NodeTypes: []string{CapabilityNodeType},
		})
		if err != nil {
			return nil, fmt.Errorf("cortexdb: capability_discover: list capabilities: %w", err)
		}
		capNodes = loaded
	}

	for _, node := range capNodes {
		if node == nil || node.NodeType != CapabilityNodeType {
			continue
		}
		rec := capabilityRecordFromNode(node, req.IncludeSchemas)
		if req.Effect != "" && !strings.EqualFold(rec.Effect, req.Effect) {
			continue
		}
		if req.ExcludeApprovalRequired && rec.RequiresApproval {
			continue
		}
		resp.Capabilities = append(resp.Capabilities, rec)
	}
	sort.Slice(resp.Capabilities, func(i, j int) bool {
		return resp.Capabilities[i].Name < resp.Capabilities[j].Name
	})
	return resp, nil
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

func capabilityRecordFromNode(node *graph.GraphNode, includeSchemas bool) CapabilityRecord {
	rec := CapabilityRecord{
		NodeID: node.ID,
	}
	if name, _ := node.Properties["name"].(string); name != "" {
		rec.Name = name
	} else {
		rec.Name = strings.TrimPrefix(node.ID, CapabilityIDPrefix)
	}
	switch v := node.Properties["version"].(type) {
	case float64:
		rec.Version = int(v)
	case int:
		rec.Version = v
	case int64:
		rec.Version = int(v)
	}
	rec.Kind, _ = node.Properties["kind"].(string)
	rec.Effect, _ = node.Properties["effect"].(string)
	rec.Description, _ = node.Properties["description"].(string)
	rec.RequiresApproval, _ = node.Properties["requires_approval"].(bool)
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
