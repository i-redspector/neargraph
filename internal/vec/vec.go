// Package vec computes distances between float32 vectors.
//
// Vectors are stored in rows whose length is a multiple of Lane. The rest of
// a row is zero, which adds nothing to a distance, so the assembly needs no
// code for left over elements.
package vec

import "math"

// Lane is the number of floats that all row lengths are a multiple of. It is
// the width of an AVX-512 register.
const Lane = 16

// Stride is the length of a row for vectors with dim elements.
func Stride(dim int) int {
	return (dim + Lane - 1) / Lane * Lane
}

// Dist4 stores the squared Euclidean distances from q to a, b, c and d in out.
//
// Searching a graph jumps around in memory and mostly waits for it. With four
// vectors at a time, the processor waits for all four at once.
func Dist4(q, a, b, c, d []float32, out *[4]float32) {
	n := len(q)
	if n == 0 || n%Lane != 0 || len(a) < n || len(b) < n || len(c) < n || len(d) < n {
		panic("vec: bad row length")
	}
	dist4(&q[0], &a[0], &b[0], &c[0], &d[0], n, out)
}

// maxPrefetch is how many floats at the start of a row Prefetch loads. The
// processor notices by itself when it reads a long row in order.
const maxPrefetch = 8 * Lane

// Prefetch asks the processor to load a row, before it is needed.
func Prefetch(row []float32) {
	if len(row) > 0 {
		prefetch(&row[0], min(len(row), maxPrefetch))
	}
}

func dist4Generic(q, a, b, c, d *float32, n int, out *[4]float32) {
	x := slice(q, n)
	for i, p := range [4]*float32{a, b, c, d} {
		y := slice(p, n)
		// The same order of additions as with 16 lanes.
		var sum [Lane]float32
		for j := 0; j < n; j += Lane {
			for l := range sum {
				t := x[j+l] - y[j+l]
				sum[l] += t * t
			}
		}
		var total float32
		for _, s := range sum {
			total += s
		}
		out[i] = total
	}
}

// Norm2 is the squared length of v.
func Norm2(v []float32) float64 {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	return s
}

// Normalize scales v to length 1. It reports false if v has no direction.
func Normalize(v []float32) bool {
	n := math.Sqrt(Norm2(v))
	if n == 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return false
	}
	for i, x := range v {
		v[i] = float32(float64(x) / n)
	}
	return true
}
