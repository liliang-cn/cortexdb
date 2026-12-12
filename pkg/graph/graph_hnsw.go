package graph

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/index"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

const (
	nodeVectorVersionTable = "graph_node_vector_version"
	defaultNodeHNSWM       = 16
	defaultNodeHNSWEfBuild = 128
)

var nodeVectorVersionSchema = []string{
	`CREATE TABLE IF NOT EXISTS ` + nodeVectorVersionTable + ` (id INTEGER PRIMARY KEY, version INTEGER NOT NULL)`,
	`INSERT OR IGNORE INTO ` + nodeVectorVersionTable + ` (id, version) VALUES (1, 0)`,
	`CREATE TRIGGER IF NOT EXISTS graph_node_vector_version_ad AFTER DELETE ON graph_nodes BEGIN
		UPDATE ` + nodeVectorVersionTable + ` SET version = version + 1 WHERE id = 1;
	END`,
	`CREATE TRIGGER IF NOT EXISTS graph_node_vector_version_au AFTER UPDATE OF id, vector ON graph_nodes
	WHEN OLD.id IS NOT NEW.id OR OLD.vector IS NOT NEW.vector BEGIN
		UPDATE ` + nodeVectorVersionTable + ` SET version = version + 1 WHERE id = 1;
	END`,
}

// nodeVectorState fingerprints the vectorized rows of graph_nodes in SQLite:
// maxNode rises on every insert, and version rises via triggers on any delete
// or vector/id update — even across separate processes writing the same file.
type nodeVectorState struct {
	version int64
	maxNode int64
}

// SimpleHNSW wraps CortexDB's production pkg/index.HNSW for graph node vector
// search while keeping exact float64 cosine scoring and O(1) vector lookup.
type SimpleHNSW struct {
	dimensions int
	maxConns   int
	hnsw       *index.HNSW
	vectors    map[string][]float32
	mutex      sync.RWMutex
	similarity func([]float32, []float32) float64
}

// HNSWGraphIndex provides HNSW-accelerated graph searches.
type HNSWGraphIndex struct {
	index *SimpleHNSW
}

type searchCandidate struct {
	nodeID string
	score  float64
}

// NewSimpleHNSW creates a new HNSW node vector index backed by pkg/index.HNSW.
func NewSimpleHNSW(dimensions int, maxConns int) *SimpleHNSW {
	if maxConns <= 0 {
		maxConns = defaultNodeHNSWM
	}
	h := index.NewHNSW(maxConns, defaultNodeHNSWEfBuild, index.CosineDistance)
	if dimensions > 0 {
		h.Dim = dimensions
	}
	return &SimpleHNSW{
		dimensions: dimensions,
		maxConns:   maxConns,
		hnsw:       h,
		vectors:    make(map[string][]float32),
		similarity: core.CosineSimilarity,
	}
}

// Add inserts or replaces a node vector in the HNSW index.
func (h *SimpleHNSW) Add(id string, vector []float32) error {
	if id == "" || len(vector) == 0 {
		return nil
	}
	h.mutex.Lock()
	defer h.mutex.Unlock()

	if h.dimensions > 0 && len(vector) != h.dimensions {
		return nil
	}
	if h.dimensions == 0 {
		h.dimensions = len(vector)
		h.hnsw.Dim = len(vector)
	}
	if err := h.hnsw.Upsert(id, vector); err != nil {
		return err
	}
	h.vectors[id] = vector
	return nil
}

// Remove deletes a node vector from the HNSW index.
func (h *SimpleHNSW) Remove(nodeID string) {
	if nodeID == "" {
		return
	}
	h.mutex.Lock()
	defer h.mutex.Unlock()

	delete(h.vectors, nodeID)
	_ = h.hnsw.Delete(nodeID)
}

// Vector returns the indexed vector for nodeID if present.
func (h *SimpleHNSW) Vector(nodeID string) ([]float32, bool) {
	h.mutex.RLock()
	defer h.mutex.RUnlock()
	v, ok := h.vectors[nodeID]
	return v, ok
}

// Count reports how many live vectorized nodes are held by this index.
func (h *SimpleHNSW) Count() int {
	h.mutex.RLock()
	defer h.mutex.RUnlock()
	return len(h.vectors)
}

// Search performs HNSW k-NN search and returns candidates ordered by exact
// cosine similarity descending (breaking ties deterministically by nodeID).
func (h *SimpleHNSW) Search(query []float32, k int) []searchCandidate {
	if len(query) == 0 || k <= 0 {
		return nil
	}
	h.mutex.RLock()
	defer h.mutex.RUnlock()

	if len(h.vectors) == 0 {
		return nil
	}
	if h.dimensions > 0 && len(query) != h.dimensions {
		return nil
	}

	ef := k * 2
	if ef < 100 {
		ef = 100
	}
	ids, dists := h.hnsw.Search(query, k, ef)
	if len(ids) == 0 {
		return nil
	}

	results := make([]searchCandidate, 0, len(ids))
	for i, id := range ids {
		var score float64
		if vec, ok := h.vectors[id]; ok {
			score = h.similarity(query, vec)
		} else {
			score = 1.0 - float64(dists[i])
		}
		results = append(results, searchCandidate{
			nodeID: id,
			score:  score,
		})
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		return results[i].nodeID < results[j].nodeID
	})
	if len(results) > k {
		results = results[:k]
	}
	return results
}

