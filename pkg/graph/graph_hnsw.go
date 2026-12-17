package graph

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"

	"github.com/liliang-cn/cortexdb/v2/internal/encoding"
	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/index"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

const (
	nodeVectorVersionTable = "graph_node_vector_version"
	nodeVectorLogTable     = "graph_node_vector_log"
	// nodeVectorLogSize is how many changes the log keeps. An index further
	// behind than that is rebuilt.
	nodeVectorLogSize      = 8192
	defaultNodeHNSWM       = 16
	defaultNodeHNSWEfBuild = 128
)

// nodeVectorChange is the trigger body that counts one change and names the node
// it changed, then drops the entry that fell off the end of the log.
func nodeVectorChange(nodeID string) string {
	return `
		UPDATE ` + nodeVectorVersionTable + ` SET version = version + 1 WHERE id = 1;
		INSERT INTO ` + nodeVectorLogTable + ` (version, node_id)
			SELECT version, ` + nodeID + ` FROM ` + nodeVectorVersionTable + ` WHERE id = 1;
		DELETE FROM ` + nodeVectorLogTable + ` WHERE version <=
			(SELECT version FROM ` + nodeVectorVersionTable + ` WHERE id = 1) - ` + strconv.Itoa(nodeVectorLogSize) + `;
	END`
}

// nodeVectorTables hold the number of the last change to a node vector, and
// which node each of the last nodeVectorLogSize changes was to.
var nodeVectorTables = []string{
	`CREATE TABLE IF NOT EXISTS ` + nodeVectorVersionTable + ` (id INTEGER PRIMARY KEY, version INTEGER NOT NULL)`,
	`INSERT OR IGNORE INTO ` + nodeVectorVersionTable + ` (id, version) VALUES (1, 0)`,
	`CREATE TABLE IF NOT EXISTS ` + nodeVectorLogTable + ` (version INTEGER PRIMARY KEY, node_id TEXT NOT NULL)`,
}

// nodeVectorTriggers write them. They are part of the file, so a write by
// another process, or by an older binary, is logged too. A node that never had
// a vector (length 4 is the header of an empty one) is in no index and is not
// logged, which keeps RDF imports free of it.
var nodeVectorTriggers = []struct{ name, sql string }{
	{"graph_node_vector_version_ai", `AFTER INSERT ON graph_nodes
	WHEN NEW.vector IS NOT NULL AND length(NEW.vector) > 4 BEGIN` + nodeVectorChange("NEW.id")},
	{"graph_node_vector_version_ad", `AFTER DELETE ON graph_nodes
	WHEN OLD.vector IS NOT NULL AND length(OLD.vector) > 4 BEGIN` + nodeVectorChange("OLD.id")},
	{"graph_node_vector_version_au", `AFTER UPDATE OF id, vector ON graph_nodes
	WHEN OLD.id IS NOT NEW.id OR OLD.vector IS NOT NEW.vector BEGIN` + nodeVectorChange("NEW.id")},
	// A renamed node is two changes: the id it has now, above, and the one it left.
	{"graph_node_vector_version_aid", `AFTER UPDATE OF id ON graph_nodes
	WHEN OLD.id IS NOT NEW.id BEGIN` + nodeVectorChange("OLD.id")},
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

// Dimensions reports the configured or learned vector dimension of this index (0 if unset).
func (h *SimpleHNSW) Dimensions() int {
	h.mutex.RLock()
	defer h.mutex.RUnlock()
	return h.dimensions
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
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range nodeVectorTables {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return false
		}
	}
	for _, trigger := range nodeVectorTriggers {
		// A file from an earlier version has triggers of these names that
		// count a change without logging it: they are replaced.
		want := `CREATE TRIGGER ` + trigger.name + ` ` + trigger.sql
		var have string
		err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, trigger.name).Scan(&have)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false
		}
		if have == want {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+trigger.name); err != nil {
			return false
		}
		if _, err := tx.ExecContext(ctx, want); err != nil {
			return false
		}
	}
	if err := tx.Commit(); err != nil {
		return false
	}
	g.hnswVersionReady = true
	return true
}

