// Package index provides vector indexing implementations
package index

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Quantizer defines interface for vector quantization
type Quantizer interface {
	Encode(vec []float32) ([]byte, error)
	Decode(encoded []byte) ([]float32, error)
}

// cosineCoder is a Quantizer that measures cosine distance on a code directly.
type cosineCoder interface {
	CosineDistanceTo(query []float32, encoded []byte) (float32, bool)
}

// cosineNormCoder is a Quantizer that measures cosine distance on a code using
// a precomputed query L2 norm.
type cosineNormCoder interface {
	CosineDistanceToWithNorm(query []float32, queryNorm float32, encoded []byte) (float32, bool)
}

// decoderInto is a Quantizer that can decode into a caller's buffer.
type decoderInto interface {
	DecodeInto(dst []float32, encoded []byte) error
}

// decodeBufs holds the scratch vectors quantized distances and linkBack decode into.
var decodeBufs = sync.Pool{New: func() any { b := make([]float32, 0, 1024); return &b }}

type hnswDistKind uint8

const (
	distCustom hnswDistKind = iota
	distCosine
	distEuclidean
	distDot

	// noEntryIdx marks the absence of a resolved dense entry-point index.
	noEntryIdx uint32 = math.MaxUint32
)

func classifyDistFunc(fn func(a, b []float32) float32) hnswDistKind {
	if fn == nil {
		return distCustom
	}
	ptr := reflect.ValueOf(fn).Pointer()
	switch ptr {
	case reflect.ValueOf(CosineDistance).Pointer():
		return distCosine
	case reflect.ValueOf(EuclideanDistance).Pointer():
		return distEuclidean
	case reflect.ValueOf(DotProductDistance).Pointer():
		return distDot
	default:
		return distCustom
	}
}

// HNSWNode represents a node in the HNSW graph
type HNSWNode struct {
	ID        string
	Vector    []float32
	Quantized []byte // Quantized vector data (optional)
	Level     int
	Neighbors [][]string // Neighbors at each level
	Deleted   bool

	// Internal dense graph state kept in sync with the exported fields above.
	// Unexported so legacy gob snapshots ignore them cleanly.
	idx     uint32     // dense index in HNSW.idxToNode
	invNorm float32    // cached 1 / ||Vector||_2 (0 for zero/absent vectors)
	nbrIdx  [][]uint32 // dense neighbor indices parallel to Neighbors
}

// HNSW implements Hierarchical Navigable Small World index
type HNSW struct {
	// Parameters
	M              int     // Max number of bi-directional links per node
	MaxM           int     // Max number of links for layer 0
	EfConstruction int     // Size of dynamic candidate list
	ML             float64 // Level assignment probability
	Seed           int64   // Random seed

	// Index data
	Nodes      map[string]*HNSWNode
	EntryPoint string
	// Dim is the dimensionality the graph holds, learned from the first insert. Zero on
	// an index deserialized from an older snapshot; it is relearned on the next insert.
	Dim int

	// Distance function
	DistFunc func(a, b []float32) float32

	// Quantization
	Quantizer Quantizer

	// Thread safety
	mu  sync.RWMutex
	rng *rand.Rand

	// mutations counts every change to the graph, so an owner that persists
	// snapshots can tell whether the one it holds is current.
	mutations atomic.Uint64

	// Dense internal structures for zero-map-lookup traversal.
	idxToNode     []*HNSWNode
	entryIdx      uint32
	trackedMapLen int
	trackedEntry  string
	levelCounts   []int
	levelScanHint []uint32
	firstLiveIdx  uint32

	// Fast-path dispatch flags derived from DistFunc and Quantizer.
	distKind      hnswDistKind
	cosineCodes   cosineCoder
	cosineNormCod cosineNormCoder
	decoder       decoderInto
}

// Mutations reports how many times the graph has been changed since it was
// created. It only ever grows; Load does not reset it.
func (h *HNSW) Mutations() uint64 { return h.mutations.Load() }

// NewHNSW creates a new HNSW index
func NewHNSW(M, efConstruction int, distFunc func(a, b []float32) float32) *HNSW {
	seed := time.Now().UnixNano()
	return &HNSW{
		M:              M,
		MaxM:           M * 2, // MaxM = 2*M for layer 0
		EfConstruction: efConstruction,
		ML:             levelMultiplier(M),
		Seed:           seed,
		Nodes:          make(map[string]*HNSWNode),
		entryIdx:       noEntryIdx,
		DistFunc:       distFunc,
		distKind:       classifyDistFunc(distFunc),
		rng:            rand.New(rand.NewSource(seed)),
	}
}

// SetQuantizer sets the quantizer for the index
func (h *HNSW) SetQuantizer(q Quantizer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Quantizer = q
	h.distKind = classifyDistFunc(h.DistFunc)
	h.cosineCodes = nil
	h.cosineNormCod = nil
	h.decoder = nil
	if q == nil {
		return
	}
	if dec, ok := q.(decoderInto); ok {
		h.decoder = dec
	}
	if h.distKind == distCosine {
		if cnc, ok := q.(cosineNormCoder); ok {
			h.cosineNormCod = cnc
		}
		if cc, ok := q.(cosineCoder); ok {
			h.cosineCodes = cc
		}
	}
}

