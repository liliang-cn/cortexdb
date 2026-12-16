package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
)

// TraversalOptions defines options for graph traversal
type TraversalOptions struct {
	MaxDepth  int      `json:"max_depth"`
	EdgeTypes []string `json:"edge_types,omitempty"`
	NodeTypes []string `json:"node_types,omitempty"`
	Direction string   `json:"direction"` // "out", "in", "both"
	Limit     int      `json:"limit"`
	// Relations weights and depth-caps relation types (see RelationPolicies).
	// When set, Neighbors orders its result best score first and applies
	// Limit after scoring, instead of returning breadth-first order.
	Relations RelationPolicies `json:"relations,omitempty"`
	// Admit, when set, is the part of the graph the walk may take
	// (StepFilter). Unset, the walk takes every stored edge.
	Admit StepFilter `json:"-"`
	// Count, when set, is the part of the admitted edges the support of a
	// scored neighbor counts (ScoredNeighbor.Support). The walk and the
	// scores do not depend on it. Unset, every admitted edge counts.
	Count StepFilter `json:"-"`
}

// StepFilter is the part of the graph a walk may take: given the node the
// walk stands on and the edges it read there, it returns the edges the walk
// may follow, each judged together with the node on its far end. A walk
// that has one never meets what it leaves out, so a limit, a score, a
// visited set and a count of expansions are all of the graph it admits,
// and an answer is the one the stored graph would give if it held only
// that. The graph package has no notion of who may see what; the caller
// that does (cortexdb's caller scope) writes the filter. An error stops the
// walk and is returned by it.
type StepFilter func(ctx context.Context, from string, edges []*GraphEdge) ([]*GraphEdge, error)

// admit is the filter applied, with every edge kept when there is none.
func (f StepFilter) admit(ctx context.Context, from string, edges []*GraphEdge) ([]*GraphEdge, error) {
	if f == nil || len(edges) == 0 {
		return edges, nil
	}
	return f(ctx, from, edges)
}

// PathResult represents a path in the graph
type PathResult struct {
	Nodes    []*GraphNode `json:"nodes"`
	Edges    []*GraphEdge `json:"edges"`
	Distance int          `json:"distance"`
	Weight   float64      `json:"weight"`
}

// Neighbors performs a breadth-first search to find neighboring nodes
func (g *GraphStore) Neighbors(ctx context.Context, nodeID string, opts TraversalOptions) ([]*GraphNode, error) {
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = 1
	}
	if opts.Direction == "" {
		opts.Direction = "both"
	}
	if len(opts.Relations) > 0 {
		scored, err := g.ScoredNeighbors(ctx, nodeID, opts)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(scored))
		for _, n := range scored {
			ids = append(ids, n.NodeID)
		}
		return g.loadNeighborNodes(ctx, ids, nil)
	}

	visited := make(map[string]bool)
	queue := []struct {
		nodeID string
		depth  int
	}{{nodeID, 0}}

	var neighborIDs []string
	visited[nodeID] = true

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		if current.depth >= opts.MaxDepth {
			continue
		}

		// Get edges for current node
		edges, err := g.GetEdges(ctx, current.nodeID, opts.Direction)
		if err != nil {
			return nil, fmt.Errorf("failed to get edges: %w", err)
		}
		// The type filter runs first so the step filter judges only edges
		// the walk would take.
		if opts.Admit != nil {
			edges, err = opts.Admit.admit(ctx, current.nodeID, edgesOfTypes(edges, opts.EdgeTypes))
			if err != nil {
				return nil, err
			}
		}

		for _, edge := range edges {
			// Filter by edge type if specified
			if len(opts.EdgeTypes) > 0 && !contains(opts.EdgeTypes, edge.EdgeType) {
				continue
			}

			// Determine the neighbor node ID
			var neighborID string
			if edge.FromNodeID == current.nodeID {
				neighborID = edge.ToNodeID
			} else {
				neighborID = edge.FromNodeID
			}

			// Skip if already visited
			if visited[neighborID] {
				continue
			}

			// Mark as visited
			visited[neighborID] = true

			neighborIDs = append(neighborIDs, neighborID)

			// Add to queue for further traversal
			if current.depth+1 < opts.MaxDepth {
				queue = append(queue, struct {
					nodeID string
					depth  int
				}{neighborID, current.depth + 1})
			}

			// Check limit
			if opts.Limit > 0 && len(neighborIDs) >= opts.Limit {
				return g.loadNeighborNodes(ctx, neighborIDs, opts.NodeTypes)
			}
		}
	}

	return g.loadNeighborNodes(ctx, neighborIDs, opts.NodeTypes)
}

