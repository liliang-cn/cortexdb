package index

import (
	"math"
	"sync"
)

// distItem is a value-type candidate stored directly inside HNSW heaps
// without pointer indirection or container/heap interface boxing.
type distItem struct {
	idx  uint32
	dist float32
}

// searchScratch holds per-search/per-insert reusable buffers pooled via
// searchScratchPool so searchLayer performs zero map or heap allocations.
type searchScratch struct {
	visited    []uint32
	gen        uint32
	candidates []distItem // min-heap (smallest dist at index 0)
	results    []distItem // max-heap (largest dist at index 0)
}

var searchScratchPool = sync.Pool{
	New: func() any {
		return &searchScratch{
			visited:    make([]uint32, 1024),
			candidates: make([]distItem, 0, 128),
			results:    make([]distItem, 0, 128),
		}
	},
}

// resetLayer prepares scratch for a layer search over at most numNodes dense
// node indices. Advancing the generation counter clears visited in O(1).
func (s *searchScratch) resetLayer(numNodes int) {
	if len(s.visited) < numNodes {
		newCap := numNodes
		if doubled := len(s.visited) * 2; doubled > newCap {
			newCap = doubled
		}
		if newCap < 256 {
			newCap = 256
		}
		s.visited = make([]uint32, newCap)
		s.gen = 1
	} else {
		s.gen++
		if s.gen == 0 {
			clear(s.visited)
			s.gen = 1
		}
	}
	s.candidates = s.candidates[:0]
	s.results = s.results[:0]
}

// minHeapPush pushes item onto a min-heap ordered by smallest dist at [0].
func minHeapPush(h []distItem, item distItem) []distItem {
	h = append(h, item)
	i := len(h) - 1
	for i > 0 {
		p := (i - 1) >> 1
		if h[p].dist <= item.dist {
			break
		}
		h[i] = h[p]
		i = p
	}
	h[i] = item
	return h
}

// minHeapPop removes and returns the smallest-dist item from a non-empty min-heap.
func minHeapPop(h []distItem) (distItem, []distItem) {
	top := h[0]
	n := len(h) - 1
	last := h[n]
	h = h[:n]
	if n > 0 {
		i := 0
		for {
			l := (i << 1) + 1
			if l >= n {
				break
			}
			c := l
			if r := l + 1; r < n && h[r].dist < h[l].dist {
				c = r
			}
			if last.dist <= h[c].dist {
				break
			}
			h[i] = h[c]
			i = c
		}
		h[i] = last
	}
	return top, h
}

// maxHeapPush pushes item onto a max-heap ordered by largest dist at [0].
func maxHeapPush(h []distItem, item distItem) []distItem {
	h = append(h, item)
	i := len(h) - 1
	for i > 0 {
		p := (i - 1) >> 1
		if h[p].dist >= item.dist {
			break
		}
		h[i] = h[p]
		i = p
	}
	h[i] = item
	return h
}

// maxHeapReplaceTop replaces the largest element at [0] in a non-empty max-heap
// and restores the heap property in a single sift-down.
func maxHeapReplaceTop(h []distItem, item distItem) {
	n := len(h)
	i := 0
	for {
		l := (i << 1) + 1
		if l >= n {
			break
		}
		c := l
		if r := l + 1; r < n && h[r].dist > h[l].dist {
			c = r
		}
		if item.dist >= h[c].dist {
			break
		}
		h[i] = h[c]
		i = c
	}
	h[i] = item
}

// vectorNorm computes the L2 norm of v.
func vectorNorm(v []float32) float32 {
	n := len(v)
	if n == 0 {
		return 0
	}
	_ = v[n-1]
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		v0, v1, v2, v3 := v[i], v[i+1], v[i+2], v[i+3]
		s0 += v0 * v0
		s1 += v1 * v1
		s2 += v2 * v2
		s3 += v3 * v3
	}
	sum := (s0 + s1) + (s2 + s3)
	for ; i < n; i++ {
		x := v[i]
		sum += x * x
	}
	return float32(math.Sqrt(float64(sum)))
}

// invNormFromNorm returns 1/norm when norm > 0, or 0 for zero vectors.
func invNormFromNorm(norm float32) float32 {
	if norm == 0 {
		return 0
	}
	return 1.0 / norm
}

// dotProduct computes the inner product of equal-length non-empty vectors.
func dotProduct(a, b []float32) float32 {
	n := len(a)
	_ = a[n-1]
	_ = b[n-1]
	var d0, d1, d2, d3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		d0 += a[i] * b[i]
		d1 += a[i+1] * b[i+1]
		d2 += a[i+2] * b[i+2]
		d3 += a[i+3] * b[i+3]
	}
	dot := (d0 + d1) + (d2 + d3)
	for ; i < n; i++ {
		dot += a[i] * b[i]
	}
	return dot
}

// squaredL2Distance computes ||a - b||_2^2, or +Inf on mismatched/empty dimensions.
func squaredL2Distance(a, b []float32) float32 {
	if !comparableDims(a, b) {
		return float32(math.Inf(1))
	}
	n := len(a)
	_ = a[n-1]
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

// CosineDistanceWithNorm computes cosine distance (1 - cosine similarity) using
// precomputed L2 norms normA = ||a||_2 and normB = ||b||_2.
func CosineDistanceWithNorm(a []float32, normA float32, b []float32, normB float32) float32 {
	if !comparableDims(a, b) || normA == 0 || normB == 0 {
		return 1.0
	}
	return 1.0 - dotProduct(a, b)/(normA*normB)
}

// cosineDistanceWithInvNorm computes cosine distance using cached inverse L2 norms
// (1/||a||_2 and 1/||b||_2), associating the multiplies as (dot*invNormA)*invNormB
// so small non-zero vectors do not overflow float32 when invNormA*invNormB > MaxFloat32.
func cosineDistanceWithInvNorm(a []float32, invNormA float32, b []float32, invNormB float32) float32 {
	if !comparableDims(a, b) || invNormA == 0 || invNormB == 0 {
		return 1.0
	}
	return 1.0 - (dotProduct(a, b)*invNormA)*invNormB
}

// cosineDistanceWithQueryNorm computes cosine distance when only query's norm is known.
func cosineDistanceWithQueryNorm(query []float32, queryNorm float32, b []float32) float32 {
	if !comparableDims(query, b) || queryNorm == 0 {
		return 1.0
	}
	n := len(query)
	_ = query[n-1]
	_ = b[n-1]
	var dot0, dot1, dot2, dot3 float32
	var nb0, nb1, nb2, nb3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		b0, b1, b2, b3 := b[i], b[i+1], b[i+2], b[i+3]
		dot0 += query[i] * b0
		dot1 += query[i+1] * b1
		dot2 += query[i+2] * b2
		dot3 += query[i+3] * b3
		nb0 += b0 * b0
		nb1 += b1 * b1
		nb2 += b2 * b2
		nb3 += b3 * b3
	}
	dot := (dot0 + dot1) + (dot2 + dot3)
	nb := (nb0 + nb1) + (nb2 + nb3)
	for ; i < n; i++ {
		bi := b[i]
		dot += query[i] * bi
		nb += bi * bi
	}
	if nb == 0 {
		return 1.0
	}
	return 1.0 - dot/(queryNorm*float32(math.Sqrt(float64(nb))))
}