// needsSyncRLocked reports whether external code directly mutated h.Nodes or
// h.EntryPoint (as whitebox tests do when constructing synthetic graphs).
// The caller must hold at least h.mu.RLock.
func (h *HNSW) needsSyncRLocked() bool {
	if len(h.Nodes) != h.trackedMapLen {
		return true
	}
	if h.EntryPoint != h.trackedEntry {
		return true
	}
	if h.entryIdx != noEntryIdx {
		if int(h.entryIdx) >= len(h.idxToNode) {
			return true
		}
		ep := h.idxToNode[h.entryIdx]
		if ep == nil || ep.ID != h.EntryPoint {
			return true
		}
	}
	return false
}

// buildLevelCounts computes per-level live node counts and fresh circular scan
// cursors for idxToNode.
func buildLevelCounts(idxToNode []*HNSWNode) ([]int, []uint32) {
	maxLvl := -1
	for _, node := range idxToNode {
		if node != nil && !node.Deleted && node.Level > maxLvl {
			maxLvl = node.Level
		}
	}
	if maxLvl < 0 {
		return nil, nil
	}
	counts := make([]int, maxLvl+1)
	for _, node := range idxToNode {
		if node != nil && !node.Deleted && node.Level >= 0 {
			counts[node.Level]++
		}
	}
	return counts, make([]uint32, maxLvl+1)
}

func (h *HNSW) addLiveLevelLocked(level int) {
	if level < 0 {
		return
	}
	if level >= len(h.levelCounts) {
		newCounts := make([]int, level+1)
		copy(newCounts, h.levelCounts)
		h.levelCounts = newCounts
		newHints := make([]uint32, level+1)
		copy(newHints, h.levelScanHint)
		h.levelScanHint = newHints
	}
	h.levelCounts[level]++
}

func (h *HNSW) removeLiveLevelLocked(level int) {
	if level >= 0 && level < len(h.levelCounts) && h.levelCounts[level] > 0 {
		h.levelCounts[level]--
	}
}

// rebuildDenseLocked rebuilds the dense index structures from the exported
// h.Nodes map and h.EntryPoint. The caller must hold h.mu.Lock.
func (h *HNSW) rebuildDenseLocked() {
	n := len(h.Nodes)
	idxToNode := make([]*HNSWNode, 0, n)
	idToIdx := make(map[string]uint32, n)
	for id, node := range h.Nodes {
		if node == nil {
			continue
		}
		idx := uint32(len(idxToNode))
		node.idx = idx
		node.invNorm = invNormFromNorm(vectorNorm(node.Vector))
		idxToNode = append(idxToNode, node)
		idToIdx[id] = idx
	}
	for _, node := range idxToNode {
		node.nbrIdx = make([][]uint32, len(node.Neighbors))
		for layer, links := range node.Neighbors {
			dense := make([]uint32, 0, len(links))
			for _, to := range links {
				if targetIdx, ok := idToIdx[to]; ok {
					dense = append(dense, targetIdx)
				}
			}
			node.nbrIdx[layer] = dense
		}
	}
	h.idxToNode = idxToNode
	h.entryIdx = noEntryIdx
	if h.EntryPoint != "" {
		if epIdx, ok := idToIdx[h.EntryPoint]; ok {
			h.entryIdx = epIdx
		}
	}
	h.trackedEntry = h.EntryPoint
	h.trackedMapLen = len(h.Nodes)
	h.levelCounts, h.levelScanHint = buildLevelCounts(idxToNode)
	h.firstLiveIdx = 0
}

// distToNode computes the search-order distance between query and node.
// When h.distKind == distEuclidean, it returns squared L2 distance (strictly
// monotonic with Euclidean distance) to avoid per-edge math.Sqrt; Search takes
// math.Sqrt once on the final top-k results.
func (h *HNSW) distToNode(query []float32, qNorm, qInvNorm float32, node *HNSWNode) float32 {
	if node.Vector != nil {
		switch h.distKind {
		case distCosine:
			return cosineDistanceWithInvNorm(query, qInvNorm, node.Vector, node.invNorm)
		case distEuclidean:
			return squaredL2Distance(query, node.Vector)
		case distDot:
			if !comparableDims(query, node.Vector) {
				return float32(math.Inf(1))
			}
			return -dotProduct(query, node.Vector)
		default:
			return h.DistFunc(query, node.Vector)
		}
	}

	if node.Quantized != nil && h.Quantizer != nil {
		if h.cosineNormCod != nil {
			if d, ok := h.cosineNormCod.CosineDistanceToWithNorm(query, qNorm, node.Quantized); ok {
				return d
			}
		}
		if h.cosineCodes != nil {
			if d, ok := h.cosineCodes.CosineDistanceTo(query, node.Quantized); ok {
				return d
			}
		}
		if h.decoder != nil {
			buf := decodeBufs.Get().(*[]float32)
			if cap(*buf) < len(query) {
				*buf = make([]float32, len(query))
			}
			vec := (*buf)[:len(query)]
			dist := float32(math.MaxFloat32)
			if h.decoder.DecodeInto(vec, node.Quantized) == nil {
				dist = h.distToDecoded(query, qNorm, vec)
			}
			decodeBufs.Put(buf)
			return dist
		}
		vec, err := h.Quantizer.Decode(node.Quantized)
		if err == nil {
			return h.distToDecoded(query, qNorm, vec)
		}
	}

	return math.MaxFloat32
}

func (h *HNSW) distToDecoded(query []float32, qNorm float32, vec []float32) float32 {
	switch h.distKind {
	case distCosine:
		return cosineDistanceWithQueryNorm(query, qNorm, vec)
	case distEuclidean:
		return squaredL2Distance(query, vec)
	case distDot:
		if !comparableDims(query, vec) {
			return float32(math.Inf(1))
		}
		return -dotProduct(query, vec)
	default:
		return h.DistFunc(query, vec)
	}
}

