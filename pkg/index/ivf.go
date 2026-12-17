// Package index provides advanced indexing structures for vector search
package index

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
)

// IVFIndex implements Inverted File Index for partitioned vector search
type IVFIndex struct {
	NCentroids int         // Number of cluster centroids
	Dimension  int         // Vector dimension
	Centroids  [][]float32 // Cluster centroids
	Invlists   [][]int     // Inverted lists (vector indices per cluster)
	Vectors    [][]float32 // Original vectors (optional, for reranking)
	IDs        []string    // Vector IDs
	Trained    bool
	NProbe     int // Number of clusters to search
	mu         sync.RWMutex
	idPos      map[string]int // lookup cache for IDs -> vector index
	vecCluster []int          // cluster index per vector index for O(cluster_size) Delete/replace

	// mutations counts every change, as HNSW's does.
	mutations atomic.Uint64
}

// Mutations reports how many times the index has been changed since it was
// created. It only ever grows; Load does not reset it.
func (ivf *IVFIndex) Mutations() uint64 { return ivf.mutations.Load() }

// NewIVFIndex creates a new IVF index
func NewIVFIndex(dimension, nCentroids int) *IVFIndex {
	return &IVFIndex{
		NCentroids: nCentroids,
		Dimension:  dimension,
		NProbe:     min(nCentroids, 10), // Default: search 10 clusters
		Invlists:   make([][]int, nCentroids),
		IDs:        []string{},
		Vectors:    [][]float32{},
	}
}

// Save serializes the index to a writer
func (ivf *IVFIndex) Save(w io.Writer) error {
	ivf.mu.RLock()
	defer ivf.mu.RUnlock()

	enc := gob.NewEncoder(w)

	// Encode parameters
	if err := enc.Encode(ivf.NCentroids); err != nil {
		return err
	}
	if err := enc.Encode(ivf.Dimension); err != nil {
		return err
	}
	if err := enc.Encode(ivf.NProbe); err != nil {
		return err
	}
	if err := enc.Encode(ivf.Trained); err != nil {
		return err
	}

	// Encode data
	if err := enc.Encode(ivf.Centroids); err != nil {
		return err
	}
	if err := enc.Encode(ivf.Invlists); err != nil {
		return err
	}
	if err := enc.Encode(ivf.IDs); err != nil {
		return err
	}

	// Note: We encode vectors too to enable fast startup without SQL scan
	if err := enc.Encode(ivf.Vectors); err != nil {
		return err
	}

	return nil
}

// Load deserializes the index from a reader. The snapshot is decoded and
// checked before anything is replaced, so a truncated or inconsistent one
// leaves the index as it was.
func (ivf *IVFIndex) Load(r io.Reader) error {
	ivf.mu.Lock()
	defer ivf.mu.Unlock()

	dec := gob.NewDecoder(r)

	var (
		nCentroids, dimension, nProbe int
		trained                       bool
		centroids                     [][]float32
		invlists                      [][]int
		ids                           []string
		vectors                       [][]float32
	)

	// Decode parameters
	if err := dec.Decode(&nCentroids); err != nil {
		return err
	}
	if err := dec.Decode(&dimension); err != nil {
		return err
	}
	if err := dec.Decode(&nProbe); err != nil {
		return err
	}
	if err := dec.Decode(&trained); err != nil {
		return err
	}

	// Decode data
	if err := dec.Decode(&centroids); err != nil {
		return err
	}
	if err := dec.Decode(&invlists); err != nil {
		return err
	}
	if err := dec.Decode(&ids); err != nil {
		return err
	}
	if err := dec.Decode(&vectors); err != nil {
		return err
	}

	// Search indexes these slices by each other, so they must agree.
	if len(invlists) != nCentroids {
		return fmt.Errorf("IVF snapshot has %d inverted lists for %d centroids", len(invlists), nCentroids)
	}
	if len(vectors) != len(ids) {
		return fmt.Errorf("IVF snapshot has %d vectors for %d ids", len(vectors), len(ids))
	}
	if trained {
		if len(centroids) != nCentroids {
			return fmt.Errorf("IVF snapshot has %d centroids, expected %d", len(centroids), nCentroids)
		}
		for i, c := range centroids {
			if len(c) != dimension {
				return fmt.Errorf("IVF snapshot centroid %d has dimension %d, expected %d", i, len(c), dimension)
			}
		}
	}
	vecCluster := make([]int, len(ids))
	for i := range vecCluster {
		vecCluster[i] = -1
	}
	for i, list := range invlists {
		for _, idx := range list {
			if idx < 0 || idx >= len(vectors) {
				return fmt.Errorf("IVF snapshot list %d refers to vector %d of %d", i, idx, len(vectors))
			}
			vecCluster[idx] = i
		}
	}
	idPos := make(map[string]int, len(ids))
	for i, id := range ids {
		idPos[id] = i
	}

	ivf.NCentroids = nCentroids
	ivf.Dimension = dimension
	ivf.NProbe = nProbe
	ivf.Trained = trained
	ivf.Centroids = centroids
	ivf.Invlists = invlists
	ivf.IDs = ids
	ivf.Vectors = vectors
	ivf.idPos = idPos
	ivf.vecCluster = vecCluster

	return nil
}

