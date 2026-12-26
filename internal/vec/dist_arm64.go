package vec

// dist4 uses NEON, which every arm64 processor has.
//
//go:noescape
func dist4(q, a, b, c, d *float32, n int, out *[4]float32)

//go:noescape
func prefetch(p *float32, n int)

func between(values *float64, words int, low, high float64, out *uint64) {
	betweenWords(values, words, low, high, out)
}