// loadedDim is the one dimension the live float vectors of nodes share, or 0
// when they have none in common (or keep only quantized codes): the next
// insert then decides, as it did before.
func loadedDim(nodes map[string]*HNSWNode) int {
	dim := 0
	for _, node := range nodes {
		if node.Deleted || len(node.Vector) == 0 {
			continue
		}
		if dim == 0 {
			dim = len(node.Vector)
		} else if len(node.Vector) != dim {
			return 0
		}
	}
	return dim
}

// levelMultiplier is HNSW's mL = 1/ln(M): a node reaches level l with
// probability M^-l, so each layer holds about 1/M of the one below it.
func levelMultiplier(m int) float64 {
	if m < 2 {
		m = 2
	}
	return 1 / math.Log(float64(m))
}

// maxNodeLevel caps a node's level. With M = 16 the chance of passing it is
// 16^-16; it only guards against a degenerate M.
const maxNodeLevel = 16

// selectLevel draws a new node's level as floor(-ln(U) * mL).
func (h *HNSW) selectLevel() int {
	u := h.rng.Float64()
	if u <= 0 {
		u = math.SmallestNonzeroFloat64
	}
	level := int(math.Floor(-math.Log(u) * levelMultiplier(h.M)))
	if level > maxNodeLevel {
		level = maxNodeLevel
	}
	return level
}

// liveNodeExistsLocked reports whether id is held by a node that has not been
// deleted. A soft-deleted node does not count: it is dropped here, so the id
// can be inserted again, the way a store re-upserts a row it deleted. When a
// soft-deleted node is dropped, its dense index is returned for immediate reuse
// by the replacement node with the same id, so any lingering one-way links in
// other nodes' nbrIdx continue resolving to the new node without a graph scan.
// The caller must hold h.mu.
func (h *HNSW) liveNodeExistsLocked(id string) (exists bool, reusedIdx uint32, hasReused bool) {
	node, ok := h.Nodes[id]
	if !ok {
		return false, 0, false
	}
	if !node.Deleted {
		return true, 0, false
	}
	reusedIdx = node.idx
	delete(h.Nodes, id)
	h.trackedMapLen--
	if int(reusedIdx) < len(h.idxToNode) && h.idxToNode[reusedIdx] == node {
		h.idxToNode[reusedIdx] = nil
	}
	if h.EntryPoint == id {
		h.EntryPoint, h.entryIdx = h.highestLiveLocked()
		h.trackedEntry = h.EntryPoint
	}
	for layer, links := range node.nbrIdx {
		for _, toIdx := range links {
			h.dropConnectionIdx(toIdx, reusedIdx, id, layer)
		}
	}
	return false, reusedIdx, true
}

// highestLiveLocked returns a live node on the highest populated layer, or
// ("", noEntryIdx) when every node is deleted. Using per-level live counts,
// a leading-tombstone watermark, and per-level circular scan cursors keeps
// repeated entry-point deletions O(1) amortized instead of O(N) per delete.
// The caller must hold h.mu.
func (h *HNSW) highestLiveLocked() (string, uint32) {
	n := len(h.idxToNode)
	if n == 0 {
		return "", noEntryIdx
	}
	for int(h.firstLiveIdx) < n {
		node := h.idxToNode[h.firstLiveIdx]
		if node != nil && !node.Deleted {
			break
		}
		h.firstLiveIdx++
	}
	lo := int(h.firstLiveIdx)
	if lo >= n {
		return "", noEntryIdx
	}
	span := n - lo
	for lvl := len(h.levelCounts) - 1; lvl >= 0; lvl-- {
		if h.levelCounts[lvl] <= 0 {
			continue
		}
		start := int(h.levelScanHint[lvl])
		if start < lo || start >= n {
			start = lo
		}
		for k := 0; k < span; k++ {
			i := start + k
			if i >= n {
				i -= span
			}
			node := h.idxToNode[i]
			if node != nil && !node.Deleted && node.Level == lvl {
				next := i + 1
				if next >= n {
					next = lo
				}
				h.levelScanHint[lvl] = uint32(next)
				return node.ID, node.idx
			}
		}
		h.levelCounts[lvl] = 0
	}
	return "", noEntryIdx
}

// droppedLevelLocked is the level of the deleted node id names, which the
// insert is about to drop and write again, or -1 when there is none. The node
// written keeps that level: a link another node holds to the id stays on a
// layer the node has. The caller must hold h.mu.
func (h *HNSW) droppedLevelLocked(id string) int {
	if node, exists := h.Nodes[id]; exists && node.Deleted {
		return node.Level
	}
	return -1
}

// dropConnectionIdx removes the link fromIdx→toIdx (and toID) on a layer, if present.
func (h *HNSW) dropConnectionIdx(fromIdx, toIdx uint32, toID string, layer int) {
	if int(fromIdx) >= len(h.idxToNode) {
		return
	}
	fromNode := h.idxToNode[fromIdx]
	if fromNode == nil || layer >= len(fromNode.nbrIdx) {
		return
	}
	dense := fromNode.nbrIdx[layer]
	for i, nb := range dense {
		if nb == toIdx {
			fromNode.nbrIdx[layer] = append(dense[:i], dense[i+1:]...)
			// Remove matching string ID from exported Neighbors[layer].
			if layer < len(fromNode.Neighbors) {
				strLinks := fromNode.Neighbors[layer]
				if i < len(strLinks) && strLinks[i] == toID {
					fromNode.Neighbors[layer] = append(strLinks[:i], strLinks[i+1:]...)
				} else {
					for j, s := range strLinks {
						if s == toID {
							fromNode.Neighbors[layer] = append(strLinks[:j], strLinks[j+1:]...)
							break
						}
					}
				}
			}
			return
		}
	}
}