// readNodeVectorVersion is the number of the last change to a node vector.
func (g *GraphStore) readNodeVectorVersion(ctx context.Context) (int64, bool) {
	var version int64
	err := g.queryRow(ctx, `SELECT version FROM `+nodeVectorVersionTable+` WHERE id = 1`).Scan(&version)
	return version, err == nil
}

// catchUpHNSWLocked applies to the lazy index every change logged since the one
// it holds, and reports whether the index is now current. It reads what changed
// rather than trusting what a caller says it wrote, so it does not matter who
// wrote it, in what order the writers get here, or how often it runs. False
// means the log no longer reaches back far enough, or could not be read. The
// caller must hold hnswMu.
func (g *GraphStore) catchUpHNSWLocked(ctx context.Context) bool {
	if g.hnswIndex == nil || !g.hnswVersionReady {
		return false
	}
	version, ok := g.readNodeVectorVersion(ctx)
	if !ok || version < g.hnswVersion {
		return false
	}
	if version == g.hnswVersion {
		return true
	}
	if version-g.hnswVersion > nodeVectorLogSize {
		return false
	}

	// One statement, so the changes and the vectors are of one snapshot.
	rows, err := g.query(ctx, `
		SELECT l.version, l.node_id, n.vector
		FROM `+nodeVectorLogTable+` l LEFT JOIN graph_nodes n ON n.id = l.node_id
		WHERE l.version > ? ORDER BY l.version`, g.hnswVersion)
	if err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()
	last := g.hnswVersion
	changed := make(map[string][]float32)
	for rows.Next() {
		var at int64
		var nodeID string
		var raw []byte
		if err := rows.Scan(&at, &nodeID, &raw); err != nil {
			return false
		}
		if at != last+1 {
			return false // a change is missing from the log
		}
		last = at
		if _, done := changed[nodeID]; done {
			continue // the same row, with the same vector
		}
		vector, err := encoding.DecodeVector(raw)
		if err != nil || len(vector) != g.hnswDim {
			vector = nil
		}
		changed[nodeID] = vector
	}
	if rows.Err() != nil || last < version {
		return false
	}
	for nodeID, vector := range changed {
		if vector == nil {
			g.hnswIndex.index.Remove(nodeID)
		} else if err := g.hnswIndex.index.Add(nodeID, vector); err != nil {
			return false
		}
	}
	g.hnswVersion = last
	return true
}

// ensureNodeHNSW returns a ready HNSWGraphIndex for dim-dimensional node
// queries. When EnableHNSWIndex was explicitly called, that index is returned
// directly. Otherwise on SQLite, a lazy index is built on first vector search
// (zero startup cost) and then brought up to date from the change log, which
// holds the writes of other processes too. It returns nil when the caller has
// to read the table instead.
func (g *GraphStore) ensureNodeHNSW(ctx context.Context, dim int) *HNSWGraphIndex {
	if dim <= 0 {
		return nil
	}
	if idx, done := g.readyNodeHNSW(ctx, dim); done {
		return idx
	}

	// Build path: hnswBuildMu serializes builds, and hnswMu stays free during
	// the scan and the construction so that writers are not stalled.
	g.hnswBuildMu.Lock()
	defer g.hnswBuildMu.Unlock()
	if idx, done := g.readyNodeHNSW(ctx, dim); done {
		return idx // built while this call waited
	}

	g.hnswMu.Lock()
	versioned := g.ensureNodeVectorVersionReadyLocked(ctx)
	buildHook := g.hnswBuildHook
	g.hnswMu.Unlock()
	if !versioned {
		// Nothing would say when the index goes out of date.
		return nil
	}
	// Read before the scan: a change the scan also sees is applied twice, to
	// no effect, and one it misses is in the log.
	version, ok := g.readNodeVectorVersion(ctx)
	if !ok {
		return nil
	}
	built, err := g.buildNodeHNSW(ctx, dim)
	if err != nil {
		return nil
	}
	if buildHook != nil {
		buildHook()
	}

	g.hnswMu.Lock()
	defer g.hnswMu.Unlock()
	if g.hnswExplicit && g.hnswIndex != nil {
		return g.hnswIndex
	}
	g.hnswIndex, g.hnswDim, g.hnswVersion = built, dim, version
	// Writes that landed during the build. If the log cannot supply them the
	// index is still as of the scan, and the next search builds again.
	g.catchUpHNSWLocked(ctx)
	return built
}

