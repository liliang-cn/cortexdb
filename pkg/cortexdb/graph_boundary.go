package cortexdb

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// GraphBoundary constrains a graph traversal to a contextual domain or time
// window so a walk cannot accidentally cross hubs, environments, tenants,
// noisy edge types, or unrelated time periods.
type GraphBoundary struct {
	// StopNodeTypes admits nodes of these types as endpoints of a step but
	// prevents traversing further through them (hub-crossing guard, e.g.
	// Environment, Tenant, Project). Seed nodes are never stopped.
	StopNodeTypes []string `json:"stop_node_types,omitempty"`
	// ExcludeNodeTypes forbids entering non-seed nodes of these types.
	ExcludeNodeTypes []string `json:"exclude_node_types,omitempty"`
	// ExcludeEdgeTypes forbids traversing or returning edges of these types
	// (e.g. "co_occurs").
	ExcludeEdgeTypes []string `json:"exclude_edge_types,omitempty"`
	// PropertyEquals constrains candidate node properties (e.g. {"env":"prod"}).
	// Any candidate node carrying a listed key must match its value. When
	// RequireProperties is true, candidate nodes missing a listed key are also
	// excluded. Under a caller scope the nodes are judged as they are served
	// (scopedNode), as are the node types above.
	PropertyEquals    map[string]string `json:"property_equals,omitempty"`
	RequireProperties bool              `json:"require_properties,omitempty"`
	// Since and Until bound edges (by property "since", "timestamp",
	// "valid_from", or "occurred_at", falling back to CreatedAt) to an
	// inclusive time window (RFC 3339 or YYYY-MM-DD).
	Since string `json:"since,omitempty"`
	Until string `json:"until,omitempty"`
}

func (b *GraphBoundary) isEmpty() bool {
	if b == nil {
		return true
	}
	return len(b.StopNodeTypes) == 0 &&
		len(b.ExcludeNodeTypes) == 0 &&
		len(b.ExcludeEdgeTypes) == 0 &&
		len(b.PropertyEquals) == 0 &&
		!b.RequireProperties &&
		strings.TrimSpace(b.Since) == "" &&
		strings.TrimSpace(b.Until) == ""
}

type compiledGraphBoundary struct {
	seeds             map[string]struct{}
	stopNodeTypes     map[string]struct{}
	excludeNodeTypes  map[string]struct{}
	excludeEdgeTypes  map[string]struct{}
	propertyEquals    map[string]string
	requireProperties bool
	since             *time.Time
	until             *time.Time
	// serve is the node as the caller is served it (scopedNode), which the
	// node types and properties are matched against; nil, the stored node.
	// Under a knowledge rule the stored type and properties are the last
	// writer's, whichever collection that was.
	serve func(*graph.GraphNode) *graph.GraphNode
}

func compileGraphBoundary(ctx context.Context, db *DB, b *GraphBoundary, seeds []string) (*compiledGraphBoundary, error) {
	if b.isEmpty() {
		return nil, nil
	}
	stopTypes, err := db.expandOntologyTypeFilter(ctx, b.StopNodeTypes)
	if err != nil {
		return nil, fmt.Errorf("expand boundary stop_node_types: %w", err)
	}
	excludeTypes, err := db.expandOntologyTypeFilter(ctx, b.ExcludeNodeTypes)
	if err != nil {
		return nil, fmt.Errorf("expand boundary exclude_node_types: %w", err)
	}
	var sincePtr, untilPtr *time.Time
	if s := strings.TrimSpace(b.Since); s != "" {
		ts, err := parseBoundaryTime(s, false)
		if err != nil {
			return nil, fmt.Errorf("invalid boundary.since %q: %w", b.Since, err)
		}
		sincePtr = &ts
	}
	if u := strings.TrimSpace(b.Until); u != "" {
		ts, err := parseBoundaryTime(u, true)
		if err != nil {
			return nil, fmt.Errorf("invalid boundary.until %q: %w", b.Until, err)
		}
		untilPtr = &ts
	}
	if sincePtr != nil && untilPtr != nil && sincePtr.After(*untilPtr) {
		return nil, fmt.Errorf("boundary.since (%s) must not be after boundary.until (%s)", b.Since, b.Until)
	}

	c := &compiledGraphBoundary{
		seeds:             make(map[string]struct{}, len(seeds)),
		stopNodeTypes:     toLowerSet(stopTypes),
		excludeNodeTypes:  toLowerSet(excludeTypes),
		excludeEdgeTypes:  toLowerSet(b.ExcludeEdgeTypes),
		propertyEquals:    b.PropertyEquals,
		requireProperties: b.RequireProperties,
		since:             sincePtr,
		until:             untilPtr,
		serve:             db.servedNodeOf(ctx),
	}
	for _, s := range seeds {
		if s != "" {
			c.seeds[s] = struct{}{}
		}
	}
	return c, nil
}