// Insert adds a new vector to the index. An id the index already holds is
// refused; Upsert replaces it instead.
func (h *HNSW) Insert(id string, vector []float32) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.needsSyncRLocked() {
		h.rebuildDenseLocked()
	}
	h.mutations.Add(1)
	return h.insertLocked(id, vector, false)
}

// Upsert adds a vector, or replaces the one a live node already holds under id.
// Writing the vector a node already holds changes nothing and costs no
// mutation, so an idempotent re-upsert does not make the snapshot stale.
func (h *HNSW) Upsert(id string, vector []float32) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.needsSyncRLocked() {
		h.rebuildDenseLocked()
	}
	if node, ok := h.Nodes[id]; ok && !node.Deleted && h.holdsLocked(node, vector) {
		return nil
	}
	h.mutations.Add(1)
	return h.insertLocked(id, vector, true)
}

// holdsLocked reports whether node already stores vector, as the index would
// store it. The caller must hold h.mu.
func (h *HNSW) holdsLocked(node *HNSWNode, vector []float32) bool {
	if node.Vector != nil {
		if len(node.Vector) != len(vector) {
			return false
		}
		for i := range vector {
			if node.Vector[i] != vector[i] {
				return false
			}
		}
		return true
	}
	if node.Quantized != nil && h.Quantizer != nil {
		code, err := h.Quantizer.Encode(vector)
		return err == nil && bytes.Equal(code, node.Quantized)
	}
	return false
}

// insertLocked is Insert, and with replace Upsert. The caller must hold h.mu
// and count the mutation.
func (h *HNSW) insertLocked(id string, vector []float32, replace bool) error {
	if len(vector) == 0 {
		return fmt.Errorf("vector for node %s is empty", id)
	}
	if h.Dim == 0 {
		h.Dim = len(vector)
	} else if len(vector) != h.Dim {
		return fmt.Errorf("vector for node %s has %d dimensions, index holds %d", id, len(vector), h.Dim)
	}

	// Replacing retires the live node first, the way Delete does, so the
	// entry point moves off it; liveNodeExistsLocked then drops it and its
	// links. Only after the checks above, so a rejected vector keeps the old.
	if replace {
		if node, ok := h.Nodes[id]; ok && !node.Deleted {
			h.markDeletedLocked(id, node)
		}
	}

	// Last of the checks: it drops a deleted node, which must only happen
	// when the insert goes ahead.
	level := h.droppedLevelLocked(id)
	exists, reusedIdx, hasReused := h.liveNodeExistsLocked(id)
	if exists {
		return fmt.Errorf("node %s already exists", id)
	}

	s := searchScratchPool.Get().(*searchScratch)
	defer searchScratchPool.Put(s)

	h.placeNodeLocked(id, vector, level, reusedIdx, hasReused, s)
	return nil
}

// placeNodeLocked constructs and wires a new node into the graph. The caller
// must hold h.mu and have validated id/vector and dropped any tombstone for id.
func (h *HNSW) placeNodeLocked(id string, vector []float32, level int, reusedIdx uint32, hasReused bool, s *searchScratch) {
	var quantized []byte
	storedVector := vector

	if h.Quantizer != nil {
		var err error
		quantized, err = h.Quantizer.Encode(vector)
		if err == nil {
			storedVector = nil
		}
	}

	if level < 0 {
		level = h.selectLevel()
	}

	var qNorm, qInvNorm float32
	if h.distKind == distCosine {
		qNorm = vectorNorm(vector)
		qInvNorm = invNormFromNorm(qNorm)
	}

	var nodeInvNorm float32
	if storedVector != nil {
		if h.distKind == distCosine {
			nodeInvNorm = qInvNorm
		} else {
			nodeInvNorm = invNormFromNorm(vectorNorm(storedVector))
		}
	}

	node := &HNSWNode{
		ID:        id,
		Vector:    storedVector,
		Quantized: quantized,
		Level:     level,
		Neighbors: make([][]string, level+1),
		invNorm:   nodeInvNorm,
		nbrIdx:    make([][]uint32, level+1),
	}
	for i := 0; i <= level; i++ {
		node.Neighbors[i] = []string{}
	}

	var nodeIdx uint32
	if hasReused && int(reusedIdx) < len(h.idxToNode) && h.idxToNode[reusedIdx] == nil {
		nodeIdx = reusedIdx
		h.idxToNode[nodeIdx] = node
	} else {
		nodeIdx = uint32(len(h.idxToNode))
		h.idxToNode = append(h.idxToNode, node)
	}
	node.idx = nodeIdx
	h.Nodes[id] = node
	h.trackedMapLen++
	h.addLiveLevelLocked(level)
	if nodeIdx < h.firstLiveIdx {
		h.firstLiveIdx = nodeIdx
	}

	// If this is the first node (or no valid entry point exists), set as entry point.
	if h.EntryPoint == "" || h.entryIdx == noEntryIdx || int(h.entryIdx) >= len(h.idxToNode) || h.idxToNode[h.entryIdx] == nil {
		h.EntryPoint = id
		h.entryIdx = nodeIdx
		h.trackedEntry = id
		return
	}

	entryNode := h.idxToNode[h.entryIdx]
	currIdx := h.entryIdx
	currDist := h.distToNode(vector, qNorm, qInvNorm, entryNode)

	// Greedy descent from top layer down to level+1.
	for lc := entryNode.Level; lc > level; lc-- {
		nextIdx, nextDist := h.searchLayerGreedy(vector, qNorm, qInvNorm, currIdx, currDist, lc)
		if nextIdx == nodeIdx {
			// A lingering one-way link led into the node being placed; fall back to
			// ef=2 search on this layer from currIdx and pick the closest other node.
			var epBuf [1]uint32
			epBuf[0] = currIdx
			cands := h.searchLayerScratch(s, vector, qNorm, qInvNorm, epBuf[:1], 2, lc, false)
			foundOther := false
			for _, c := range cands {
				if c.idx != nodeIdx {
					currIdx = c.idx
					currDist = c.dist
					foundOther = true
					break
				}
			}
			if !foundOther {
				currIdx = nextIdx
				currDist = nextDist
			}
		} else {
			currIdx = nextIdx
			currDist = nextDist
		}
	}

	// Insert into all layers from min(level, entryNode.Level) — actually from level
	// down to 0, matching the original HNSW wiring.
	var epBuf [1]uint32
	epBuf[0] = currIdx
	currNearest := epBuf[:1]

	for lc := level; lc >= 0; lc-- {
		m := h.M
		if lc == 0 {
			m = h.MaxM
		}

		candidates := h.searchLayerScratch(s, vector, qNorm, qInvNorm, currNearest, h.EfConstruction, lc, false)
		capN := min(len(candidates), m)
		nbrsIdx := make([]uint32, 0, capN)
		nbrsStr := make([]string, 0, capN)
		for _, c := range candidates {
			if len(nbrsIdx) == m {
				break
			}
			if c.idx != nodeIdx {
				nbrsIdx = append(nbrsIdx, c.idx)
				nbrsStr = append(nbrsStr, h.idxToNode[c.idx].ID)
			}
		}

		node.nbrIdx[lc] = nbrsIdx
		node.Neighbors[lc] = nbrsStr
		for _, neighborIdx := range nbrsIdx {
			h.linkBackIdx(neighborIdx, nodeIdx, id, lc)
		}

		if len(nbrsIdx) > 0 {
			currNearest = nbrsIdx
		}
	}

	// Update entry point if necessary.
	if level > h.idxToNode[h.entryIdx].Level {
		h.EntryPoint = id
		h.entryIdx = nodeIdx
		h.trackedEntry = id
	}
}