// Train learns cluster centroids from training data
func (ivf *IVFIndex) Train(vectors [][]float32) error {
	ivf.mu.RLock()
	nCentroids := ivf.NCentroids
	dim := ivf.Dimension
	ivf.mu.RUnlock()

	if len(vectors) < nCentroids {
		return fmt.Errorf("need at least %d vectors for training, got %d", nCentroids, len(vectors))
	}

	for i, v := range vectors {
		if len(v) != dim {
			return fmt.Errorf("training vector %d dimension %d doesn't match index dimension %d", i, len(v), dim)
		}
	}

	// Run k-means to find centroids outside the write lock.
	centroids, err := kMeansIVF(vectors, nCentroids, 20)
	if err != nil {
		return fmt.Errorf("k-means training failed: %w", err)
	}

	ivf.mutations.Add(1)
	ivf.mu.Lock()
	defer ivf.mu.Unlock()

	ivf.Centroids = centroids
	ivf.Trained = true

	// Initialize inverted lists
	if len(ivf.Invlists) != len(centroids) {
		ivf.Invlists = make([][]int, len(centroids))
	}
	for i := range ivf.Invlists {
		ivf.Invlists[i] = []int{}
	}
	// Reset vecCluster so ensureMetaLocked re-initializes existing entries to -1
	// and re-adding an existing ID appends it into the new Invlists.
	ivf.vecCluster = nil

	return nil
}

// ensureMetaLocked ensures idPos and vecCluster match IDs and Invlists.
// The caller must hold ivf.mu.Lock.
func (ivf *IVFIndex) ensureMetaLocked() {
	if ivf.idPos == nil || len(ivf.idPos) != len(ivf.IDs) {
		ivf.idPos = make(map[string]int, len(ivf.IDs))
		for i, storedID := range ivf.IDs {
			ivf.idPos[storedID] = i
		}
	}
	if len(ivf.vecCluster) != len(ivf.IDs) {
		ivf.vecCluster = make([]int, len(ivf.IDs))
		for i := range ivf.vecCluster {
			ivf.vecCluster[i] = -1
		}
		for c, list := range ivf.Invlists {
			for _, idx := range list {
				if idx >= 0 && idx < len(ivf.vecCluster) {
					ivf.vecCluster[idx] = c
				}
			}
		}
	}
}

func removeFromIntSlice(list []int, target int) []int {
	for i, v := range list {
		if v == target {
			last := len(list) - 1
			list[i] = list[last]
			return list[:last]
		}
	}
	return list
}

func replaceInIntSlice(list []int, oldVal, newVal int) {
	for i, v := range list {
		if v == oldVal {
			list[i] = newVal
			return
		}
	}
}

// Add adds a vector to the index
func (ivf *IVFIndex) Add(id string, vector []float32) error {
	ivf.mutations.Add(1)
	ivf.mu.Lock()
	defer ivf.mu.Unlock()

	if !ivf.Trained {
		return errors.New("index not trained")
	}

	if len(vector) != ivf.Dimension {
		return fmt.Errorf("vector dimension %d doesn't match index dimension %d", len(vector), ivf.Dimension)
	}

	// Find nearest centroid (using squared L2 distance).
	centroidIdx := ivf.findNearestCentroid(vector)

	ivf.ensureMetaLocked()

	// An ID that is already indexed is replaced in place: appending a second
	// entry would leave the old vector searchable and Delete would only remove one.
	if existing, ok := ivf.idPos[id]; ok {
		oldCluster := ivf.vecCluster[existing]
		if oldCluster != centroidIdx {
			if oldCluster >= 0 && oldCluster < len(ivf.Invlists) {
				ivf.Invlists[oldCluster] = removeFromIntSlice(ivf.Invlists[oldCluster], existing)
			}
			ivf.Invlists[centroidIdx] = append(ivf.Invlists[centroidIdx], existing)
			ivf.vecCluster[existing] = centroidIdx
		}
		ivf.Vectors[existing] = vector
		return nil
	}

	// Add to inverted list
	vectorIdx := len(ivf.Vectors)
	ivf.Invlists[centroidIdx] = append(ivf.Invlists[centroidIdx], vectorIdx)

	// Store vector, ID, and cluster assignment
	ivf.Vectors = append(ivf.Vectors, vector)
	ivf.IDs = append(ivf.IDs, id)
	ivf.vecCluster = append(ivf.vecCluster, centroidIdx)
	ivf.idPos[id] = vectorIdx

	return nil
}

