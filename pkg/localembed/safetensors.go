package localembed

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"unsafe"
)

// weights is an open safetensors file: a JSON header naming each tensor's
// type, shape and place, then the numbers.
type weights struct {
	data    []byte // the numbers, after the header
	tensors map[string]tensorInfo
	unmap   func() error
}

type tensorInfo struct {
	DType   string `json:"dtype"`
	Shape   []int  `json:"shape"`
	Offsets [2]int `json:"data_offsets"`
}

func openWeights(path string) (*weights, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	raw, unmap, err := mapFile(f, st.Size())
	if err != nil {
		return nil, fmt.Errorf("map %s: %w", path, err)
	}
	w, err := parseWeights(raw)
	if err != nil {
		_ = unmap()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	w.unmap = unmap
	return w, nil
}

func parseWeights(raw []byte) (*weights, error) {
	if len(raw) < 8 {
		return nil, fmt.Errorf("not a safetensors file: %d bytes", len(raw))
	}
	n := binary.LittleEndian.Uint64(raw)
	if n > uint64(len(raw)-8) {
		return nil, fmt.Errorf("not a safetensors file: its header claims %d bytes of %d", n, len(raw))
	}
	var head map[string]json.RawMessage
	if err := json.Unmarshal(raw[8:8+n], &head); err != nil {
		return nil, fmt.Errorf("safetensors header: %w", err)
	}
	w := &weights{data: raw[8+n:], tensors: make(map[string]tensorInfo, len(head))}
	for name, body := range head {
		if name == "__metadata__" {
			continue
		}
		var t tensorInfo
		if err := json.Unmarshal(body, &t); err != nil {
			return nil, fmt.Errorf("tensor %s: %w", name, err)
		}
		if t.Offsets[0] < 0 || t.Offsets[1] < t.Offsets[0] || t.Offsets[1] > len(w.data) {
			return nil, fmt.Errorf("tensor %s lies outside the file", name)
		}
		w.tensors[name] = t
	}
	return w, nil
}

// tensor returns the raw bytes of a tensor that must have the given shape.
func (w *weights) tensor(name string, shape ...int) ([]byte, string, error) {
	t, ok := w.tensors[name]
	if !ok {
		return nil, "", fmt.Errorf("the weights have no tensor %s", name)
	}
	if !slices.Equal(t.Shape, shape) {
		return nil, "", fmt.Errorf("tensor %s has shape %v, want %v", name, t.Shape, shape)
	}
	size := 1
	for _, d := range shape {
		if d < 0 || (d > 0 && size > math.MaxInt/d) {
			return nil, "", fmt.Errorf("tensor %s shape %v overflows", name, shape)
		}
		size *= d
	}
	var elemSize int
	switch t.DType {
	case "F32":
		elemSize = 4
	case "F16", "BF16":
		elemSize = 2
	default:
		return nil, "", fmt.Errorf("tensor %s holds %s, which is not supported", name, t.DType)
	}
	if size > math.MaxInt/elemSize {
		return nil, "", fmt.Errorf("tensor %s size overflows", name)
	}
	size *= elemSize
	if t.Offsets[1]-t.Offsets[0] != size {
		return nil, "", fmt.Errorf("tensor %s takes %d bytes, want %d", name, t.Offsets[1]-t.Offsets[0], size)
	}
	return w.data[t.Offsets[0]:t.Offsets[1]], t.DType, nil
}

// floats returns a tensor as float32: the mapped file itself where it holds
// them, a converted copy where it holds 16-bit numbers.
func (w *weights) floats(name string, shape ...int) ([]float32, error) {
	b, dtype, err := w.tensor(name, shape...)
	if err != nil {
		return nil, err
	}
	if dtype == "F32" {
		return float32s(b), nil
	}
	out := make([]float32, len(b)/2)
	widen(out, b, dtype)
	return out, nil
}

// table is a matrix read a row at a time, as the word embeddings are: the
// largest tensor by far in a multilingual model, of which a text touches a few
// dozen rows. It stays in the file, in the precision the file has.
type table struct {
	f32   []float32
	f16   []byte
	dtype string
	cols  int
}

func (w *weights) table(name string, rows, cols int) (table, error) {
	b, dtype, err := w.tensor(name, rows, cols)
	if err != nil {
		return table{}, err
	}
	if dtype != "F32" {
		return table{f16: b, dtype: dtype, cols: cols}, nil
	}
	return table{f32: float32s(b), cols: cols}, nil
}

// row copies row i into dst.
func (t table) row(dst []float32, i int) {
	if t.f16 != nil {
		widen(dst, t.f16[2*i*t.cols:2*(i+1)*t.cols], t.dtype)
		return
	}
	copy(dst, t.f32[i*t.cols:(i+1)*t.cols])
}

// float32s views little-endian bytes as float32, copying only where the
// machine cannot read them in place.
func float32s(b []byte) []float32 {
	if len(b) == 0 {
		return nil
	}
	if littleEndian && uintptr(unsafe.Pointer(unsafe.SliceData(b)))%4 == 0 {
		return unsafe.Slice((*float32)(unsafe.Pointer(unsafe.SliceData(b))), len(b)/4)
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return out
}

var littleEndian = binary.NativeEndian.Uint16([]byte{1, 0}) == 1

// widen reads 16-bit numbers: BF16, which is a float32 without its lower half,
// or F16, IEEE half precision.
func widen(dst []float32, b []byte, dtype string) {
	if dtype == "BF16" {
		for i := range dst {
			dst[i] = math.Float32frombits(uint32(binary.LittleEndian.Uint16(b[2*i:])) << 16)
		}
		return
	}
	for i := range dst {
		h := uint32(binary.LittleEndian.Uint16(b[2*i:]))
		sign, exp, frac := h&0x8000<<16, h>>10&0x1f, h&0x3ff
		switch {
		case exp == 0x1f: // infinity, not a number
			dst[i] = math.Float32frombits(sign | 0xff<<23 | frac<<13)
		case exp != 0:
			dst[i] = math.Float32frombits(sign | (exp+112)<<23 | frac<<13)
		default: // zero, or too small for a leading one: frac·2⁻²⁴
			v := float32(frac) * (1.0 / (1 << 24))
			if sign != 0 {
				v = -v
			}
			dst[i] = v
		}
	}
}