// searchLayerGreedy performs zero-allocation ef=1 greedy descent on a single layer.
// Because distances strictly decrease on every step, it cannot cycle and reaches
// the exact same local minimum as searchLayer(..., ef=1).
func (h *HNSW) searchLayerGreedy(query []float32, qNorm, qInvNorm float32, currIdx uint32, currDist float32, layer int) (uint32, float32) {
	idxToNode := h.idxToNode
	for {
		improved := false
		currNode := idxToNode[currIdx]
		if currNode == nil || layer >= len(currNode.nbrIdx) {
			return currIdx, currDist
		}
		for _, nIdx := range currNode.nbrIdx[layer] {
			nNode := idxToNode[nIdx]
			if nNode == nil {
				continue
			}
			d := h.distToNode(query, qNorm, qInvNorm, nNode)
			if d < currDist {
				currDist = d
				currIdx = nIdx
				improved = true
			}
		}
		if !improved {
			return currIdx, currDist
		}
	}
}

// searchLayerScratch performs a best-first search on a specific layer using
// pooled generation-stamped visited marks and value-slice min/max heaps.
// Returns s.results sorted ascending by distance (closest first).
func (h *HNSW) searchLayerScratch(s *searchScratch, query []float32, qNorm, qInvNorm float32, entryPoints []uint32, ef int, layer int, liveOnly bool) []distItem {
	if ef < 1 {
		ef = 1
	}
	idxToNode := h.idxToNode
	s.resetLayer(len(idxToNode))
	visited := s.visited
	gen := s.gen
	candidates := s.candidates
	results := s.results

	for _, ep := range entryPoints {
		if int(ep) >= len(idxToNode) || idxToNode[ep] == nil || visited[ep] == gen {
			continue
		}
		visited[ep] = gen
		dist := h.distToNode(query, qNorm, qInvNorm, idxToNode[ep])
		item := distItem{idx: ep, dist: dist}
		candidates = minHeapPush(candidates, item)
		if liveOnly && idxToNode[ep].Deleted {
			continue
		}
		if len(results) < ef {
			results = maxHeapPush(results, item)
		} else if dist < results[0].dist {
			maxHeapReplaceTop(results, item)
		}
	}

	for len(candidates) > 0 {
		if len(results) >= ef && candidates[0].dist > results[0].dist {
			break
		}

		var current distItem
		current, candidates = minHeapPop(candidates)
		currentNode := idxToNode[current.idx]
		if currentNode == nil || layer >= len(currentNode.nbrIdx) {
			continue
		}

		for _, nIdx := range currentNode.nbrIdx[layer] {
			if visited[nIdx] == gen {
				continue
			}
			visited[nIdx] = gen
			nNode := idxToNode[nIdx]
			if nNode == nil {
				continue
			}

			dist := h.distToNode(query, qNorm, qInvNorm, nNode)
			if liveOnly && nNode.Deleted {
				// A way through, not a result.
				if len(results) < ef || dist < results[0].dist {
					candidates = minHeapPush(candidates, distItem{idx: nIdx, dist: dist})
				}
				continue
			}
			if len(results) < ef {
				item := distItem{idx: nIdx, dist: dist}
				candidates = minHeapPush(candidates, item)
				results = maxHeapPush(results, item)
			} else if dist < results[0].dist {
				item := distItem{idx: nIdx, dist: dist}
				candidates = minHeapPush(candidates, item)
				maxHeapReplaceTop(results, item)
			}
		}
	}

	slices.SortFunc(results, compareDist)

	s.candidates = candidates[:0]
	s.results = results
	return results
}