// readyNodeHNSW is the index for dim when there is one to use without a build,
// and whether the question is settled: false means one has to be built.
func (g *GraphStore) readyNodeHNSW(ctx context.Context, dim int) (*HNSWGraphIndex, bool) {
	g.hnswMu.Lock()
	idx, held := g.hnswIndex, g.hnswVersion
	if (g.hnswExplicit && idx != nil) || (g.dialect != nil && g.dialect.Kind() == sqldialect.Postgres) {
		g.hnswMu.Unlock()
		return idx, true
	}
	usable := idx != nil && g.hnswVersionReady && g.hnswDim == dim
	g.hnswMu.Unlock()
	if !usable {
		return nil, false
	}

	// Searches of an unchanged graph do not wait for one another here.
	version, ok := g.readNodeVectorVersion(ctx)
	if ok && version == held {
		return idx, true
	}
	if ok && version < held && readTxFrom(ctx) != nil {
		// A read transaction older than the index: the table it sees has the
		// answer, and an index rebuilt from it would be stale for the others.
		return nil, true
	}

	g.hnswMu.Lock()
	defer g.hnswMu.Unlock()
	if g.hnswIndex == nil || (!g.hnswExplicit && g.hnswDim != dim) {
		return nil, false
	}
	if g.hnswExplicit || g.catchUpHNSWLocked(ctx) {
		return g.hnswIndex, true
	}
	if readTxFrom(ctx) != nil {
		if version, ok := g.readNodeVectorVersion(ctx); ok && version < g.hnswVersion {
			return nil, true // another search moved the index past this transaction
		}
	}
	return nil, false
}

// syncHNSWUpserts brings an index that is already built up to date after nodes
// were committed. The lazy index reads the change log; one enabled explicitly
// takes the nodes as given.
func (g *GraphStore) syncHNSWUpserts(ctx context.Context, nodes []*GraphNode) error {
	if len(nodes) == 0 {
		return nil
	}
	g.hnswMu.Lock()
	defer g.hnswMu.Unlock()
	if g.hnswIndex == nil {
		return nil
	}
	if !g.hnswExplicit {
		g.catchUpHNSWLocked(ctx) // if it cannot, the next search will
		return nil
	}
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if dim := g.hnswIndex.index.Dimensions(); hasVector(node) && (dim == 0 || len(node.Vector) == dim) {
			if err := g.hnswIndex.index.Add(node.ID, node.Vector); err != nil {
				return err
			}
		} else {
			g.hnswIndex.index.Remove(node.ID)
		}
	}
	return nil
}

// syncHNSWDeletes is syncHNSWUpserts for nodes whose deletion was committed.
func (g *GraphStore) syncHNSWDeletes(ctx context.Context, nodeIDs []string) {
	if len(nodeIDs) == 0 {
		return
	}
	g.hnswMu.Lock()
	defer g.hnswMu.Unlock()
	if g.hnswIndex == nil {
		return
	}
	if !g.hnswExplicit {
		g.catchUpHNSWLocked(ctx)
		return
	}
	for _, id := range nodeIDs {
		g.hnswIndex.index.Remove(id)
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
	candIDs := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.score >= threshold {
			candIDs = append(candIDs, candidate.nodeID)
		}
	}
	nodesByID, err := g.getNodesByIDs(ctx, candIDs)
	if err != nil {
		return nil, err
	}

	results := make([]*HybridResult, 0, k)
	for _, candidate := range candidates {
		if candidate.score >= threshold && len(results) < k {
			node, ok := nodesByID[candidate.nodeID]
			if !ok {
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
	candIDs := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.score >= query.VectorThreshold {
			candIDs = append(candIDs, candidate.nodeID)
		}
	}
	nodesByID, err := g.getNodesByIDs(ctx, candIDs)
	if err != nil {
		return nil, err
	}

	results := make([]*HybridResult, 0, query.TopK)
	for _, candidate := range candidates {
		if candidate.score >= query.VectorThreshold {
			node, ok := nodesByID[candidate.nodeID]
			if !ok {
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