func parseBoundaryTime(raw string, endOfDay bool) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		t = t.UTC()
		if endOfDay {
			return t.Add(24*time.Hour - time.Nanosecond), nil
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("expected RFC 3339 or YYYY-MM-DD")
}

func toLowerSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		v = strings.ToLower(strings.TrimSpace(v))
		if v != "" {
			out[v] = struct{}{}
		}
	}
	return out
}

func (c *compiledGraphBoundary) wrap(db *DB, base graph.StepFilter) graph.StepFilter {
	if c == nil {
		return base
	}
	nodesByID := map[string]*graph.GraphNode{}
	loadNodes := func(ctx context.Context, ids []string) error {
		var missing []string
		for _, id := range ids {
			if _, ok := nodesByID[id]; !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		missing = slices.Compact(slices.Sorted(slices.Values(missing)))
		loaded, err := db.graph.GetNodesBatch(ctx, missing)
		if err != nil {
			return fmt.Errorf("read boundary nodes: %w", err)
		}
		for _, id := range missing {
			nodesByID[id] = nil
		}
		for _, n := range loaded {
			if n != nil {
				nodesByID[n.ID] = n
			}
		}
		return nil
	}

	return func(ctx context.Context, from string, edges []*graph.GraphEdge) ([]*graph.GraphEdge, error) {
		var err error
		if base != nil {
			edges, err = base(ctx, from, edges)
			if err != nil {
				return nil, err
			}
		}
		if len(edges) == 0 {
			return nil, nil
		}
		// Hub-crossing guard: if standing on a non-seed node whose type is in
		// stop_node_types, do not traverse any further out of it.
		if len(c.stopNodeTypes) > 0 {
			if _, isSeed := c.seeds[from]; !isSeed {
				if err := loadNodes(ctx, []string{from}); err != nil {
					return nil, err
				}
				if curr := c.served(nodesByID[from]); curr != nil {
					if _, stopped := c.stopNodeTypes[strings.ToLower(strings.TrimSpace(curr.NodeType))]; stopped {
						return nil, nil
					}
				}
			}
		}

		// Edge-level filters (exclude_edge_types, since/until).
		edgeFiltered := make([]*graph.GraphEdge, 0, len(edges))
		for _, edge := range edges {
			if c.allowsEdge(edge) {
				edgeFiltered = append(edgeFiltered, edge)
			}
		}
		if len(edgeFiltered) == 0 {
			return nil, nil
		}

		// Target node filters (exclude_node_types, property_equals).
		if len(c.excludeNodeTypes) == 0 && len(c.propertyEquals) == 0 {
			return edgeFiltered, nil
		}
		targetIDs := make([]string, 0, len(edgeFiltered))
		for _, edge := range edgeFiltered {
			targetIDs = append(targetIDs, farEnd(edge, from))
		}
		if err := loadNodes(ctx, targetIDs); err != nil {
			return nil, err
		}
		kept := make([]*graph.GraphEdge, 0, len(edgeFiltered))
		for _, edge := range edgeFiltered {
			target := c.served(nodesByID[farEnd(edge, from)])
			if target == nil {
				continue
			}
			if !c.allowsTargetNode(target) {
				continue
			}
			kept = append(kept, edge)
		}
		return kept, nil
	}
}

// served is node as the boundary judges it: as the caller is served it,
// nil when it is not served or not stored.
func (c *compiledGraphBoundary) served(node *graph.GraphNode) *graph.GraphNode {
	if node == nil || c.serve == nil {
		return node
	}
	return c.serve(node)
}

func (c *compiledGraphBoundary) allowsEdge(edge *graph.GraphEdge) bool {
	if c == nil || edge == nil {
		return true
	}
	if len(c.excludeEdgeTypes) > 0 {
		if _, blocked := c.excludeEdgeTypes[strings.ToLower(strings.TrimSpace(edge.EdgeType))]; blocked {
			return false
		}
	}
	if c.since != nil || c.until != nil {
		if ts, ok := edgeBoundaryTime(edge); ok {
			if c.since != nil && ts.Before(*c.since) {
				return false
			}
			if c.until != nil && ts.After(*c.until) {
				return false
			}
		}
	}
	return true
}

func (c *compiledGraphBoundary) allowsTargetNode(node *graph.GraphNode) bool {
	if c == nil || node == nil {
		return true
	}
	if len(c.excludeNodeTypes) > 0 {
		if _, blocked := c.excludeNodeTypes[strings.ToLower(strings.TrimSpace(node.NodeType))]; blocked {
			return false
		}
	}
	if len(c.propertyEquals) > 0 {
		for k, want := range c.propertyEquals {
			val, ok := node.Properties[k]
			if !ok {
				if c.requireProperties {
					return false
				}
				continue
			}
			if fmt.Sprint(val) != want {
				return false
			}
		}
	}
	return true
}

func (c *compiledGraphBoundary) filterSubgraphEdges(edges []*graph.GraphEdge) []*graph.GraphEdge {
	if c == nil || (len(c.excludeEdgeTypes) == 0 && c.since == nil && c.until == nil) {
		return edges
	}
	out := make([]*graph.GraphEdge, 0, len(edges))
	for _, edge := range edges {
		if c.allowsEdge(edge) {
			out = append(out, edge)
		}
	}
	return out
}

func edgeBoundaryTime(edge *graph.GraphEdge) (time.Time, bool) {
	if edge == nil {
		return time.Time{}, false
	}
	for _, key := range []string{"since", "timestamp", "valid_from", "occurred_at"} {
		if raw, ok := edge.Properties[key].(string); ok && strings.TrimSpace(raw) != "" {
			if ts, err := parseBoundaryTime(strings.TrimSpace(raw), false); err == nil {
				return ts, true
			}
		}
	}
	if !edge.CreatedAt.IsZero() {
		return edge.CreatedAt.UTC(), true
	}
	return time.Time{}, false
}

func toolGraphBoundarySchema() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "Contextual boundary constraints preventing traversal across hubs, environments, noisy edges, or unrelated time periods.",
		"properties": map[string]any{
			"stop_node_types":    toolStringArraySchema("Node types that may be reached as endpoints but will not be expanded through (hub-crossing guard, e.g. Environment, Tenant)."),
			"exclude_node_types": toolStringArraySchema("Node types forbidden from entering during traversal."),
			"exclude_edge_types": toolStringArraySchema("Edge types forbidden from traversing or returning (e.g. co_occurs)."),
			"property_equals": map[string]any{
				"type":                 "object",
				"description":          "Required property key-value matches for traversed nodes (e.g. {\"env\":\"prod\"}). Nodes carrying a listed key must match its value. Under a caller scope a node is matched as it is served: an entity the scope reduces carries its name alone.",
				"additionalProperties": map[string]any{"type": "string"},
			},
			"require_properties": toolBooleanSchema("When true, traversed nodes missing a key in property_equals are also excluded."),
			"since":              toolStringSchema("Inclusive lower time bound (RFC 3339 or YYYY-MM-DD) for edge timestamps (since/timestamp/valid_from/occurred_at or created_at)."),
			"until":              toolStringSchema("Inclusive upper time bound (RFC 3339 or YYYY-MM-DD) for edge timestamps."),
		},
	}
}
