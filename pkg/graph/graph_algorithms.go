package graph

import (
	"context"
	"fmt"
	"math"
	"sort"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
)

// PageRankResult represents the PageRank score for a node
type PageRankResult struct {
	NodeID string  `json:"node_id"`
	Score  float64 `json:"score"`
}

// PageRank calculates PageRank scores for all nodes in the graph
// Optimized to load only topology (IDs and Edges) instead of full node objects.
func (g *GraphStore) PageRank(ctx context.Context, iterations int, dampingFactor float64) ([]PageRankResult, error) {
	if iterations <= 0 {
		iterations = 100
	}
	if dampingFactor <= 0 || dampingFactor > 1 {
		dampingFactor = 0.85
	}

	// 1. Load Topology (IDs)
	rows, err := g.query(ctx, "SELECT id FROM graph_nodes")
	if err != nil {
		return nil, fmt.Errorf("query nodes: %w", err)
	}

	var nodes []string
	nodeToIndex := make(map[string]int)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		nodeToIndex[id] = len(nodes)
		nodes = append(nodes, id)
	}
	rows.Close()

	if len(nodes) == 0 {
		return []PageRankResult{}, nil
	}

	// 2. Load Topology (Edges)
	edgeRows, err := g.query(ctx, "SELECT from_node_id, to_node_id FROM graph_edges")
	if err != nil {
		return nil, fmt.Errorf("query edges: %w", err)
	}

	outDegree := make([]int, len(nodes))
	inLinks := make([][]int, len(nodes))

	for edgeRows.Next() {
		var from, to string
		if err := edgeRows.Scan(&from, &to); err != nil {
			edgeRows.Close()
			return nil, err
		}

		u, ok1 := nodeToIndex[from]
		v, ok2 := nodeToIndex[to]
		if ok1 && ok2 {
			outDegree[u]++
			inLinks[v] = append(inLinks[v], u)
		}
	}
	edgeRows.Close()

	// 3. Compute PageRank
	nodeCount := float64(len(nodes))
	scores := make([]float64, len(nodes))
	newScores := make([]float64, len(nodes))
	initialScore := 1.0 / nodeCount

	for i := range scores {
		scores[i] = initialScore
	}

	for iter := 0; iter < iterations; iter++ {
		maxDiff := 0.0
		danglingMass := 0.0
		for i, degree := range outDegree {
			if degree == 0 {
				danglingMass += scores[i]
			}
		}

		for i := 0; i < len(nodes); i++ {
			rank := (1.0 - dampingFactor + dampingFactor*danglingMass) / nodeCount

			// Sum contributions from incoming links
			for _, inIdx := range inLinks[i] {
				outDeg := outDegree[inIdx]
				if outDeg > 0 {
					rank += dampingFactor * scores[inIdx] / float64(outDeg)
				}
			}

			newScores[i] = rank
			diff := math.Abs(newScores[i] - scores[i])
			if diff > maxDiff {
				maxDiff = diff
			}
		}

		copy(scores, newScores)
		if maxDiff < 1e-6 {
			break
		}
	}

	// 4. Convert to results
	results := make([]PageRankResult, len(nodes))
	for i, id := range nodes {
		results[i] = PageRankResult{
			NodeID: id,
			Score:  scores[i],
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Score > results[j].Score
	})

	return results, nil
}

// Community represents a detected community of nodes
type Community struct {
	ID    int      `json:"id"`
	Nodes []string `json:"nodes"`
	Score float64  `json:"score"` // Modularity score
}