func compareDist(a, b distItem) int {
	if a.dist < b.dist {
		return -1
	}
	if a.dist > b.dist {
		return 1
	}
	return 0
}

// liveCountLocked is how many nodes are not deleted. The caller must hold h.mu.
func (h *HNSW) liveCountLocked() int {
	live := 0
	for _, n := range h.levelCounts {
		live += n
	}
	return live
}

// scanLiveScratch is every live node in order of distance from query, found by
// looking at each rather than by walking the graph. The caller must hold h.mu.
func (h *HNSW) scanLiveScratch(s *searchScratch, query []float32, qNorm, qInvNorm float32) []distItem {
	results := s.results[:0]
	for i, node := range h.idxToNode {
		if node == nil || node.Deleted {
			continue
		}
		results = append(results, distItem{idx: uint32(i), dist: h.distToNode(query, qNorm, qInvNorm, node)})
	}
	slices.SortFunc(results, compareDist)
	s.results = results
	return results
}

// linkBackIdx adds the edge neighborIdx→idIdx and keeps the neighbor's list
// bounded, pruning only once it grows a quarter past its limit.
func (h *HNSW) linkBackIdx(neighborIdx, idIdx uint32, id string, layer int) {
	h.addConnectionIdx(neighborIdx, idIdx, id, layer)

	neighborNode := h.idxToNode[neighborIdx]
	if neighborNode == nil {
		return
	}
	maxConn := h.M
	if layer == 0 {
		maxConn = h.MaxM
	}
	if layer >= len(neighborNode.nbrIdx) || len(neighborNode.nbrIdx[layer]) <= maxConn+maxConn/4 {
		return
	}

	var pooledBuf *[]float32
	neighborVec := neighborNode.Vector
	var neighborNorm float32
	neighborInvNorm := neighborNode.invNorm

	if neighborVec == nil && neighborNode.Quantized != nil && h.Quantizer != nil {
		if h.decoder != nil && h.Dim > 0 {
			pooledBuf = decodeBufs.Get().(*[]float32)
			if cap(*pooledBuf) < h.Dim {
				*pooledBuf = make([]float32, h.Dim)
			}
			vec := (*pooledBuf)[:h.Dim]
			if h.decoder.DecodeInto(vec, neighborNode.Quantized) == nil {
				neighborVec = vec
			} else {
				decodeBufs.Put(pooledBuf)
				pooledBuf = nil
			}
		} else {
			neighborVec, _ = h.Quantizer.Decode(neighborNode.Quantized)
		}
		if neighborVec != nil && h.distKind == distCosine {
			neighborNorm = vectorNorm(neighborVec)
			neighborInvNorm = invNormFromNorm(neighborNorm)
		}
	} else if neighborVec != nil && h.distKind == distCosine && neighborInvNorm > 0 {
		neighborNorm = 1.0 / neighborInvNorm
	}

	if neighborVec != nil {
		h.pruneNeighborsLocked(neighborNode, neighborVec, neighborNorm, neighborInvNorm, maxConn, layer)
	}
	if pooledBuf != nil {
		decodeBufs.Put(pooledBuf)
	}
}

// pruneNeighborsLocked trims neighborNode's links on layer down to maxConn closest.
func (h *HNSW) pruneNeighborsLocked(neighborNode *HNSWNode, neighborVec []float32, neighborNorm, neighborInvNorm float32, maxConn, layer int) {
	cands := neighborNode.nbrIdx[layer]
	if len(cands) <= maxConn {
		return
	}

	var stackBuf [64]distItem
	var pairs []distItem
	if len(cands) <= len(stackBuf) {
		pairs = stackBuf[:0]
	} else {
		pairs = make([]distItem, 0, len(cands))
	}

	idxToNode := h.idxToNode
	for _, cIdx := range cands {
		if int(cIdx) >= len(idxToNode) {
			continue
		}
		nNode := idxToNode[cIdx]
		if nNode == nil {
			continue
		}
		d := h.distToNode(neighborVec, neighborNorm, neighborInvNorm, nNode)
		pairs = append(pairs, distItem{idx: cIdx, dist: d})
	}

	slices.SortFunc(pairs, func(a, b distItem) int {
		if a.dist < b.dist {
			return -1
		}
		if a.dist > b.dist {
			return 1
		}
		return 0
	})

	keep := min(maxConn, len(pairs))
	keptIdx := cands[:0]
	keptStr := neighborNode.Neighbors[layer][:0]
	for i := 0; i < keep; i++ {
		ci := pairs[i].idx
		keptIdx = append(keptIdx, ci)
		keptStr = append(keptStr, idxToNode[ci].ID)
	}
	neighborNode.nbrIdx[layer] = keptIdx
	neighborNode.Neighbors[layer] = keptStr
}