type ivfCand struct {
	idx    int
	distSq float32
}

func ivfMaxHeapPush(h []ivfCand, item ivfCand) []ivfCand {
	h = append(h, item)
	i := len(h) - 1
	for i > 0 {
		p := (i - 1) >> 1
		if h[p].distSq >= item.distSq {
			break
		}
		h[i] = h[p]
		i = p
	}
	h[i] = item
	return h
}

func ivfMaxHeapReplaceTop(h []ivfCand, item ivfCand) {
	n := len(h)
	i := 0
	for {
		l := (i << 1) + 1
		if l >= n {
			break
		}
		c := l
		if r := l + 1; r < n && h[r].distSq > h[l].distSq {
			c = r
		}
		if item.distSq >= h[c].distSq {
			break
		}
		h[i] = h[c]
		i = c
	}
	h[i] = item
}

// Search performs approximate nearest neighbor search
func (ivf *IVFIndex) Search(query []float32, k int) ([]string, []float32, error) {
	ivf.mu.RLock()
	defer ivf.mu.RUnlock()

	if !ivf.Trained {
		return nil, nil, errors.New("index not trained")
	}

	if len(query) != ivf.Dimension {
		return nil, nil, fmt.Errorf("query dimension %d doesn't match index dimension %d", len(query), ivf.Dimension)
	}

	nprobe := min(ivf.NProbe, ivf.NCentroids)
	if k <= 0 || nprobe <= 0 || len(ivf.Vectors) == 0 {
		return []string{}, []float32{}, nil
	}

	topCap := min(k, len(ivf.Vectors))
	top := make([]ivfCand, 0, topCap)
	vectors := ivf.Vectors

	scanCluster := func(centroidIdx int) {
		for _, vectorIdx := range ivf.Invlists[centroidIdx] {
			dSq := squaredEuclideanIVF(query, vectors[vectorIdx])
			if len(top) < k {
				top = ivfMaxHeapPush(top, ivfCand{idx: vectorIdx, distSq: dSq})
			} else if dSq < top[0].distSq {
				ivfMaxHeapReplaceTop(top, ivfCand{idx: vectorIdx, distSq: dSq})
			}
		}
	}

	if nprobe == ivf.NCentroids {
		for c := 0; c < ivf.NCentroids; c++ {
			scanCluster(c)
		}
	} else {
		// Select nprobe nearest centroids using a bounded max-heap on squared L2 distance.
		var stackBuf [32]ivfCand
		var probeHeap []ivfCand
		if nprobe <= len(stackBuf) {
			probeHeap = stackBuf[:0]
		} else {
			probeHeap = make([]ivfCand, 0, nprobe)
		}
		for i, centroid := range ivf.Centroids {
			dSq := squaredEuclideanIVF(query, centroid)
			if len(probeHeap) < nprobe {
				probeHeap = ivfMaxHeapPush(probeHeap, ivfCand{idx: i, distSq: dSq})
			} else if dSq < probeHeap[0].distSq {
				ivfMaxHeapReplaceTop(probeHeap, ivfCand{idx: i, distSq: dSq})
			}
		}
		for _, c := range probeHeap {
			scanCluster(c.idx)
		}
	}

	slices.SortFunc(top, func(a, b ivfCand) int {
		if a.distSq < b.distSq {
			return -1
		}
		if a.distSq > b.distSq {
			return 1
		}
		return 0
	})

	ids := make([]string, len(top))
	distances := make([]float32, len(top))
	for i, cand := range top {
		ids[i] = ivf.IDs[cand.idx]
		distances[i] = float32(math.Sqrt(float64(cand.distSq)))
	}

	return ids, distances, nil
}

