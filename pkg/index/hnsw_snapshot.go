package index

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
)

// hnswBinaryMagic identifies the compact flat binary HNSW snapshot format.
// Snapshots without this 8-byte prefix are decoded with the legacy gob format.
var hnswBinaryMagic = [8]byte{'C', 'H', 'N', 'S', 'W', '1', 0, 0}

const (
	hnswFlagDeleted   byte = 1 << 0
	hnswFlagVector    byte = 1 << 1
	hnswFlagQuantized byte = 1 << 2

	hnswMissingNeighbor uint32 = math.MaxUint32
)

// Save serializes the index to a writer in a compact flat binary format.
// Serialization into the output buffer happens under a read lock, which is
// released before writing to w so slow I/O does not block concurrent searches
// or writes.
func (h *HNSW) Save(w io.Writer) error {
	buf := h.marshalBinary()
	n, err := w.Write(buf)
	if err != nil {
		return err
	}
	if n != len(buf) {
		return io.ErrShortWrite
	}
	return nil
}

// marshalBinary snapshots the graph into a contiguous binary buffer under h.mu.RLock.
func (h *HNSW) marshalBinary() []byte {
	h.mu.RLock()
	defer h.mu.RUnlock()

	var nodes []*HNSWNode
	var tmpIdx map[string]uint32
	denseFast := !h.needsSyncRLocked() && len(h.idxToNode) == len(h.Nodes)
	if denseFast {
		for _, node := range h.idxToNode {
			if node == nil {
				denseFast = false
				break
			}
		}
	}
	if denseFast {
		nodes = h.idxToNode
	} else {
		nodes = make([]*HNSWNode, 0, len(h.Nodes))
		tmpIdx = make(map[string]uint32, len(h.Nodes))
		for _, node := range h.Nodes {
			if node == nil {
				continue
			}
			tmpIdx[node.ID] = uint32(len(nodes))
			nodes = append(nodes, node)
		}
	}

	// Pre-compute exact serialized size to perform a single allocation.
	size := len(hnswBinaryMagic) + 4*5 + len(h.EntryPoint)
	for _, node := range nodes {
		// IDLen + ID + flags(1) + level(4) + numLayers(4)
		size += 4 + len(node.ID) + 1 + 4 + 4
		if node.Vector != nil {
			size += 4 + 4*len(node.Vector)
		}
		if node.Quantized != nil {
			size += 4 + len(node.Quantized)
		}
		for _, links := range node.Neighbors {
			size += 4 + 4*len(links)
		}
	}

	buf := make([]byte, size)
	pos := 0

	copy(buf[pos:], hnswBinaryMagic[:])
	pos += len(hnswBinaryMagic)

	binary.LittleEndian.PutUint32(buf[pos:], uint32(int32(h.M)))
	pos += 4
	binary.LittleEndian.PutUint32(buf[pos:], uint32(int32(h.EfConstruction)))
	pos += 4
	binary.LittleEndian.PutUint32(buf[pos:], uint32(int32(h.Dim)))
	pos += 4
	binary.LittleEndian.PutUint32(buf[pos:], uint32(len(nodes)))
	pos += 4
	binary.LittleEndian.PutUint32(buf[pos:], uint32(len(h.EntryPoint)))
	pos += 4
	pos += copy(buf[pos:], h.EntryPoint)

	for _, node := range nodes {
		binary.LittleEndian.PutUint32(buf[pos:], uint32(len(node.ID)))
		pos += 4
		pos += copy(buf[pos:], node.ID)

		var flags byte
		if node.Deleted {
			flags |= hnswFlagDeleted
		}
		if node.Vector != nil {
			flags |= hnswFlagVector
		}
		if node.Quantized != nil {
			flags |= hnswFlagQuantized
		}
		buf[pos] = flags
		pos++

		binary.LittleEndian.PutUint32(buf[pos:], uint32(int32(node.Level)))
		pos += 4

		if node.Vector != nil {
			binary.LittleEndian.PutUint32(buf[pos:], uint32(len(node.Vector)))
			pos += 4
			for _, v := range node.Vector {
				binary.LittleEndian.PutUint32(buf[pos:], math.Float32bits(v))
				pos += 4
			}
		}

		if node.Quantized != nil {
			binary.LittleEndian.PutUint32(buf[pos:], uint32(len(node.Quantized)))
			pos += 4
			pos += copy(buf[pos:], node.Quantized)
		}

		binary.LittleEndian.PutUint32(buf[pos:], uint32(len(node.Neighbors)))
		pos += 4

		for layer, links := range node.Neighbors {
			binary.LittleEndian.PutUint32(buf[pos:], uint32(len(links)))
			pos += 4

			var nbrLayer []uint32
			if denseFast && layer < len(node.nbrIdx) {
				nbrLayer = node.nbrIdx[layer]
			}
			for k, nbID := range links {
				target := hnswMissingNeighbor
				if denseFast {
					if k < len(nbrLayer) {
						ti := nbrLayer[k]
						if int(ti) < len(nodes) && nodes[ti] != nil && nodes[ti].ID == nbID {
							target = ti
						}
					}
					if target == hnswMissingNeighbor {
						if nbNode, ok := h.Nodes[nbID]; ok && nbNode != nil && int(nbNode.idx) < len(nodes) && nodes[nbNode.idx] == nbNode {
							target = nbNode.idx
						}
					}
				} else if ti, ok := tmpIdx[nbID]; ok {
					target = ti
				}
				binary.LittleEndian.PutUint32(buf[pos:], target)
				pos += 4
			}
		}
	}

	return buf[:pos]
}

