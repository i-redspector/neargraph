package vec

import (
	"math"
	"math/rand/v2"
	"testing"
)

func random(r *rand.Rand, n int) []float32 {
	v := make([]float32, n)
	for i := range v {
		v[i] = float32(r.NormFloat64())
	}
	return v
}

func reference(a, b []float32) float64 {
	var s float64
	for i := range a {
		d := float64(a[i]) - float64(b[i])
		s += d * d
	}
	return s
}

func testKernel(t *testing.T, f func(q, a, b, c, d *float32, n int, out *[4]float32)) {
	r := rand.New(rand.NewPCG(1, 2))
	for n := Lane; n <= 40*Lane; n += Lane {
		q := random(r, n+1)[1:] // not aligned
		var v [4][]float32
		for i := range v {
			// What lies behind the row must not count.
			v[i] = append(random(r, n), float32(math.NaN()))
		}
		out := [4]float32{-1, -1, -1, -1}
		f(&q[0], &v[0][0], &v[1][0], &v[2][0], &v[3][0], n, &out)
		for i := range v {
			want := reference(q, v[i][:n])
			if math.Abs(float64(out[i])-want) > 1e-5*want {
				t.Fatalf("n=%d, vector %d: got %v, want %v", n, i, out[i], want)
			}
		}
	}
}

func TestDist4(t *testing.T)        { testKernel(t, dist4) }
func TestDist4Generic(t *testing.T) { testKernel(t, dist4Generic) }

func TestNormalize(t *testing.T) {
	v := []float32{3, 4}
	if !Normalize(v) || v[0] != 0.6 || v[1] != 0.8 {
		t.Error(v)
	}
	tiny := []float32{1e-40, 0}
	if !Normalize(tiny) || tiny[0] != 1 {
		t.Error(tiny)
	}
	if Normalize([]float32{0, 0}) {
		t.Error("a zero vector has no direction")
	}
	if Normalize([]float32{float32(math.NaN()), 1}) {
		t.Error("NaN has no direction")
	}
}

func benchmark(b *testing.B, dim int, f func(q, a, b, c, d *float32, n int, out *[4]float32)) {
	r := rand.New(rand.NewPCG(1, 2))
	v := random(r, 5*dim)
	var out [4]float32
	b.SetBytes(int64(4 * 4 * dim))
	for b.Loop() {
		f(&v[0], &v[dim], &v[2*dim], &v[3*dim], &v[4*dim], dim, &out)
	}
}

func BenchmarkDist4x128(b *testing.B)  { benchmark(b, 128, dist4) }
func BenchmarkDist4x768(b *testing.B)  { benchmark(b, 768, dist4) }
func BenchmarkGeneric128(b *testing.B) { benchmark(b, 128, dist4Generic) }

func TestBetween(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	special := []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0, math.Copysign(0, -1), 3, 7}
	for n := range 400 {
		values := make([]float64, n)
		for i := range values {
			values[i] = float64(r.IntN(10))
			if r.IntN(3) == 0 {
				values[i] = special[r.IntN(len(special))]
			}
		}
		low, high := special[1+r.IntN(6)], special[1+r.IntN(6)]
		out := make([]uint64, (n+63)/64)
		for i := range out {
			out[i] = r.Uint64()
		}
		Between(values, low, high, out)
		for i, x := range values {
			if got, want := out[i/64]>>(i%64)&1 == 1, x >= low && x <= high; got != want {
				t.Fatalf("%v between %v and %v: %v", x, low, high, got)
			}
		}
	}
}

func BenchmarkBetween(b *testing.B) {
	values := make([]float64, 1024)
	for i := range values {
		values[i] = float64(i * 7919 % 1000)
	}
	out := make([]uint64, 16)
	b.SetBytes(8 * 1024)
	for b.Loop() {
		Between(values, 100, 600, out)
	}
}