// SetNProbe sets the number of clusters to search
func (ivf *IVFIndex) SetNProbe(nprobe int) {
	ivf.mu.Lock()
	defer ivf.mu.Unlock()
	ivf.NProbe = min(nprobe, ivf.NCentroids)
}

// findNearestCentroid finds the nearest cluster centroid for a vector using squared L2.
func (ivf *IVFIndex) findNearestCentroid(vector []float32) int {
	minDistSq := float32(math.MaxFloat32)
	minIdx := 0

	for i, centroid := range ivf.Centroids {
		dSq := squaredEuclideanIVF(vector, centroid)
		if dSq < minDistSq {
			minDistSq = dSq
			minIdx = i
		}
	}

	return minIdx
}

// Stats returns index statistics
func (ivf *IVFIndex) Stats() map[string]interface{} {
	ivf.mu.RLock()
	defer ivf.mu.RUnlock()

	stats := map[string]interface{}{
		"ncentroids": ivf.NCentroids,
		"dimension":  ivf.Dimension,
		"nvectors":   len(ivf.Vectors),
		"nprobe":     ivf.NProbe,
		"trained":    ivf.Trained,
	}

	// Cluster size distribution
	clusterSizes := make([]int, ivf.NCentroids)
	for i, invlist := range ivf.Invlists {
		clusterSizes[i] = len(invlist)
	}

	// Find min, max, avg cluster size
	if len(clusterSizes) > 0 {
		minSize, maxSize := clusterSizes[0], clusterSizes[0]
		totalSize := 0
		for _, size := range clusterSizes {
			if size < minSize {
				minSize = size
			}
			if size > maxSize {
				maxSize = size
			}
			totalSize += size
		}

		stats["min_cluster_size"] = minSize
		stats["max_cluster_size"] = maxSize
		stats["avg_cluster_size"] = float64(totalSize) / float64(len(clusterSizes))
	}

	return stats
}

// Clear removes all vectors from the index
func (ivf *IVFIndex) Clear() {
	ivf.mutations.Add(1)
	ivf.mu.Lock()
	defer ivf.mu.Unlock()

	for i := range ivf.Invlists {
		ivf.Invlists[i] = []int{}
	}
	ivf.Vectors = [][]float32{}
	ivf.IDs = []string{}
	ivf.vecCluster = nil
	ivf.idPos = nil
}

// kMeansIVF performs k-means clustering for IVF with O(N·K·D) k-means++
// initialization and squared L2 distance assignment.
func kMeansIVF(vectors [][]float32, k int, maxIters int) ([][]float32, error) {
	if len(vectors) < k {
		return nil, fmt.Errorf("need at least %d vectors, got %d", k, len(vectors))
	}
	if k <= 0 {
		return [][]float32{}, nil
	}

	dim := len(vectors[0])
	centroids := make([][]float32, k)

	// Choose first centroid randomly.
	centroids[0] = make([]float32, dim)
	copy(centroids[0], vectors[rand.Intn(len(vectors))])

	// O(N·K·D) k-means++ initialization: maintain minDistSq[j] = min_{c < i} ||x_j - c||^2
	// and update each point only against the newly chosen centroid.
	if k > 1 {
		minDistSq := make([]float32, len(vectors))
		totalDist := 0.0
		c0 := centroids[0]
		for j, vec := range vectors {
			dSq := squaredEuclideanIVF(vec, c0)
			minDistSq[j] = dSq
			totalDist += float64(dSq)
		}

		for i := 1; i < k; i++ {
			chosen := len(vectors) - 1
			if totalDist > 0 {
				r := rand.Float64() * totalDist
				cumSum := 0.0
				for j, dSq := range minDistSq {
					cumSum += float64(dSq)
					if cumSum >= r {
						chosen = j
						break
					}
				}
			} else {
				chosen = rand.Intn(len(vectors))
			}

			ci := make([]float32, dim)
			copy(ci, vectors[chosen])
			centroids[i] = ci

			if i+1 < k {
				totalDist = 0.0
				for j, vec := range vectors {
					dSq := squaredEuclideanIVF(vec, ci)
					if dSq < minDistSq[j] {
						minDistSq[j] = dSq
					}
					totalDist += float64(minDistSq[j])
				}
			}
		}
	}

	// Run k-means iterations using squared L2 distance.
	assignments := make([]int, len(vectors))
	for i := range assignments {
		assignments[i] = -1
	}
	counts := make([]int, k)

	for iter := 0; iter < maxIters; iter++ {
		changed := false
		for i, vec := range vectors {
			minDistSq := float32(math.MaxFloat32)
			minIdx := 0

			for j, centroid := range centroids {
				dSq := squaredEuclideanIVF(vec, centroid)
				if dSq < minDistSq {
					minDistSq = dSq
					minIdx = j
				}
			}

			if assignments[i] != minIdx {
				changed = true
				assignments[i] = minIdx
			}
		}

		if !changed {
			break
		}

		// Update centroids in place without reallocating per iteration.
		clear(counts)
		for i := range centroids {
			clear(centroids[i])
		}

		for i, vec := range vectors {
			cluster := assignments[i]
			counts[cluster]++
			c := centroids[cluster]
			for j := 0; j < dim; j++ {
				c[j] += vec[j]
			}
		}

		for i, c := range centroids {
			if counts[i] > 0 {
				invCount := 1.0 / float32(counts[i])
				for j := 0; j < dim; j++ {
					c[j] *= invCount
				}
			}
		}
	}

	return centroids, nil
}