// Load deserializes the index from a reader. Both the compact binary format and
// legacy gob snapshots are accepted. The snapshot is decoded and validated
// before anything is replaced, so a truncated or inconsistent one leaves the
// index as it was.
func (h *HNSW) Load(r io.Reader) error {
	var hdr [8]byte
	n, err := io.ReadFull(r, hdr[:])
	if err != nil {
		if n == 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		// Fewer than 8 bytes before EOF: cannot match the binary magic; let gob report the error.
		return h.loadGob(io.MultiReader(bytes.NewReader(hdr[:n]), r))
	}
	if bytes.Equal(hdr[:], hnswBinaryMagic[:]) {
		return h.loadBinary(r)
	}
	return h.loadGob(io.MultiReader(bytes.NewReader(hdr[:]), r))
}

// loadBinary decodes a CHNSW1 binary snapshot (with the 8-byte magic already consumed).
func (h *HNSW) loadBinary(r io.Reader) error {
	br := bufio.NewReaderSize(r, 64*1024)

	var headerBuf [20]byte
	if _, err := io.ReadFull(br, headerBuf[:]); err != nil {
		return err
	}
	m := int(int32(binary.LittleEndian.Uint32(headerBuf[0:4])))
	efConstruction := int(int32(binary.LittleEndian.Uint32(headerBuf[4:8])))
	// headerBuf[8:12] stores Dim; we still derive Dim from loadedDim(nodes) to match gob semantics.
	nodeCountU32 := binary.LittleEndian.Uint32(headerBuf[12:16])
	entryLen := binary.LittleEndian.Uint32(headerBuf[16:20])

	if m < 0 || efConstruction < 0 {
		return fmt.Errorf("HNSW snapshot has invalid parameters M=%d efConstruction=%d", m, efConstruction)
	}
	if nodeCountU32 > math.MaxInt32 {
		return fmt.Errorf("HNSW snapshot has invalid node count %d", nodeCountU32)
	}

	entryBytes, err := readExactBytes(br, entryLen)
	if err != nil {
		return err
	}
	entryPoint := string(entryBytes)

	nodeCount := int(nodeCountU32)
	initCap := min(nodeCount, 1<<16)
	nodes := make(map[string]*HNSWNode, initCap)
	idxToNode := make([]*HNSWNode, 0, initCap)

	var scratch [16]byte
	var rawVecBytes []byte

	for i := 0; i < nodeCount; i++ {
		if _, err := io.ReadFull(br, scratch[:4]); err != nil {
			return err
		}
		idLen := binary.LittleEndian.Uint32(scratch[:4])
		idBytes, err := readExactBytes(br, idLen)
		if err != nil {
			return err
		}
		id := string(idBytes)

		if _, err := io.ReadFull(br, scratch[:5]); err != nil {
			return err
		}
		flags := scratch[0]
		level := int(int32(binary.LittleEndian.Uint32(scratch[1:5])))
		if level < 0 || level > maxNodeLevel+64 {
			return fmt.Errorf("HNSW snapshot node %q has invalid level %d", id, level)
		}

		var vec []float32
		if (flags & hnswFlagVector) != 0 {
			if _, err := io.ReadFull(br, scratch[:4]); err != nil {
				return err
			}
			vecLen := binary.LittleEndian.Uint32(scratch[:4])
			byteLen := uint64(vecLen) * 4
			if byteLen > math.MaxInt32 {
				return fmt.Errorf("HNSW snapshot node %q has oversized vector length %d", id, vecLen)
			}
			var vecBytes []byte
			if byteLen <= 64*1024 {
				if cap(rawVecBytes) < int(byteLen) {
					rawVecBytes = make([]byte, int(byteLen))
				} else {
					rawVecBytes = rawVecBytes[:int(byteLen)]
				}
				if _, err := io.ReadFull(br, rawVecBytes); err != nil {
					return err
				}
				vecBytes = rawVecBytes
			} else {
				vecBytes, err = readExactBytes(br, uint32(byteLen))
				if err != nil {
					return err
				}
			}
			vec = make([]float32, int(vecLen))
			for j := range vec {
				vec[j] = math.Float32frombits(binary.LittleEndian.Uint32(vecBytes[4*j:]))
			}
		}

		var quantized []byte
		if (flags & hnswFlagQuantized) != 0 {
			if _, err := io.ReadFull(br, scratch[:4]); err != nil {
				return err
			}
			qLen := binary.LittleEndian.Uint32(scratch[:4])
			if qLen == 0 {
				quantized = []byte{}
			} else {
				quantized, err = readExactBytes(br, qLen)
				if err != nil {
					return err
				}
			}
		}

		if _, err := io.ReadFull(br, scratch[:4]); err != nil {
			return err
		}
		numLayers := binary.LittleEndian.Uint32(scratch[:4])
		if numLayers > maxNodeLevel+64 {
			return fmt.Errorf("HNSW snapshot node %q has invalid layer count %d", id, numLayers)
		}

		nbrIdx := make([][]uint32, int(numLayers))
		for l := 0; l < int(numLayers); l++ {
			if _, err := io.ReadFull(br, scratch[:4]); err != nil {
				return err
			}
			deg := binary.LittleEndian.Uint32(scratch[:4])
			byteLen := uint64(deg) * 4
			if byteLen > math.MaxInt32 {
				return fmt.Errorf("HNSW snapshot node %q layer %d has oversized degree %d", id, l, deg)
			}
			var linkBytes []byte
			if byteLen <= 64*1024 {
				if cap(rawVecBytes) < int(byteLen) {
					rawVecBytes = make([]byte, int(byteLen))
				} else {
					rawVecBytes = rawVecBytes[:int(byteLen)]
				}
				if _, err := io.ReadFull(br, rawVecBytes); err != nil {
					return err
				}
				linkBytes = rawVecBytes
			} else {
				linkBytes, err = readExactBytes(br, uint32(byteLen))
				if err != nil {
					return err
				}
			}
			links := make([]uint32, int(deg))
			for k := range links {
				target := binary.LittleEndian.Uint32(linkBytes[4*k:])
				if target >= nodeCountU32 {
					return fmt.Errorf("HNSW snapshot node %q links to missing node on layer %d", id, l)
				}
				links[k] = target
			}
			nbrIdx[l] = links
		}

		if _, dup := nodes[id]; dup {
			return fmt.Errorf("HNSW snapshot contains duplicate node id %q", id)
		}
		node := &HNSWNode{
			ID:        id,
			Vector:    vec,
			Quantized: quantized,
			Level:     level,
			Deleted:   (flags & hnswFlagDeleted) != 0,
			idx:       uint32(i),
			invNorm:   invNormFromNorm(vectorNorm(vec)),
			nbrIdx:    nbrIdx,
		}
		nodes[id] = node
		idxToNode = append(idxToNode, node)
	}

	// Validate entry point.
	entryIdx := noEntryIdx
	if entryPoint != "" {
		epNode := nodes[entryPoint]
		if epNode == nil {
			return fmt.Errorf("HNSW snapshot entry point %q is not among its nodes", entryPoint)
		}
		entryIdx = epNode.idx
	}

	// Materialize exported Neighbors [][]string from validated dense indices.
	for _, node := range idxToNode {
		node.Neighbors = make([][]string, len(node.nbrIdx))
		for l, links := range node.nbrIdx {
			strLinks := make([]string, len(links))
			for k, target := range links {
				strLinks[k] = idxToNode[target].ID
			}
			node.Neighbors[l] = strLinks
		}
	}

	dim := loadedDim(nodes)
	levelCounts, levelScanHint := buildLevelCounts(idxToNode)

	h.mu.Lock()
	h.M = m
	h.MaxM = m * 2
	h.ML = levelMultiplier(m)
	h.EfConstruction = efConstruction
	h.EntryPoint = entryPoint
	h.entryIdx = entryIdx
	h.trackedEntry = entryPoint
	h.Nodes = nodes
	h.idxToNode = idxToNode
	h.trackedMapLen = len(nodes)
	h.levelCounts = levelCounts
	h.levelScanHint = levelScanHint
	h.firstLiveIdx = 0
	h.Dim = dim
	h.mu.Unlock()

	return nil
}

