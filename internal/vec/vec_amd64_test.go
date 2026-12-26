package vec

import "testing"

func TestDist4AVX2(t *testing.T) {
	if !useAVX2 {
		t.Skip("no AVX2")
	}
	testKernel(t, dist4AVX2)
}

func TestDist4AVX512(t *testing.T) {
	if !useAVX512 {
		t.Skip("no AVX-512")
	}
	testKernel(t, dist4AVX512)
}

func BenchmarkAVX2x128(b *testing.B) {
	if !useAVX2 {
		b.Skip("no AVX2")
	}
	benchmark(b, 128, dist4AVX2)
}