// addConnectionIdx adds a connection fromIdx→toIdx (and toID) on layer if not already present.
func (h *HNSW) addConnectionIdx(fromIdx, toIdx uint32, toID string, layer int) {
	if int(fromIdx) >= len(h.idxToNode) {
		return
	}
	fromNode := h.idxToNode[fromIdx]
	if fromNode == nil || layer >= len(fromNode.nbrIdx) {
		return
	}

	for _, existing := range fromNode.nbrIdx[layer] {
		if existing == toIdx {
			return
		}
	}

	fromNode.nbrIdx[layer] = append(fromNode.nbrIdx[layer], toIdx)
	fromNode.Neighbors[layer] = append(fromNode.Neighbors[layer], toID)
}

// Search performs k-NN search
func (h *HNSW) Search(query []float32, k int, ef int) ([]string, []float32) {
	h.mu.RLock()
	if h.needsSyncRLocked() {
		h.mu.RUnlock()
		h.mu.Lock()
		if h.needsSyncRLocked() {
			h.rebuildDenseLocked()
		}
		h.mu.Unlock()
		h.mu.RLock()
	}
	defer h.mu.RUnlock()

	if h.EntryPoint == "" || k <= 0 || h.entryIdx == noEntryIdx || int(h.entryIdx) >= len(h.idxToNode) || h.idxToNode[h.entryIdx] == nil {
		return []string{}, []float32{}
	}

	var qNorm, qInvNorm float32
	if h.distKind == distCosine {
		qNorm = vectorNorm(query)
		qInvNorm = invNormFromNorm(qNorm)
	}

	// Greedy descent from top layer to layer 1.
	entryNode := h.idxToNode[h.entryIdx]
	currIdx := h.entryIdx
	currDist := h.distToNode(query, qNorm, qInvNorm, entryNode)

	for layer := entryNode.Level; layer > 0; layer-- {
		currIdx, currDist = h.searchLayerGreedy(query, qNorm, qInvNorm, currIdx, currDist, layer)
	}

	// Search at layer 0 with ef using pooled scratch.
	s := searchScratchPool.Get().(*searchScratch)
	defer searchScratchPool.Put(s)

	var epBuf [1]uint32
	epBuf[0] = currIdx
	// With deleted nodes about, only live ones may fill the ef results, or a
	// neighbourhood of deleted nodes hides the live ones past it. That walk
	// visits about ef*total/live nodes; once that is more than there are live
	// nodes, scoring each of them is cheaper, and exact.
	var candidates []distItem
	live, total := h.liveCountLocked(), len(h.idxToNode)
	switch {
	case live == total:
		candidates = h.searchLayerScratch(s, query, qNorm, qInvNorm, epBuf[:1], ef, 0, false)
	case int64(live)*int64(live) <= int64(max(ef, 1))*int64(total):
		candidates = h.scanLiveScratch(s, query, qNorm, qInvNorm)
	default:
		candidates = h.searchLayerScratch(s, query, qNorm, qInvNorm, epBuf[:1], ef, 0, true)
	}

	// candidates is already sorted ascending by distance; collect up to k live nodes.
	capOut := min(k, len(candidates))
	ids := make([]string, 0, capOut)
	distances := make([]float32, 0, capOut)

	idxToNode := h.idxToNode
	isEuclid := h.distKind == distEuclidean
	for _, cand := range candidates {
		node := idxToNode[cand.idx]
		if node == nil || node.Deleted {
			continue
		}
		ids = append(ids, node.ID)
		d := cand.dist
		if isEuclid && d < math.MaxFloat32 && !math.IsInf(float64(d), 0) {
			d = float32(math.Sqrt(float64(d)))
		}
		distances = append(distances, d)
		if len(ids) == k {
			break
		}
	}

	return ids, distances
}

// Delete marks a node as deleted (soft delete)
func (h *HNSW) Delete(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.needsSyncRLocked() {
		h.rebuildDenseLocked()
	}
	h.mutations.Add(1)

	node, exists := h.Nodes[id]
	if !exists {
		return errors.New("node not found")
	}
	h.markDeletedLocked(id, node)
	return nil
}

// markDeletedLocked soft-deletes node and moves the entry point off it. The
// caller must hold h.mu.
func (h *HNSW) markDeletedLocked(id string, node *HNSWNode) {
	if !node.Deleted {
		node.Deleted = true
		h.removeLiveLevelLocked(node.Level)
	}

	// If this was the entry point, move it to the highest remaining live node.
	// When no live node remains, leave EntryPoint on this last deleted node.
	if h.EntryPoint == id {
		if nextID, nextIdx := h.highestLiveLocked(); nextID != "" {
			h.EntryPoint = nextID
			h.entryIdx = nextIdx
			h.trackedEntry = nextID
		}
	}
}

// LiveNodeDims returns the id of every node that is not deleted, with the
// dimension of the vector it holds: 0 for a node that keeps only a quantized
// code. A store compares it with its table after loading a snapshot.
func (h *HNSW) LiveNodeDims() map[string]int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]int, len(h.Nodes))
	for id, node := range h.Nodes {
		if !node.Deleted {
			out[id] = len(node.Vector)
		}
	}
	return out
}

// Tombstones is how many nodes are soft-deleted: still in the graph, walked
// by every search, returned by none.
func (h *HNSW) Tombstones() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for _, node := range h.Nodes {
		if node.Deleted {
			n++
		}
	}
	return n
}

// Size returns the number of nodes in the index
func (h *HNSW) Size() int {
	h.mu.RLock()
	defer h.mu.RUnlock()

	count := 0
	for _, node := range h.Nodes {
		if !node.Deleted {
			count++
		}
	}
	return count
}

