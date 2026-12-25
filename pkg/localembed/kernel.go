package localembed

import (
	"math"
	"runtime"
)

// The matrix kernels. Nearly all the time a model takes is spent in mulInto,
// so its inner loop is written for what the compiler makes of it: enough
// independent sums to keep the multipliers busy, and no more than the machine
// has registers for. arm64 has 32 float registers, room for a 4x4 block;
// amd64 has 16, and 2x4 is the largest that does not spill. Measured on
// 384x1536: 11.6 GFLOP-pairs/s against 5.1 for a plain dot product on arm64,
// 4.4 against 2.4 on amd64.

const wideKernel = runtime.GOARCH == "arm64" || runtime.GOARCH == "ppc64le" || runtime.GOARCH == "riscv64"

// linear is a weight matrix, one row per output, and its bias.
type linear struct {
	w, b    []float32
	in, out int
}

// into writes x·Wᵀ + b to y, for the len(x)/in rows of x.
func (l linear) into(y, x []float32) {
	rows := len(x) / l.in
	mulInto(y, x, l.w, rows, l.in, l.out)
	for i := range rows {
		r := y[i*l.out : (i+1)*l.out]
		for o, b := range l.b {
			r[o] += b
		}
	}
}

func mulInto(y, x, w []float32, rows, in, out int) {
	o := 0
	for ; o+4 <= out; o += 4 {
		w4 := w[o*in : (o+4)*in]
		i := 0
		if wideKernel {
			for ; i+4 <= rows; i += 4 {
				r := dot4x4(x[i*in:(i+4)*in], w4, in)
				copy(y[i*out+o:i*out+o+4], r[0:4])
				copy(y[(i+1)*out+o:(i+1)*out+o+4], r[4:8])
				copy(y[(i+2)*out+o:(i+2)*out+o+4], r[8:12])
				copy(y[(i+3)*out+o:(i+3)*out+o+4], r[12:16])
			}
		}
		for ; i+2 <= rows; i += 2 {
			r := dot2x4(x[i*in:(i+2)*in], w4, in)
			copy(y[i*out+o:i*out+o+4], r[0:4])
			copy(y[(i+1)*out+o:(i+1)*out+o+4], r[4:8])
		}
		if i < rows {
			xi := x[i*in : (i+1)*in]
			for k := range 4 {
				y[i*out+o+k] = dot(xi, w4[k*in:(k+1)*in])
			}
		}
	}
	for ; o < out; o++ {
		for i := range rows {
			y[i*out+o] = dot(x[i*in:(i+1)*in], w[o*in:(o+1)*in])
		}
	}
}

// dot4x4 is the 16 dot products of four rows of x with four rows of w.
func dot4x4(x, w []float32, n int) [16]float32 {
	x0, x1, x2, x3 := x[:n], x[n:2*n], x[2*n:3*n], x[3*n:4*n]
	a, b, c, d := w[:n], w[n:2*n], w[2*n:3*n], w[3*n:4*n]
	x1, x2, x3 = x1[:len(x0)], x2[:len(x0)], x3[:len(x0)]
	a, b, c, d = a[:len(x0)], b[:len(x0)], c[:len(x0)], d[:len(x0)]
	var s0, s1, s2, s3, s4, s5, s6, s7, s8, s9, sa, sb, sc, sd, se, sf float32
	for i, p := range x0 {
		q, u, v := x1[i], x2[i], x3[i]
		e, f, g, h := a[i], b[i], c[i], d[i]
		s0 += p * e
		s1 += p * f
		s2 += p * g
		s3 += p * h
		s4 += q * e
		s5 += q * f
		s6 += q * g
		s7 += q * h
		s8 += u * e
		s9 += u * f
		sa += u * g
		sb += u * h
		sc += v * e
		sd += v * f
		se += v * g
		sf += v * h
	}
	return [16]float32{s0, s1, s2, s3, s4, s5, s6, s7, s8, s9, sa, sb, sc, sd, se, sf}
}

