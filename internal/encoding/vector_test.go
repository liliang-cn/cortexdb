package encoding

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

// legacyEncode is the encoder this package used before it wrote bytes
// directly; stored vectors were written by it, so the formats must agree.
func legacyEncode(vector []float32) []byte {
	buf := new(bytes.Buffer)
	_ = binary.Write(buf, binary.LittleEndian, int32(len(vector)))
	for _, v := range vector {
		_ = binary.Write(buf, binary.LittleEndian, v)
	}
	return buf.Bytes()
}

func TestVectorEncodingMatchesTheStoredFormat(t *testing.T) {
	v := []float32{0, 1, -1, 0.5, float32(math.Pi), math.MaxFloat32, -math.SmallestNonzeroFloat32, float32(math.Inf(1))}
	got, err := EncodeVector(v)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, legacyEncode(v)) {
		t.Fatalf("encoding changed:\n got %x\nwant %x", got, legacyEncode(v))
	}
	back, err := DecodeVector(legacyEncode(v))
	if err != nil {
		t.Fatal(err)
	}
	for i := range v {
		if math.Float32bits(back[i]) != math.Float32bits(v[i]) {
			t.Fatalf("value %d: %v != %v", i, back[i], v[i])
		}
	}
	if empty, err := DecodeVector(legacyEncode([]float32{})); err != nil || len(empty) != 0 {
		t.Fatalf("empty vector: %v %v", empty, err)
	}
	for _, bad := range [][]byte{nil, {1, 0}, {2, 0, 0, 0, 1, 2, 3, 4}, {0xff, 0xff, 0xff, 0xff}} {
		if _, err := DecodeVector(bad); err == nil {
			t.Fatalf("%x: want an error", bad)
		}
	}
	if _, err := EncodeVector(nil); err == nil {
		t.Fatal("nil vector: want an error")
	}
}

func BenchmarkDecodeVector768(b *testing.B) {
	v := make([]float32, 768)
	data, _ := EncodeVector(v)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = DecodeVector(data)
	}
}

func TestDecodeVectorInto(t *testing.T) {
	v := []float32{0, 1, -1, 0.5, float32(math.Pi), math.MaxFloat32, -math.SmallestNonzeroFloat32, float32(math.Inf(1))}
	data, err := EncodeVector(v)
	if err != nil {
		t.Fatal(err)
	}

	// Reuses backing array when capacity is sufficient.
	buf := make([]float32, 0, len(v)+4)
	got, err := DecodeVectorInto(buf, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(v) {
		t.Fatalf("len = %d, want %d", len(got), len(v))
	}
	if &got[0] != &buf[:1][0] {
		t.Fatal("DecodeVectorInto allocated instead of reusing dst capacity")
	}
	for i := range v {
		if math.Float32bits(got[i]) != math.Float32bits(v[i]) {
			t.Fatalf("value %d: %v != %v", i, got[i], v[i])
		}
	}

	// Grows when dst capacity is too small.
	small := make([]float32, 0, 2)
	got2, err := DecodeVectorInto(small, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(got2) != len(v) {
		t.Fatalf("len = %d, want %d", len(got2), len(v))
	}
	for i := range v {
		if math.Float32bits(got2[i]) != math.Float32bits(v[i]) {
			t.Fatalf("grown value %d: %v != %v", i, got2[i], v[i])
		}
	}

	// Empty vector preserves non-nil dst slice truncated to 0.
	emptyData, err := EncodeVector([]float32{})
	if err != nil {
		t.Fatal(err)
	}
	emptyGot, err := DecodeVectorInto(buf[:len(v)], emptyData)
	if err != nil || len(emptyGot) != 0 || cap(emptyGot) != cap(buf) {
		t.Fatalf("empty into dst: len=%d cap=%d err=%v", len(emptyGot), cap(emptyGot), err)
	}

	// Invalid payloads fail cleanly.
	for _, bad := range [][]byte{nil, {1, 0}, {2, 0, 0, 0, 1, 2, 3, 4}, {0xff, 0xff, 0xff, 0xff}} {
		if _, err := DecodeVectorInto(buf, bad); err == nil {
			t.Fatalf("%x: want an error", bad)
		}
	}

	// Zero allocations when dst has enough capacity.
	allocs := testing.AllocsPerRun(100, func() {
		var err error
		buf, err = DecodeVectorInto(buf, data)
		if err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("DecodeVectorInto allocated %.1f times per call, want 0", allocs)
	}
}

func BenchmarkDecodeVectorInto768(b *testing.B) {
	v := make([]float32, 768)
	data, _ := EncodeVector(v)
	buf := make([]float32, 0, 768)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		buf, _ = DecodeVectorInto(buf, data)
	}
}