// ScoredNeighbors is Neighbors with scores: every node reachable under
// opts.Relations, best first (see WeightedNeighbors), filtered by NodeTypes
// and then cut to Limit — so a limit keeps the best, not the first found.
func (g *GraphStore) ScoredNeighbors(ctx context.Context, nodeID string, opts TraversalOptions) ([]ScoredNeighbor, error) {
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = 1
	}
	scored, err := g.weightedNeighbors(ctx, nodeID, opts.MaxDepth, opts.Direction, opts.EdgeTypes, opts.Relations, opts.Admit, opts.Count)
	if err != nil {
		return nil, fmt.Errorf("failed to get edges: %w", err)
	}
	if len(opts.NodeTypes) > 0 {
		ids := make([]string, 0, len(scored))
		for _, n := range scored {
			ids = append(ids, n.NodeID)
		}
		nodes, err := g.loadNeighborNodes(ctx, ids, opts.NodeTypes)
		if err != nil {
			return nil, err
		}
		keep := make(map[string]bool, len(nodes))
		for _, n := range nodes {
			keep[n.ID] = true
		}
		filtered := scored[:0]
		for _, n := range scored {
			if keep[n.NodeID] {
				filtered = append(filtered, n)
			}
		}
		scored = filtered
	}
	if opts.Limit > 0 && len(scored) > opts.Limit {
		scored = scored[:opts.Limit]
	}
	return scored, nil
}

// DefaultMaxShortestPathDepth bounds ShortestPath / ShortestPathAdmitting so
// disconnected or distant endpoints on large graphs cannot trigger an unbounded
// whole-graph BFS.
const DefaultMaxShortestPathDepth = 16

// ShortestPath finds the shortest path between two nodes using BFS, bounded by
// DefaultMaxShortestPathDepth hops.
func (g *GraphStore) ShortestPath(ctx context.Context, fromID, toID string) (*PathResult, error) {
	return g.ShortestPathAdmitting(ctx, fromID, toID, nil)
}

// ShortestPathAdmitting is ShortestPath over the part of the graph admit
// lets the walk take: the shortest path that part holds within
// DefaultMaxShortestPathDepth hops, or none. With a nil admit it is ShortestPath.
func (g *GraphStore) ShortestPathAdmitting(ctx context.Context, fromID, toID string, admit StepFilter) (*PathResult, error) {
	return g.ShortestPathAdmittingWithMaxDepth(ctx, fromID, toID, admit, DefaultMaxShortestPathDepth)
}

// ShortestPathAdmittingWithMaxDepth runs BFS from fromID to toID over edges
// permitted by admit, expanding at most maxDepth hops (maxDepth <= 0 uses
// DefaultMaxShortestPathDepth).
func (g *GraphStore) ShortestPathAdmittingWithMaxDepth(ctx context.Context, fromID, toID string, admit StepFilter, maxDepth int) (*PathResult, error) {
	if maxDepth <= 0 {
		maxDepth = DefaultMaxShortestPathDepth
	}
	if fromID == toID {
		node, err := g.GetNode(ctx, fromID)
		if err != nil {
			return nil, err
		}
		return &PathResult{
			Nodes:    []*GraphNode{node},
			Edges:    []*GraphEdge{},
			Distance: 0,
			Weight:   0,
		}, nil
	}

	type queueItem struct {
		nodeID   string
		path     []string
		edges    []string
		distance int
		weight   float64
	}

	seen := map[string]bool{fromID: true}
	queue := []queueItem{{
		nodeID:   fromID,
		path:     []string{fromID},
		edges:    []string{},
		distance: 0,
		weight:   0,
	}}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		if current.nodeID == toID {
			// Found the target, reconstruct the path
			result := &PathResult{
				Nodes:    make([]*GraphNode, 0, len(current.path)),
				Edges:    make([]*GraphEdge, 0, len(current.edges)),
				Distance: current.distance,
				Weight:   current.weight,
			}

			// Get all nodes in the path
			nodesByID, err := g.getNodesByIDs(ctx, current.path)
			if err != nil {
				return nil, err
			}
			for _, nodeID := range current.path {
				node, ok := nodesByID[nodeID]
				if !ok {
					return nil, fmt.Errorf("node not found: %s", nodeID)
				}
				result.Nodes = append(result.Nodes, node)
			}

			// Get all edges in the path
			for _, edgeID := range current.edges {
				edge, err := g.getEdgeByID(ctx, edgeID)
				if err != nil {
					return nil, err
				}
				result.Edges = append(result.Edges, edge)
			}

			return result, nil
		}

		if current.distance >= maxDepth {
			continue
		}

		// Get edges from current node
		edges, err := g.GetEdges(ctx, current.nodeID, "out")
		if err != nil {
			return nil, err
		}
		if edges, err = admit.admit(ctx, current.nodeID, edges); err != nil {
			return nil, err
		}

		for _, edge := range edges {
			if !seen[edge.ToNodeID] {
				seen[edge.ToNodeID] = true
				newPath := append([]string{}, current.path...)
				newPath = append(newPath, edge.ToNodeID)

				newEdges := append([]string{}, current.edges...)
				newEdges = append(newEdges, edge.ID)

				queue = append(queue, queueItem{
					nodeID:   edge.ToNodeID,
					path:     newPath,
					edges:    newEdges,
					distance: current.distance + 1,
					weight:   current.weight + edge.Weight,
				})
			}
		}
	}

	return nil, fmt.Errorf("no path found from %s to %s", fromID, toID)
}