// Stats returns index statistics
func (h *HNSW) Stats() map[string]interface{} {
	h.mu.RLock()
	defer h.mu.RUnlock()

	totalNodes := len(h.Nodes)
	activeNodes := 0
	totalEdges := 0
	maxLevel := 0

	levelDistribution := make(map[int]int)

	for _, node := range h.Nodes {
		if !node.Deleted {
			activeNodes++
			if node.Level > maxLevel {
				maxLevel = node.Level
			}
			levelDistribution[node.Level]++

			for _, neighbors := range node.Neighbors {
				totalEdges += len(neighbors)
			}
		}
	}

	avgEdges := float64(0)
	if activeNodes > 0 {
		avgEdges = float64(totalEdges) / float64(activeNodes)
	}

	return map[string]interface{}{
		"total_nodes":        totalNodes,
		"active_nodes":       activeNodes,
		"deleted_nodes":      totalNodes - activeNodes,
		"total_edges":        totalEdges,
		"avg_edges_per_node": avgEdges,
		"max_level":          maxLevel,
		"level_distribution": levelDistribution,
		"entry_point":        h.EntryPoint,
		"M":                  h.M,
		"ef_construction":    h.EfConstruction,
	}
}

// Distance functions
//
// Every distance function guards against mismatched dimensions. Vectors of different
// dimensionality are not comparable, and a store can legitimately hold several — an
// embedding model change leaves the old vectors behind, and collections may each
// declare their own size. Incomparable vectors report maximum distance so they
// simply never rank as neighbours.

// comparableDims reports whether two vectors can be compared at all.
func comparableDims(a, b []float32) bool {
	return len(a) == len(b) && len(a) > 0
}

// EuclideanDistance computes Euclidean distance
func EuclideanDistance(a, b []float32) float32 {
	sq := squaredL2Distance(a, b)
	if math.IsInf(float64(sq), 0) {
		return sq
	}
	return float32(math.Sqrt(float64(sq)))
}

// CosineDistance computes cosine distance (1 - cosine similarity)
func CosineDistance(a, b []float32) float32 {
	if !comparableDims(a, b) {
		return 1.0
	}
	n := len(a)
	_ = a[n-1]
	_ = b[n-1]
	var dot0, dot1, dot2, dot3 float32
	var na0, na1, na2, na3 float32
	var nb0, nb1, nb2, nb3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		a0, a1, a2, a3 := a[i], a[i+1], a[i+2], a[i+3]
		b0, b1, b2, b3 := b[i], b[i+1], b[i+2], b[i+3]
		dot0 += a0 * b0
		dot1 += a1 * b1
		dot2 += a2 * b2
		dot3 += a3 * b3
		na0 += a0 * a0
		na1 += a1 * a1
		na2 += a2 * a2
		na3 += a3 * a3
		nb0 += b0 * b0
		nb1 += b1 * b1
		nb2 += b2 * b2
		nb3 += b3 * b3
	}
	dotProduct := (dot0 + dot1) + (dot2 + dot3)
	normA := (na0 + na1) + (na2 + na3)
	normB := (nb0 + nb1) + (nb2 + nb3)
	for ; i < n; i++ {
		ai, bi := a[i], b[i]
		dotProduct += ai * bi
		normA += ai * ai
		normB += bi * bi
	}

	if normA == 0 || normB == 0 {
		return 1.0
	}

	similarity := dotProduct / (float32(math.Sqrt(float64(normA))) * float32(math.Sqrt(float64(normB))))
	return 1.0 - similarity
}

// DotProductDistance computes negative dot product (for similarity)
func DotProductDistance(a, b []float32) float32 {
	if !comparableDims(a, b) {
		return float32(math.Inf(1))
	}
	return -dotProduct(a, b) // Negative so smaller is better
}

// InsertBatch inserts multiple vectors into the index efficiently.
// This is faster than calling Insert multiple times as it avoids repeated lock/unlock overhead.
func (h *HNSW) InsertBatch(vectors []struct {
	ID     string
	Vector []float32
}) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.needsSyncRLocked() {
		h.rebuildDenseLocked()
	}
	// Validate before changing the graph: rebuild callers retry entries one at
	// a time when a batch fails, so no partial batch should precede that fallback.
	dim := h.Dim
	for _, v := range vectors {
		if len(v.Vector) == 0 {
			return fmt.Errorf("vector for node %s is empty", v.ID)
		}
		if dim == 0 {
			dim = len(v.Vector)
		} else if len(v.Vector) != dim {
			return fmt.Errorf("vector for node %s has %d dimensions, index holds %d", v.ID, len(v.Vector), dim)
		}
	}
	h.Dim = dim
	h.mutations.Add(1)

	s := searchScratchPool.Get().(*searchScratch)
	defer searchScratchPool.Put(s)

	for _, v := range vectors {
		level := h.droppedLevelLocked(v.ID)
		exists, reusedIdx, hasReused := h.liveNodeExistsLocked(v.ID)
		if exists {
			continue // Skip duplicates
		}
		h.placeNodeLocked(v.ID, v.Vector, level, reusedIdx, hasReused, s)
	}

	return nil
}

// VectorIndex interface compatibility methods

// SearchVectorIndex provides VectorIndex-compatible search with default ef
func (h *HNSW) SearchVectorIndex(query []float32, k int) ([]string, []float32) {
	// Use a reasonable default ef value
	ef := 50
	if ef < k {
		ef = k * 2
	}
	return h.Search(query, k, ef)
}

// InsertBatchParallel inserts vectors as InsertBatch does; numWorkers is ignored.
func (h *HNSW) InsertBatchParallel(vectors []struct {
	ID     string
	Vector []float32
}, numWorkers int) error {
	return h.InsertBatch(vectors)
}