// squaredEuclideanIVF computes ||a - b||_2^2 for equal-length vectors.
func squaredEuclideanIVF(a, b []float32) float32 {
	n := len(a)
	if n == 0 {
		return 0
	}
	_ = b[n-1]
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		d0 := a[i] - b[i]
		d1 := a[i+1] - b[i+1]
		d2 := a[i+2] - b[i+2]
		d3 := a[i+3] - b[i+3]
		s0 += d0 * d0
		s1 += d1 * d1
		s2 += d2 * d2
		s3 += d3 * d3
	}
	sum := (s0 + s1) + (s2 + s3)
	for ; i < n; i++ {
		d := a[i] - b[i]
		sum += d * d
	}
	return sum
}

// euclideanDistanceIVF computes Euclidean distance
func euclideanDistanceIVF(a, b []float32) float32 {
	return float32(math.Sqrt(float64(squaredEuclideanIVF(a, b))))
}

// min returns the minimum of two integers
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Delete removes a vector from the index in O(cluster_size) time by swapping
// the last vector into the removed slot and updating only the affected cluster lists.
func (ivf *IVFIndex) Delete(id string) error {
	ivf.mutations.Add(1)
	ivf.mu.Lock()
	defer ivf.mu.Unlock()

	if !ivf.Trained {
		return errors.New("index not trained")
	}

	ivf.ensureMetaLocked()

	vectorIndex, ok := ivf.idPos[id]
	if !ok {
		return errors.New("vector not found")
	}

	last := len(ivf.IDs) - 1
	delCluster := ivf.vecCluster[vectorIndex]
	if delCluster >= 0 && delCluster < len(ivf.Invlists) {
		ivf.Invlists[delCluster] = removeFromIntSlice(ivf.Invlists[delCluster], vectorIndex)
	}

	if vectorIndex != last {
		lastID := ivf.IDs[last]
		lastCluster := ivf.vecCluster[last]
		ivf.IDs[vectorIndex] = lastID
		ivf.Vectors[vectorIndex] = ivf.Vectors[last]
		ivf.vecCluster[vectorIndex] = lastCluster
		ivf.idPos[lastID] = vectorIndex
		if lastCluster >= 0 && lastCluster < len(ivf.Invlists) {
			replaceInIntSlice(ivf.Invlists[lastCluster], last, vectorIndex)
		}
	}

	ivf.IDs[last] = ""
	ivf.IDs = ivf.IDs[:last]
	ivf.Vectors[last] = nil
	ivf.Vectors = ivf.Vectors[:last]
	ivf.vecCluster = ivf.vecCluster[:last]
	delete(ivf.idPos, id)

	return nil
}

// IDDims returns every id the index holds with its vector's dimension. A
// store compares it with its table after loading a snapshot.
func (ivf *IVFIndex) IDDims() map[string]int {
	ivf.mu.RLock()
	defer ivf.mu.RUnlock()
	out := make(map[string]int, len(ivf.IDs))
	for i, id := range ivf.IDs {
		dim := 0
		if i < len(ivf.Vectors) {
			dim = len(ivf.Vectors[i])
		}
		out[id] = dim
	}
	return out
}

// Size returns the number of vectors in the index
func (ivf *IVFIndex) Size() int {
	ivf.mu.RLock()
	defer ivf.mu.RUnlock()

	return len(ivf.Vectors)
}