// dot2x4 is the 8 dot products of two rows of x with four rows of w.
func dot2x4(x, w []float32, n int) [8]float32 {
	x0, x1 := x[:n], x[n:2*n]
	a, b, c, d := w[:n], w[n:2*n], w[2*n:3*n], w[3*n:4*n]
	x1, a, b, c, d = x1[:len(x0)], a[:len(x0)], b[:len(x0)], c[:len(x0)], d[:len(x0)]
	var s0, s1, s2, s3, s4, s5, s6, s7 float32
	for i, p := range x0 {
		q := x1[i]
		e, f, g, h := a[i], b[i], c[i], d[i]
		s0 += p * e
		s1 += p * f
		s2 += p * g
		s3 += p * h
		s4 += q * e
		s5 += q * f
		s6 += q * g
		s7 += q * h
	}
	return [8]float32{s0, s1, s2, s3, s4, s5, s6, s7}
}

func dot(a, b []float32) float32 {
	b = b[:len(a)]
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+4 <= len(a); i += 4 {
		x, y := a[i:i+4:i+4], b[i:i+4:i+4]
		s0 += x[0] * y[0]
		s1 += x[1] * y[1]
		s2 += x[2] * y[2]
		s3 += x[3] * y[3]
	}
	for ; i < len(a); i++ {
		s0 += a[i] * b[i]
	}
	return s0 + s1 + s2 + s3
}

// addTo adds x to y.
func addTo(y, x []float32) {
	x = x[:len(y)]
	for i := range y {
		y[i] += x[i]
	}
}

// layerNorm centres and scales each row of x, then applies the learned gain
// and bias.
type layerNorm struct {
	gain, bias []float32
	eps        float64
}

func (l layerNorm) apply(x []float32) {
	d := len(l.gain)
	for ; len(x) >= d; x = x[d:] {
		r := x[:d]
		var sum float64
		for _, a := range r {
			sum += float64(a)
		}
		mean := sum / float64(d)
		var sq float64
		for _, a := range r {
			c := float64(a) - mean
			sq += c * c
		}
		m, s := float32(mean), float32(1/math.Sqrt(sq/float64(d)+l.eps))
		for i, a := range r {
			r[i] = (a-m)*s*l.gain[i] + l.bias[i]
		}
	}
}

// softmax turns a row of scores into weights that sum to one.
func softmax(x []float32) {
	top := x[0]
	for _, v := range x[1:] {
		top = max(top, v)
	}
	var sum float32
	for i, v := range x {
		e := exp32(v - top)
		x[i] = e
		sum += e
	}
	inv := 1 / sum
	for i := range x {
		x[i] *= inv
	}
}

// exp32 is e^x for the x <= 0 a softmax asks for, to about 2 parts in 10^7.
// A long text needs tens of millions of these, and math.Exp works in float64.
func exp32(x float32) float32 {
	if x < -87 {
		return 0
	}
	const (
		log2e = 1.44269504088896341
		ln2hi = 0.693359375
		ln2lo = -2.12194440e-4
	)
	n := float32(int32(x*log2e - 0.5)) // the nearest integer, x being negative
	r := x - n*ln2hi - n*ln2lo
	p := 1 + r*(1+r*(0.5+r*(1.6666665e-1+r*(4.1665796e-2+r*(8.3334519e-3+r*1.3981999e-3)))))
	return p * math.Float32frombits(uint32(int32(n)+127)<<23)
}

// gelu is x·Φ(x), the activation of BERT's feed-forward layers, read from a
// table with linear interpolation: the error is below 2·10⁻⁷.
func gelu(x []float32) {
	const reach, step = 8, 1024
	for i, v := range x {
		if v >= reach || v != v {
			continue
		}
		if v <= -reach {
			x[i] = 0
			continue
		}
		f := (v + reach) * step
		k := int(f)
		r := f - float32(k)
		x[i] = geluTable[k] + (geluTable[k+1]-geluTable[k])*r
	}
}

var geluTable = func() (t [2*8*1024 + 2]float32) {
	for i := range t {
		x := float64(i)/1024 - 8
		t[i] = float32(0.5 * x * (1 + math.Erf(x/math.Sqrt2)))
	}
	return t
}()