// CommunityDetection partitions the whole graph into communities: the top
// (converged) level of the Leiden hierarchy over every node and edge, edges
// taken as undirected. Nodes with no edges come back as singleton communities,
// so every node is in exactly one community. Communities are sorted largest
// first; Score is the community's share of the nodes.
//
// It used to run its own simplified loop that moved each node toward the
// neighbouring community with the most raw edge weight. That is not
// modularity — with no null-model term it drifts toward merging everything
// connected — and, like Louvain, it could leave a community disconnected.
// Leiden optimises modularity and keeps every community connected.
func (g *GraphStore) CommunityDetection(ctx context.Context) ([]Community, error) {
	h, err := g.HierarchicalCommunities(ctx, HierarchyOptions{})
	if err != nil {
		return nil, err
	}
	if h.NodeCount == 0 {
		return []Community{}, nil
	}
	var groups [][]string
	if len(h.Levels) > 0 {
		top := h.Levels[len(h.Levels)-1]
		for _, c := range top.Communities {
			groups = append(groups, c.Nodes)
		}
	} else {
		// No level means no move improved modularity (for instance, no
		// edges): every node is its own community.
		rows, err := g.query(ctx, "SELECT id FROM graph_nodes ORDER BY id")
		if err != nil {
			return nil, fmt.Errorf("query nodes: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			groups = append(groups, []string{id})
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(groups, func(i, j int) bool { return len(groups[i]) > len(groups[j]) })
	results := make([]Community, len(groups))
	for i, nodes := range groups {
		results[i] = Community{ID: i, Nodes: nodes, Score: float64(len(nodes)) / float64(h.NodeCount)}
	}
	return results, nil
}

// EdgePrediction represents a predicted edge with confidence score
type EdgePrediction struct {
	FromNodeID string  `json:"from_node_id"`
	ToNodeID   string  `json:"to_node_id"`
	Score      float64 `json:"score"`
	Method     string  `json:"method"`
}

// PredictEdges predicts potential edges using vector similarity and 2-hop
// common-neighbor structure without scanning the whole graph. Structural
// candidates are gathered through idx_edges_walk_from / idx_edges_walk_to;
// vector candidates come from pgvector or the lazy node HNSW index when the
// target node carries a vector.
func (g *GraphStore) PredictEdges(ctx context.Context, nodeID string, topK int) ([]EdgePrediction, error) {
	if topK <= 0 {
		topK = 10
	}

	node, err := g.GetNode(ctx, nodeID)
	if err != nil {
		return nil, fmt.Errorf("failed to get node: %w", err)
	}

	// 1. Undirected 1-hop neighborhood of nodeID via covering walk indexes.
	existingConnections, err := g.undirectedNeighbors(ctx, nodeID)
	if err != nil {
		return nil, err
	}

	// 2. Undirected 2-hop common-neighbor counts via covering walk indexes.
	commonCounts, err := g.commonNeighborCounts(ctx, nodeID, existingConnections)
	if err != nil {
		return nil, err
	}

	candidateIDs := make(map[string]struct{}, len(commonCounts)+topK*4)
	for id := range commonCounts {
		candidateIDs[id] = struct{}{}
	}

	// 3. Vector similarity candidates (only when target node has a vector).
	simFn := g.store.GetSimilarityFunc()
	candVecs := make(map[string][]float32)
	if hasVector(node) {
		vecLimit := max(topK*8, 128) + len(existingConnections) + 1
		usedIndex := false

		if isCosineSimilarity(simFn) {
			if g.vecCap.Enabled && mirrorable(node.Vector, g.vecCap.Dimensions) {
				nodes, err := g.pgVectorCandidates(ctx, &HybridQuery{Vector: node.Vector, TopK: vecLimit}, vecLimit)
				if err != nil {
					return nil, fmt.Errorf("vector candidates: %w", err)
				}
				for _, n := range nodes {
					if n == nil || n.ID == nodeID || existingConnections[n.ID] {
						continue
					}
					candidateIDs[n.ID] = struct{}{}
					if hasVector(n) {
						candVecs[n.ID] = n.Vector
					}
				}
				usedIndex = true
			} else if hnswIdx := g.ensureNodeHNSW(ctx, len(node.Vector)); hnswIdx != nil {
				hnswDim := hnswIdx.index.Dimensions()
				if hnswDim == 0 || hnswDim == len(node.Vector) {
					for _, hit := range hnswIdx.index.Search(node.Vector, vecLimit) {
						if hit.nodeID == nodeID || existingConnections[hit.nodeID] {
							continue
						}
						candidateIDs[hit.nodeID] = struct{}{}
					}
					for cid := range candidateIDs {
						if vec, ok := hnswIdx.index.Vector(cid); ok {
							candVecs[cid] = vec
						}
					}
					usedIndex = true
				}
			}
		}

		if !usedIndex {
			// Fallback (e.g., PostgreSQL without pgvector): stream only id + vector
			// for vectorized nodes instead of loading content/properties.
			rows, err := g.query(ctx, `SELECT id, vector FROM graph_nodes WHERE vector IS NOT NULL AND length(vector) > 4`)
			if err != nil {
				return nil, fmt.Errorf("scan node vectors: %w", err)
			}
			for rows.Next() {
				var cid string
				var raw []byte
				if err := rows.Scan(&cid, &raw); err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("scan node vector: %w", err)
				}
				if cid == nodeID || existingConnections[cid] {
					continue
				}
				vec, err := encoding.DecodeVector(raw)
				if err != nil || len(vec) == 0 {
					continue
				}
				candidateIDs[cid] = struct{}{}
				candVecs[cid] = vec
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan node vectors: %w", err)
			}
			_ = rows.Close()
		} else if len(commonCounts) > 0 {
			// Batch-fetch vectors for any 2-hop structural candidates not already cached
			// (e.g., on pgvector where 2-hop neighbors may sit outside the top-K vector slice).
			var needVec []string
			for cid := range commonCounts {
				if _, ok := candVecs[cid]; !ok && !g.hasIndexedVectorLookup() {
					needVec = append(needVec, cid)
				}
			}
			if len(needVec) > 0 {
				fetched, err := g.getNodesByIDs(ctx, needVec)
				if err != nil {
					return nil, fmt.Errorf("fetch candidate vectors: %w", err)
				}
				for cid, n := range fetched {
					if hasVector(n) {
						candVecs[cid] = n.Vector
					}
				}
			}
		}
	}

	predictions := make([]EdgePrediction, 0)
	for cid := range candidateIDs {
		var similarity float64
		if hasVector(node) {
			if otherVec := candVecs[cid]; len(otherVec) > 0 {
				similarity = simFn(node.Vector, otherVec)
			}
		}

		// A negative similarity is no evidence, not evidence against: cosine
		// runs to -1, and letting it go negative here would make the
		// structural term below amplify rather than temper it.
		sim := similarity
		if sim < 0 {
			sim = 0
		}

		score := sim
		method := "vector_similarity"

		if commonNeighbors := commonCounts[cid]; commonNeighbors > 0 {
			cnScore := float64(commonNeighbors) / float64(len(existingConnections)+1)
			// Noisy-OR: structural evidence closes part of the gap left by
			// vector similarity, so agreeing signals reinforce and structure
			// alone can carry a candidate over the 0.5 threshold.
			score = sim + (1-sim)*cnScore
			method = "combined"
		}

		if score > 0.5 {
			predictions = append(predictions, EdgePrediction{
				FromNodeID: nodeID,
				ToNodeID:   cid,
				Score:      score,
				Method:     method,
			})
		}
	}

	sort.Slice(predictions, func(i, j int) bool {
		if predictions[i].Score != predictions[j].Score {
			return predictions[i].Score > predictions[j].Score
		}
		return predictions[i].ToNodeID < predictions[j].ToNodeID
	})

	if len(predictions) > topK {
		predictions = predictions[:topK]
	}

	return predictions, nil
}

func (g *GraphStore) hasIndexedVectorLookup() bool {
	return g.currentHNSW() != nil
}

// undirectedNeighbors returns the undirected 1-hop neighbors of nodeID using
// covering walk indexes idx_edges_walk_from and idx_edges_walk_to.
func (g *GraphStore) undirectedNeighbors(ctx context.Context, nodeID string) (map[string]bool, error) {
	neighbors := make(map[string]bool)
	scan := func(q string) error {
		rows, err := g.query(ctx, q, nodeID)
		if err != nil {
			return fmt.Errorf("query neighbors: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var nb string
			if err := rows.Scan(&nb); err != nil {
				return fmt.Errorf("scan neighbor: %w", err)
			}
			neighbors[nb] = true
		}
		return rows.Err()
	}
	if err := scan(`SELECT to_node_id FROM graph_edges WHERE from_node_id = ?`); err != nil {
		return nil, err
	}
	if err := scan(`SELECT from_node_id FROM graph_edges WHERE to_node_id = ?`); err != nil {
		return nil, err
	}
	return neighbors, nil
}

// commonNeighborCounts counts distinct shared 1-hop neighbors between nodeID
// and every 2-hop candidate using covering walk indexes in bounded batches.
func (g *GraphStore) commonNeighborCounts(ctx context.Context, nodeID string, existing map[string]bool) (map[string]int, error) {
	counts := make(map[string]int)
	if len(existing) == 0 {
		return counts, nil
	}
	n1 := make([]string, 0, len(existing))
	for nb := range existing {
		if nb != nodeID {
			n1 = append(n1, nb)
		}
	}
	if len(n1) == 0 {
		return counts, nil
	}
	sort.Strings(n1)

	seenPair := make(map[string]struct{})
	record := func(u, other string) {
		if other == nodeID || existing[other] {
			return
		}
		key := other + "\x00" + u
		if _, dup := seenPair[key]; dup {
			return
		}
		seenPair[key] = struct{}{}
		counts[other]++
	}

	for _, chunk := range idChunks(n1) {
		holes, args := placeholderList(chunk)
		scanPairs := func(q string) error {
			rows, err := g.query(ctx, q, args...)
			if err != nil {
				return fmt.Errorf("query 2-hop edges: %w", err)
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var u, other string
				if err := rows.Scan(&u, &other); err != nil {
					return fmt.Errorf("scan 2-hop edge: %w", err)
				}
				record(u, other)
			}
			return rows.Err()
		}
		if err := scanPairs(`SELECT from_node_id, to_node_id FROM graph_edges WHERE from_node_id IN (` + holes + `)`); err != nil {
			return nil, err
		}
		if err := scanPairs(`SELECT to_node_id, from_node_id FROM graph_edges WHERE to_node_id IN (` + holes + `)`); err != nil {
			return nil, err
		}
	}

	return counts, nil
}

// GraphStatistics represents overall graph statistics
type GraphStatistics struct {
	NodeCount           int     `json:"node_count"`
	EdgeCount           int     `json:"edge_count"`
	AverageDegree       float64 `json:"average_degree"`
	Density             float64 `json:"density"`
	ConnectedComponents int     `json:"connected_components"`
}

// GetGraphStatistics computes statistics about the graph
func (g *GraphStore) GetGraphStatistics(ctx context.Context) (*GraphStatistics, error) {
	stats := &GraphStatistics{}

	// 1. Counts via SQL (Fast)
	err := g.queryRow(ctx, "SELECT COUNT(*) FROM graph_nodes").Scan(&stats.NodeCount)
	if err != nil {
		return nil, err
	}
	if stats.NodeCount == 0 {
		return stats, nil
	}

	err = g.queryRow(ctx, "SELECT COUNT(*) FROM graph_edges").Scan(&stats.EdgeCount)
	if err != nil {
		return nil, err
	}

	stats.AverageDegree = 2.0 * float64(stats.EdgeCount) / float64(stats.NodeCount)

	maxEdges := float64(stats.NodeCount) * float64(stats.NodeCount-1)
	if maxEdges > 0 {
		stats.Density = float64(stats.EdgeCount) / maxEdges
	}

	// 2. Connected Components via streaming Union-Find (DSU) — avoids
	// materializing a 2x undirected adjacency list in memory.
	idRows, err := g.query(ctx, "SELECT id FROM graph_nodes")
	if err != nil {
		return nil, err
	}
	nodeIdx := make(map[string]int, stats.NodeCount)
	for idRows.Next() {
		var id string
		if err := idRows.Scan(&id); err != nil {
			_ = idRows.Close()
			return nil, err
		}
		nodeIdx[id] = len(nodeIdx)
	}
	if err := idRows.Err(); err != nil {
		_ = idRows.Close()
		return nil, err
	}
	_ = idRows.Close()

	n := len(nodeIdx)
	parent := make([]int, n)
	rank := make([]uint8, n)
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		root := x
		for parent[root] != root {
			root = parent[root]
		}
		for parent[x] != root {
			next := parent[x]
			parent[x] = root
			x = next
		}
		return root
	}

	edgeRows, err := g.query(ctx, "SELECT from_node_id, to_node_id FROM graph_edges")
	if err != nil {
		return nil, err
	}
	components := n
	for edgeRows.Next() {
		var uID, vID string
		if err := edgeRows.Scan(&uID, &vID); err != nil {
			_ = edgeRows.Close()
			return nil, err
		}
		u, ok1 := nodeIdx[uID]
		v, ok2 := nodeIdx[vID]
		if !ok1 || !ok2 {
			continue
		}
		ru, rv := find(u), find(v)
		if ru != rv {
			if rank[ru] < rank[rv] {
				ru, rv = rv, ru
			}
			parent[rv] = ru
			if rank[ru] == rank[rv] {
				rank[ru]++
			}
			components--
		}
	}
	if err := edgeRows.Err(); err != nil {
		_ = edgeRows.Close()
		return nil, err
	}
	_ = edgeRows.Close()

	stats.ConnectedComponents = components

	return stats, nil
}
