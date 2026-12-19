package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"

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
	// TypeOf, when set, is the type NodeTypes filters a node on, for a
	// caller that serves a node with another type than the stored one.
	// Unset, the stored type.
	TypeOf func(*GraphNode) string `json:"-"`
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
		return g.loadNeighborNodes(ctx, ids, nil, nil)
	}
	if opts.Admit == nil && !ReadOptionsFrom(ctx).IsAsOf() {
		return g.neighborsFast(ctx, nodeID, opts)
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
				return g.loadNeighborNodes(ctx, neighborIDs, opts.NodeTypes, opts.TypeOf)
			}
		}
	}

	return g.loadNeighborNodes(ctx, neighborIDs, opts.NodeTypes, opts.TypeOf)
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
		nodes, err := g.loadNeighborNodes(ctx, ids, opts.NodeTypes, opts.TypeOf)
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

	if admit == nil && !ReadOptionsFrom(ctx).IsAsOf() {
		return g.shortestPathFast(ctx, fromID, toID, maxDepth)
	}

	type parentEntry struct {
		prevNode string
		edge     *GraphEdge
		distance int
		weight   float64
	}

	parents := map[string]parentEntry{
		fromID: {distance: 0, weight: 0},
	}
	queue := []string{fromID}

	for len(queue) > 0 {
		currentID := queue[0]
		queue = queue[1:]
		current := parents[currentID]

		if current.distance >= maxDepth {
			continue
		}

		// Get edges from current node
		edges, err := g.GetEdges(ctx, currentID, "out")
		if err != nil {
			return nil, err
		}
		if edges, err = admit.admit(ctx, currentID, edges); err != nil {
			return nil, err
		}

		for _, edge := range edges {
			if _, ok := parents[edge.ToNodeID]; ok {
				continue
			}
			next := parentEntry{
				prevNode: currentID,
				edge:     edge,
				distance: current.distance + 1,
				weight:   current.weight + edge.Weight,
			}
			parents[edge.ToNodeID] = next

			if edge.ToNodeID == toID {
				nodeIDs := make([]string, next.distance+1)
				pathEdges := make([]*GraphEdge, next.distance)
				cur := toID
				for i := next.distance; i > 0; i-- {
					p := parents[cur]
					nodeIDs[i] = cur
					pathEdges[i-1] = p.edge
					cur = p.prevNode
				}
				nodeIDs[0] = fromID

				nodesByID, err := g.getNodesByIDs(ctx, nodeIDs)
				if err != nil {
					return nil, err
				}
				result := &PathResult{
					Nodes:    make([]*GraphNode, 0, len(nodeIDs)),
					Edges:    pathEdges,
					Distance: next.distance,
					Weight:   next.weight,
				}
				for _, nid := range nodeIDs {
					node, ok := nodesByID[nid]
					if !ok {
						return nil, fmt.Errorf("node not found: %s", nid)
					}
					result.Nodes = append(result.Nodes, node)
				}
				return result, nil
			}

			if next.distance < maxDepth {
				queue = append(queue, edge.ToNodeID)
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
	if len(nodeIDs) == 0 {
		return &GraphResult{
			Nodes: []*GraphNode{},
			Edges: []*GraphEdge{},
		}, nil
	}

	nodesByID, err := g.getNodesByIDs(ctx, nodeIDs)
	if err != nil {
		return nil, err
	}
	nodes := make([]*GraphNode, 0, len(nodesByID))
	for _, nodeID := range nodeIDs {
		if node, ok := nodesByID[nodeID]; ok {
			nodes = append(nodes, node)
		}
	}

	edges, err := g.SubgraphEdges(ctx, nodeIDs)
	if err != nil {
		return nil, err
	}

	return &GraphResult{
		Nodes: nodes,
		Edges: edges,
	}, nil
}

// SubgraphEdges retrieves all full edges whose endpoints are both in nodeIDs
// using batched covering-index lookups instead of per-node GetEdges queries.
func (g *GraphStore) SubgraphEdges(ctx context.Context, nodeIDs []string) ([]*GraphEdge, error) {
	if len(nodeIDs) == 0 {
		return []*GraphEdge{}, nil
	}
	nodeSet := make(map[string]bool, len(nodeIDs))
	unique := make([]string, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		if !nodeSet[id] {
			nodeSet[id] = true
			unique = append(unique, id)
		}
	}

	if !ReadOptionsFrom(ctx).IsAsOf() {
		var edgeIDs []string
		for _, chunk := range idChunks(unique) {
			holes, args := placeholderList(chunk)
			rows, err := g.query(ctx, `SELECT id, to_node_id FROM graph_edges WHERE from_node_id IN (`+holes+`)`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id, toID string
				if err := rows.Scan(&id, &toID); err != nil {
					_ = rows.Close()
					return nil, err
				}
				if nodeSet[toID] {
					edgeIDs = append(edgeIDs, id)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			_ = rows.Close()
		}
		if len(edgeIDs) == 0 {
			return []*GraphEdge{}, nil
		}
		return g.GetEdgesBatch(ctx, edgeIDs)
	}

	edges := make([]*GraphEdge, 0)
	for _, nodeID := range unique {
		nodeEdges, err := g.GetEdges(ctx, nodeID, "out")
		if err != nil {
			return nil, err
		}
		for _, edge := range nodeEdges {
			if nodeSet[edge.ToNodeID] {
				edges = append(edges, edge)
			}
		}
	}
	return edges, nil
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

	if !ReadOptionsFrom(ctx).IsAsOf() {
		return g.connectedFast(ctx, nodeID1, nodeID2, maxDepth)
	}

	visited := map[string]bool{nodeID1: true}
	queue := []struct {
		nodeID string
		depth  int
	}{{nodeID1, 0}}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		if current.depth >= maxDepth {
			continue
		}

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

			if nextNodeID == nodeID2 {
				return true, nil
			}
			if !visited[nextNodeID] {
				visited[nextNodeID] = true
				if current.depth+1 < maxDepth {
					queue = append(queue, struct {
						nodeID string
						depth  int
					}{nextNodeID, current.depth + 1})
				}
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

// loadNeighborNodes reads the nodes of nodeIDs, in that order, and keeps
// those whose type is one of nodeTypes (all when none is named): the type
// typeOf gives, or the stored one when typeOf is nil.
func (g *GraphStore) loadNeighborNodes(ctx context.Context, nodeIDs []string, nodeTypes []string, typeOf func(*GraphNode) string) ([]*GraphNode, error) {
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
		nodeType := node.NodeType
		if typeOf != nil {
			nodeType = typeOf(node)
		}
		if len(nodeTypes) > 0 && !contains(nodeTypes, nodeType) {
			continue
		}
		neighbors = append(neighbors, node)
	}

	return neighbors, nil
}

// walkEdge holds the five topology columns covered by idx_edges_walk_from and
// idx_edges_walk_to so live traversals never touch full edge rows.
type walkEdge struct {
	id         string
	fromNodeID string
	toNodeID   string
	edgeType   string
	weight     float64
}

func sortEdgesByID(edges []*GraphEdge) {
	sort.Slice(edges, func(i, j int) bool { return edges[i].ID < edges[j].ID })
}

// fetchWalkEdgesByNode loads incident topology edges for a frontier in bounded
// IN(...) batches against idx_edges_walk_from and idx_edges_walk_to, ordered
// by edge ID per node to match GetEdges.
func (g *GraphStore) fetchWalkEdgesByNode(ctx context.Context, nodeIDs []string, direction string) (map[string][]walkEdge, error) {
	switch direction {
	case "out", "in", "both", "":
	default:
		return nil, fmt.Errorf("invalid direction: %s (use 'in', 'out', or 'both')", direction)
	}
	byNode := make(map[string][]walkEdge, len(nodeIDs))
	if len(nodeIDs) == 0 {
		return byNode, nil
	}

	wantOut := direction == "out" || direction == "both" || direction == ""
	wantIn := direction == "in" || direction == "both" || direction == ""
	wantBoth := wantOut && wantIn

	scan := func(q string, args []any, keyFrom bool) error {
		rows, err := g.query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				id, from, to string
				edgeType     sql.NullString
				weight       sql.NullFloat64
			)
			if err := rows.Scan(&id, &from, &to, &edgeType, &weight); err != nil {
				return err
			}
			if !keyFrom && wantBoth && from == to {
				// Self-loop already recorded on the outgoing scan.
				continue
			}
			w := 1.0
			if weight.Valid {
				w = weight.Float64
			}
			we := walkEdge{
				id:         id,
				fromNodeID: from,
				toNodeID:   to,
				edgeType:   edgeType.String,
				weight:     w,
			}
			if keyFrom {
				byNode[from] = append(byNode[from], we)
			} else {
				byNode[to] = append(byNode[to], we)
			}
		}
		return rows.Err()
	}

	for _, chunk := range idChunks(nodeIDs) {
		holes, args := placeholderList(chunk)
		if wantOut {
			if err := scan(`SELECT id, from_node_id, to_node_id, edge_type, weight FROM graph_edges WHERE from_node_id IN (`+holes+`)`, args, true); err != nil {
				return nil, err
			}
		}
		if wantIn {
			if err := scan(`SELECT id, from_node_id, to_node_id, edge_type, weight FROM graph_edges WHERE to_node_id IN (`+holes+`)`, args, false); err != nil {
				return nil, err
			}
		}
	}

	for id, es := range byNode {
		if len(es) > 1 {
			sort.Slice(es, func(i, j int) bool { return es[i].id < es[j].id })
			byNode[id] = es
		}
	}
	return byNode, nil
}

func (g *GraphStore) neighborsFast(ctx context.Context, nodeID string, opts TraversalOptions) ([]*GraphNode, error) {
	visited := map[string]bool{nodeID: true}
	frontier := []string{nodeID}
	var neighborIDs []string

	for depth := 0; depth < opts.MaxDepth && len(frontier) > 0; depth++ {
		byNode, err := g.fetchWalkEdgesByNode(ctx, frontier, opts.Direction)
		if err != nil {
			return nil, fmt.Errorf("failed to get edges: %w", err)
		}
		var nextFrontier []string
		for _, u := range frontier {
			for _, edge := range byNode[u] {
				if len(opts.EdgeTypes) > 0 && !contains(opts.EdgeTypes, edge.edgeType) {
					continue
				}
				neighborID := edge.toNodeID
				if neighborID == u {
					neighborID = edge.fromNodeID
				}
				if visited[neighborID] {
					continue
				}
				visited[neighborID] = true
				neighborIDs = append(neighborIDs, neighborID)
				if depth+1 < opts.MaxDepth {
					nextFrontier = append(nextFrontier, neighborID)
				}
				if opts.Limit > 0 && len(neighborIDs) >= opts.Limit {
					return g.loadNeighborNodes(ctx, neighborIDs, opts.NodeTypes, opts.TypeOf)
				}
			}
		}
		frontier = nextFrontier
	}
	return g.loadNeighborNodes(ctx, neighborIDs, opts.NodeTypes, opts.TypeOf)
}

func (g *GraphStore) shortestPathFast(ctx context.Context, fromID, toID string, maxDepth int) (*PathResult, error) {
	type parentLink struct {
		prevNode string
		edgeID   string
		distance int
		weight   float64
	}
	parents := map[string]parentLink{
		fromID: {distance: 0, weight: 0},
	}
	frontier := []string{fromID}

	for depth := 0; depth < maxDepth && len(frontier) > 0; depth++ {
		byNode, err := g.fetchWalkEdgesByNode(ctx, frontier, "out")
		if err != nil {
			return nil, err
		}
		var nextFrontier []string
		for _, u := range frontier {
			uLink := parents[u]
			for _, edge := range byNode[u] {
				if _, seen := parents[edge.toNodeID]; seen {
					continue
				}
				next := parentLink{
					prevNode: u,
					edgeID:   edge.id,
					distance: uLink.distance + 1,
					weight:   uLink.weight + edge.weight,
				}
				parents[edge.toNodeID] = next

				if edge.toNodeID == toID {
					nodeIDs := make([]string, next.distance+1)
					edgeIDs := make([]string, next.distance)
					cur := toID
					for i := next.distance; i > 0; i-- {
						p := parents[cur]
						nodeIDs[i] = cur
						edgeIDs[i-1] = p.edgeID
						cur = p.prevNode
					}
					nodeIDs[0] = fromID

					nodesByID, err := g.getNodesByIDs(ctx, nodeIDs)
					if err != nil {
						return nil, err
					}
					edgesBatch, err := g.GetEdgesBatch(ctx, edgeIDs)
					if err != nil {
						return nil, err
					}
					edgesByID := make(map[string]*GraphEdge, len(edgesBatch))
					for _, e := range edgesBatch {
						edgesByID[e.ID] = e
					}

					result := &PathResult{
						Nodes:    make([]*GraphNode, 0, len(nodeIDs)),
						Edges:    make([]*GraphEdge, 0, len(edgeIDs)),
						Distance: next.distance,
						Weight:   next.weight,
					}
					for _, nid := range nodeIDs {
						node, ok := nodesByID[nid]
						if !ok {
							return nil, fmt.Errorf("node not found: %s", nid)
						}
						result.Nodes = append(result.Nodes, node)
					}
					for _, eid := range edgeIDs {
						e, ok := edgesByID[eid]
						if !ok {
							return nil, fmt.Errorf("edge not found: %s", eid)
						}
						result.Edges = append(result.Edges, e)
					}
					return result, nil
				}

				if depth+1 < maxDepth {
					nextFrontier = append(nextFrontier, edge.toNodeID)
				}
			}
		}
		frontier = nextFrontier
	}
	return nil, fmt.Errorf("no path found from %s to %s", fromID, toID)
}

func (g *GraphStore) connectedFast(ctx context.Context, nodeID1, nodeID2 string, maxDepth int) (bool, error) {
	visited := map[string]bool{nodeID1: true}
	frontier := []string{nodeID1}

	for depth := 0; depth < maxDepth && len(frontier) > 0; depth++ {
		byNode, err := g.fetchWalkEdgesByNode(ctx, frontier, "both")
		if err != nil {
			return false, err
		}
		var nextFrontier []string
		for _, u := range frontier {
			for _, edge := range byNode[u] {
				next := edge.toNodeID
				if next == u {
					next = edge.fromNodeID
				}
				if next == nodeID2 {
					return true, nil
				}
				if !visited[next] {
					visited[next] = true
					if depth+1 < maxDepth {
						nextFrontier = append(nextFrontier, next)
					}
				}
			}
		}
		frontier = nextFrontier
	}
	return false, nil
}