// readExactBytes reads n bytes from r without preallocating unbounded memory
// for a corrupted length prefix: reads up to 64 KiB chunks until n bytes arrive.
func readExactBytes(r io.Reader, n uint32) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	const maxDirect = 64 * 1024
	if n <= maxDirect {
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return buf, nil
	}
	var out bytes.Buffer
	if _, err := io.CopyN(&out, r, int64(n)); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// loadGob decodes a legacy gob HNSW snapshot and builds the dense internal index.
func (h *HNSW) loadGob(r io.Reader) error {
	dec := gob.NewDecoder(r)

	// Decode parameters
	var m, efConstruction int
	var entryPoint string
	if err := dec.Decode(&m); err != nil {
		return err
	}
	if err := dec.Decode(&efConstruction); err != nil {
		return err
	}
	if err := dec.Decode(&entryPoint); err != nil {
		return err
	}

	if m < 0 || efConstruction < 0 {
		return fmt.Errorf("HNSW snapshot has invalid parameters M=%d efConstruction=%d", m, efConstruction)
	}

	// Decode nodes count
	var count int
	if err := dec.Decode(&count); err != nil {
		return err
	}
	if count < 0 || count > math.MaxInt32 {
		return fmt.Errorf("HNSW snapshot has invalid node count %d", count)
	}

	// Decode nodes. count is only a hint for the map: it comes from the
	// stream and is not trusted for an allocation.
	initCap := min(count, 1<<16)
	nodes := make(map[string]*HNSWNode, initCap)
	idxToNode := make([]*HNSWNode, 0, initCap)
	idToIdx := make(map[string]uint32, initCap)
	for i := 0; i < count; i++ {
		var node HNSWNode
		if err := dec.Decode(&node); err != nil {
			return err
		}
		if node.Level < 0 || node.Level > maxNodeLevel+64 {
			return fmt.Errorf("HNSW snapshot node %q has invalid level %d", node.ID, node.Level)
		}
		if _, dup := nodes[node.ID]; dup {
			return fmt.Errorf("HNSW snapshot contains duplicate node id %q", node.ID)
		}
		nodePtr := &node
		nodePtr.idx = uint32(len(idxToNode))
		nodePtr.invNorm = invNormFromNorm(vectorNorm(nodePtr.Vector))
		nodes[nodePtr.ID] = nodePtr
		idToIdx[nodePtr.ID] = nodePtr.idx
		idxToNode = append(idxToNode, nodePtr)
	}

	// A walk starts at the entry point and follows links, so both must name
	// nodes that exist.
	entryIdx := noEntryIdx
	if entryPoint != "" {
		epNode := nodes[entryPoint]
		if epNode == nil {
			return fmt.Errorf("HNSW snapshot entry point %q is not among its nodes", entryPoint)
		}
		entryIdx = epNode.idx
	}
	for id, node := range nodes {
		node.nbrIdx = make([][]uint32, len(node.Neighbors))
		for layer, links := range node.Neighbors {
			dense := make([]uint32, len(links))
			for k, to := range links {
				targetIdx, ok := idToIdx[to]
				if !ok {
					return fmt.Errorf("HNSW snapshot node %q links to missing node %q on layer %d", id, to, layer)
				}
				dense[k] = targetIdx
			}
			node.nbrIdx[layer] = dense
		}
	}

	dim := loadedDim(nodes)
	levelCounts, levelScanHint := buildLevelCounts(idxToNode)

	h.mu.Lock()
	h.M = m
	h.MaxM = m * 2
	h.ML = levelMultiplier(m)
	h.EfConstruction = efConstruction
	h.EntryPoint = entryPoint
	h.entryIdx = entryIdx
	h.trackedEntry = entryPoint
	h.Nodes = nodes
	h.idxToNode = idxToNode
	h.trackedMapLen = len(nodes)
	h.levelCounts = levelCounts
	h.levelScanHint = levelScanHint
	h.firstLiveIdx = 0
	h.Dim = dim
	h.mu.Unlock()

	return nil
}
