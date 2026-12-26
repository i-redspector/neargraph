package vec

import "golang.org/x/sys/cpu"

var (
	useAVX512 = cpu.X86.HasAVX512F
	useAVX2   = cpu.X86.HasAVX2 && cpu.X86.HasFMA
)

func dist4(q, a, b, c, d *float32, n int, out *[4]float32) {
	switch {
	case useAVX512:
		dist4AVX512(q, a, b, c, d, n, out)
	case useAVX2:
		dist4AVX2(q, a, b, c, d, n, out)
	default:
		dist4Generic(q, a, b, c, d, n, out)
	}
}

//go:noescape
func dist4AVX512(q, a, b, c, d *float32, n int, out *[4]float32)

//go:noescape
func dist4AVX2(q, a, b, c, d *float32, n int, out *[4]float32)

//go:noescape
func prefetch(p *float32, n int)

func between(values *float64, words int, low, high float64, out *uint64) {
	if useAVX2 {
		betweenAVX2(values, words, low, high, out)
	} else {
		betweenWords(values, words, low, high, out)
	}
}

//go:noescape
func betweenAVX2(values *float64, words int, low, high float64, out *uint64)