// EnableHNSWIndex explicitly enables and populates HNSW indexing for graph nodes.
func (g *GraphStore) EnableHNSWIndex(dimensions int) error {
	ctx := context.Background()
	idx, err := g.buildNodeHNSW(ctx, dimensions)
	if err != nil {
		return err
	}
	g.hnswMu.Lock()
	g.hnswIndex = idx
	g.hnswExplicit = true
	g.hnswDim = dimensions
	g.hnswMu.Unlock()
	return nil
}

// buildNodeHNSW streams only vectorized rows from graph_nodes and builds a
// fresh HNSWGraphIndex matching dimensions (or learning the first non-empty
// dimension when dimensions <= 0).
func (g *GraphStore) buildNodeHNSW(ctx context.Context, dimensions int) (*HNSWGraphIndex, error) {
	idx := &HNSWGraphIndex{
		index: NewSimpleHNSW(dimensions, defaultNodeHNSWM),
	}
	// length(vector) > 4 skips NULL, empty, and 0-dimension header blobs in SQL.
	rows, err := g.query(ctx, `
		SELECT id, vector FROM graph_nodes WHERE vector IS NOT NULL AND length(vector) > 4
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query existing nodes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var batch []struct {
		ID     string
		Vector []float32
	}
	targetDim := dimensions
	for rows.Next() {
		var nodeID string
		var vectorBytes []byte
		if err := rows.Scan(&nodeID, &vectorBytes); err != nil {
			continue
		}
		vector, err := encoding.DecodeVector(vectorBytes)
		if err != nil || len(vector) == 0 {
			continue
		}
		if targetDim == 0 {
			targetDim = len(vector)
			idx.index.dimensions = targetDim
			idx.index.hnsw.Dim = targetDim
		}
		if len(vector) != targetDim {
			continue
		}
		batch = append(batch, struct {
			ID     string
			Vector []float32
		}{ID: nodeID, Vector: vector})
		idx.index.vectors[nodeID] = vector
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to scan existing nodes: %w", err)
	}
	if len(batch) > 0 {
		if err := idx.index.hnsw.InsertBatch(batch); err != nil {
			for _, item := range batch {
				_ = idx.index.hnsw.Upsert(item.ID, item.Vector)
			}
		}
	}
	return idx, nil
}

// ensureNodeVectorVersionReady installs the lightweight SQLite trigger table
// lazily on first vector node query (never during Open). Caller must hold hnswMu.
func (g *GraphStore) ensureNodeVectorVersionReadyLocked(ctx context.Context) bool {
	if g.dialect != nil && g.dialect.Kind() == sqldialect.Postgres {
		return false
	}
	if g.hnswVersionReady {
		return true
	}
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	for _, stmt := range nodeVectorVersionSchema {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			_ = tx.Rollback()
			return false
		}
	}
	if err := tx.Commit(); err != nil {
		return false
	}
	g.hnswVersionReady = true
	return true
}

func (g *GraphStore) readNodeVectorState(ctx context.Context) (nodeVectorState, bool) {
	var st nodeVectorState
	err := g.queryRow(ctx, `SELECT (SELECT version FROM `+nodeVectorVersionTable+` WHERE id = 1), (SELECT COALESCE(MAX(rowid), 0) FROM graph_nodes)`).
		Scan(&st.version, &st.maxNode)
	if err != nil {
		return nodeVectorState{}, false
	}
	return st, true
}

// ensureNodeHNSW returns a ready HNSWGraphIndex for dim-dimensional node
// queries. When EnableHNSWIndex was explicitly called, that index is returned
// directly. Otherwise on SQLite, a lazy index is built on first vector search
// (zero startup cost) and automatically rebuilt whenever the SQLite file's
// node vector state changes (including writes from another process).
func (g *GraphStore) ensureNodeHNSW(ctx context.Context, dim int) *HNSWGraphIndex {
	if dim <= 0 {
		return nil
	}
	g.hnswMu.Lock()
	defer g.hnswMu.Unlock()

	if g.hnswExplicit && g.hnswIndex != nil {
		return g.hnswIndex
	}
	if g.dialect != nil && g.dialect.Kind() == sqldialect.Postgres {
		return g.hnswIndex
	}

	versioned := g.ensureNodeVectorVersionReadyLocked(ctx)
	var curState nodeVectorState
	if versioned {
		var ok bool
		curState, ok = g.readNodeVectorState(ctx)
		if !ok {
			versioned = false
		}
	}

	if g.hnswIndex != nil && g.hnswDim == dim && (!versioned || g.hnswState == curState) {
		return g.hnswIndex
	}

	built, err := g.buildNodeHNSW(ctx, dim)
	if err != nil {
		return nil
	}
	// Re-read state after build; if a concurrent write occurred during build,
	// keep the pre-build state so the next search refreshes cleanly.
	g.hnswIndex = built
	g.hnswDim = dim
	if versioned {
		g.hnswState = curState
	}
	return g.hnswIndex
}

// syncHNSWUpserts keeps an already-initialized node HNSW index in sync after
// in-process commits without triggering a full rebuild, while preserving
// cross-process staleness detection.
func (g *GraphStore) syncHNSWUpserts(ctx context.Context, nodes []*GraphNode) error {
	if len(nodes) == 0 {
		return nil
	}
	g.hnswMu.Lock()
	defer g.hnswMu.Unlock()
	if g.hnswIndex == nil {
		return nil
	}
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			continue
		}
		g.hnswIndex.index.Remove(node.ID)
		if hasVector(node) {
			if err := g.hnswIndex.index.Add(node.ID, node.Vector); err != nil {
				return err
			}
		}
	}
	if !g.hnswExplicit && g.hnswVersionReady {
		if cur, ok := g.readNodeVectorState(ctx); ok {
			// Advance cached state only when the database delta fits within our
			// own write count; a larger jump means another process also wrote,
			// so leave hnswState stale to trigger a refresh on the next read.
			deltaV := cur.version - g.hnswState.version
			deltaM := cur.maxNode - g.hnswState.maxNode
			if deltaV >= 0 && deltaM >= 0 && deltaV <= int64(len(nodes)) && deltaM <= int64(len(nodes)) {
				g.hnswState = cur
			}
		}
	}
	return nil
}

// syncHNSWDeletes removes deleted nodes from an already-initialized HNSW index.
func (g *GraphStore) syncHNSWDeletes(ctx context.Context, nodeIDs []string) {
	if len(nodeIDs) == 0 {
		return
	}
	g.hnswMu.Lock()
	defer g.hnswMu.Unlock()
	if g.hnswIndex == nil {
		return
	}
	for _, id := range nodeIDs {
		if id == "" {
			continue
		}
		g.hnswIndex.index.Remove(id)
	}
	if !g.hnswExplicit && g.hnswVersionReady {
		if cur, ok := g.readNodeVectorState(ctx); ok {
			deltaV := cur.version - g.hnswState.version
			if deltaV >= 0 && deltaV <= int64(len(nodeIDs)) && cur.maxNode == g.hnswState.maxNode {
				g.hnswState = cur
			}
		}
	}
}

func (g *GraphStore) currentHNSW() *HNSWGraphIndex {
	g.hnswMu.Lock()
	defer g.hnswMu.Unlock()
	return g.hnswIndex
}

// HNSWSearch performs HNSW-accelerated vector search over the enabled node index.
func (g *GraphStore) HNSWSearch(ctx context.Context, query []float32, k int, threshold float64) ([]*HybridResult, error) {
	idx := g.currentHNSW()
	if idx == nil {
		return nil, fmt.Errorf("HNSW index not enabled")
	}

	candidates := idx.index.Search(query, k*2)
	results := make([]*HybridResult, 0, k)

	for _, candidate := range candidates {
		if candidate.score >= threshold && len(results) < k {
			node, err := g.GetNode(ctx, candidate.nodeID)
			if err != nil {
				continue
			}

			results = append(results, &HybridResult{
				Node:        node,
				VectorScore: candidate.score,
				GraphScore:  0.0,
				TotalScore:  candidate.score,
			})
		}
	}

	return results, nil
}

// HNSWHybridSearch combines HNSW search with graph proximity.
func (g *GraphStore) HNSWHybridSearch(ctx context.Context, query *HybridQuery) ([]*HybridResult, error) {
	// An unset TopK means "no cap" to HybridSearch, and one call has to mean one thing whether or not an
	// index happens to exist: an HNSW index cannot answer "everything" (its search takes a candidate
	// count), so a capless query goes down the exhaustive path rather than being silently truncated to
	// nothing by the k*3 below.
	idx := g.currentHNSW()
	if idx == nil || query.TopK <= 0 {
		return g.HybridSearch(ctx, query)
	}

	candidates := idx.index.Search(query.Vector, query.TopK*3)
	results := make([]*HybridResult, 0, query.TopK)

	for _, candidate := range candidates {
		if candidate.score >= query.VectorThreshold {
			node, err := g.GetNode(ctx, candidate.nodeID)
			if err != nil {
				continue
			}

			graphScore := 0.0
			if len(query.CenterNodes) > 0 {
				for _, centerID := range query.CenterNodes {
					distance, err := g.ShortestPath(ctx, centerID, candidate.nodeID)
					if err == nil && distance != nil && len(distance.Nodes) > 0 {
						pathScore := 1.0 / float64(len(distance.Nodes))
						if pathScore > graphScore {
							graphScore = pathScore
						}
					}
				}
			}

			totalScore := query.VectorWeight*candidate.score + query.GraphWeight*graphScore

			if totalScore >= query.TotalThreshold {
				results = append(results, &HybridResult{
					Node:        node,
					VectorScore: candidate.score,
					GraphScore:  graphScore,
					TotalScore:  totalScore,
				})
			}
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].TotalScore > results[j].TotalScore
	})

	if len(results) > query.TopK {
		results = results[:query.TopK]
	}

	return results, nil
}
