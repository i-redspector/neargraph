//go:build !amd64 && !arm64

package vec

func dist4(q, a, b, c, d *float32, n int, out *[4]float32) {
	dist4Generic(q, a, b, c, d, n, out)
}

func prefetch(p *float32, n int) {}

func between(values *float64, words int, low, high float64, out *uint64) {
	betweenWords(values, words, low, high, out)
}