// edgesOfTypes is the edges of the given types, all of them when none is
// named.
func edgesOfTypes(edges []*GraphEdge, types []string) []*GraphEdge {
	if len(types) == 0 {
		return edges
	}
	out := make([]*GraphEdge, 0, len(edges))
	for _, edge := range edges {
		if contains(types, edge.EdgeType) {
			out = append(out, edge)
		}
	}
	return out
}

// Subgraph extracts a subgraph containing specified nodes and their connections
func (g *GraphStore) Subgraph(ctx context.Context, nodeIDs []string) (*GraphResult, error) {
	nodeSet := make(map[string]bool)
	for _, id := range nodeIDs {
		nodeSet[id] = true
	}

	nodes := make([]*GraphNode, 0, len(nodeIDs))
	edges := make([]*GraphEdge, 0)

	// Get all nodes
	for _, nodeID := range nodeIDs {
		node, err := g.GetNode(ctx, nodeID)
		if err != nil {
			continue // Skip if node not found
		}
		nodes = append(nodes, node)
	}

	// Get edges between nodes in the subgraph
	for _, nodeID := range nodeIDs {
		nodeEdges, err := g.GetEdges(ctx, nodeID, "out")
		if err != nil {
			continue
		}

		for _, edge := range nodeEdges {
			// Only include edges where both nodes are in the subgraph
			if nodeSet[edge.ToNodeID] {
				edges = append(edges, edge)
			}
		}
	}

	return &GraphResult{
		Nodes: nodes,
		Edges: edges,
	}, nil
}

// GraphResult represents a subgraph or query result
type GraphResult struct {
	Nodes []*GraphNode `json:"nodes"`
	Edges []*GraphEdge `json:"edges"`
}

// Connected checks if two nodes are connected within a given depth
func (g *GraphStore) Connected(ctx context.Context, nodeID1, nodeID2 string, maxDepth int) (bool, error) {
	if nodeID1 == nodeID2 {
		return true, nil
	}

	if maxDepth <= 0 {
		maxDepth = 6 // Default to 6 degrees of separation
	}

	visited := make(map[string]bool)
	queue := []struct {
		nodeID string
		depth  int
	}{{nodeID1, 0}}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		if current.nodeID == nodeID2 {
			return true, nil
		}

		if current.depth >= maxDepth {
			continue
		}

		if visited[current.nodeID] {
			continue
		}
		visited[current.nodeID] = true

		edges, err := g.GetEdges(ctx, current.nodeID, "both")
		if err != nil {
			return false, err
		}

		for _, edge := range edges {
			var nextNodeID string
			if edge.FromNodeID == current.nodeID {
				nextNodeID = edge.ToNodeID
			} else {
				nextNodeID = edge.FromNodeID
			}

			if !visited[nextNodeID] {
				queue = append(queue, struct {
					nodeID string
					depth  int
				}{nextNodeID, current.depth + 1})
			}
		}
	}

	return false, nil
}

// getEdgeByID retrieves an edge by its ID
func (g *GraphStore) getEdgeByID(ctx context.Context, edgeID string) (*GraphEdge, error) {
	src, srcArgs := g.edgeSource(ctx)
	query := `
	SELECT id, from_node_id, to_node_id, edge_type, weight, properties, vector, created_at` + temporalSelect + `
	FROM ` + src + ` AS e
	WHERE id = ?
	`

	var edge GraphEdge
	var propertiesJSON sql.NullString
	var vectorBytes []byte
	var tt temporalScan

	err := g.queryRow(ctx, query, append(srcArgs, edgeID)...).Scan(
		&edge.ID,
		&edge.FromNodeID,
		&edge.ToNodeID,
		&edge.EdgeType,
		&edge.Weight,
		&propertiesJSON,
		&vectorBytes,
		&edge.CreatedAt,
		&tt.validFrom, &tt.validTo, &tt.recordedAt, &tt.retractedAt,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("edge not found: %s", edgeID)
	}
	if err != nil {
		return nil, err
	}

	// Decode properties
	if propertiesJSON.Valid && propertiesJSON.String != "" {
		err = json.Unmarshal([]byte(propertiesJSON.String), &edge.Properties)
		if err != nil {
			return nil, fmt.Errorf("failed to decode properties: %w", err)
		}
	}

	// Decode vector if present
	if len(vectorBytes) > 0 {
		edge.Vector, err = encoding.DecodeVector(vectorBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to decode vector: %w", err)
		}
	}
	tt.applyEdge(&edge)

	return &edge, nil
}

// contains checks if a string slice contains a value
func contains(slice []string, value string) bool {
	for _, v := range slice {
		if v == value {
			return true
		}
	}
	return false
}

func (g *GraphStore) loadNeighborNodes(ctx context.Context, nodeIDs []string, nodeTypes []string) ([]*GraphNode, error) {
	nodesByID, err := g.getNodesByIDs(ctx, nodeIDs)
	if err != nil {
		return nil, err
	}

	neighbors := make([]*GraphNode, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		node, ok := nodesByID[nodeID]
		if !ok {
			continue
		}
		if len(nodeTypes) > 0 && !contains(nodeTypes, node.NodeType) {
			continue
		}
		neighbors = append(neighbors, node)
	}

	return neighbors, nil
}
