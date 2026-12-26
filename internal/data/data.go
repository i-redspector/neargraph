// Package data makes and reads vectors for tests and benchmarks.
package data

import (
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/i-redspector/neargraph/internal/vec"
)

// Clustered makes n vectors with a structure like that of real ones: clusters,
// and far less degrees of freedom than elements. Vectors from another seed, but
// with the same shape, come from the same clusters and can be queries.
func Clustered(n, dim int, shape, seed uint64) [][]float32 {
	const latent, clusters = 24, 256
	r := rand.New(rand.NewPCG(shape, 0))
	matrix := make([]float32, latent*dim)
	for i := range matrix {
		matrix[i] = float32(r.NormFloat64())
	}
	centers := make([]float32, clusters*latent)
	for i := range centers {
		centers[i] = float32(r.NormFloat64())
	}
	res := make([][]float32, n)
	Parallel(n, func(i int) {
		r := rand.New(rand.NewPCG(seed, uint64(i)))
		c := r.IntN(clusters) * latent
		v := make([]float32, dim)
		for l := range latent {
			z := centers[c+l] + 0.7*float32(r.NormFloat64())
			for j := range v {
				v[j] += z * matrix[l*dim+j]
			}
		}
		for j := range v {
			v[j] += 0.1 * float32(r.NormFloat64())
		}
		res[i] = v
	})
	return res
}

// Truth finds the k nearest vectors for each query by comparing all.
func Truth(vectors, queries [][]float32, k int) [][]uint32 {
	res := make([][]uint32, len(queries))
	stride := vec.Stride(len(queries[0]))
	rows := make([]float32, stride*(len(vectors)+3))
	for i, v := range vectors {
		copy(rows[i*stride:], v)
	}
	row := func(i int) []float32 { return rows[i*stride : (i+1)*stride] }
	Parallel(len(queries), func(i int) {
		q := make([]float32, stride)
		copy(q, queries[i])
		type hit struct {
			dist float32
			slot uint32
		}
		var best []hit
		var d [4]float32
		for j := 0; j < len(vectors); j += 4 {
			vec.Dist4(q, row(j), row(j+1), row(j+2), row(j+3), &d)
			for l := 0; l < 4 && j+l < len(vectors); l++ {
				if len(best) == k && d[l] >= best[k-1].dist {
					continue
				}
				at, _ := slices.BinarySearchFunc(best, d[l], func(h hit, d float32) int {
					if h.dist <= d {
						return -1
					}
					return 1
				})
				best = slices.Insert(best, at, hit{d[l], uint32(j + l)})
				best = best[:min(k, len(best))]
			}
		}
		for _, h := range best {
			res[i] = append(res[i], h.slot)
		}
	})
	return res
}

// Parallel calls f for all numbers below n.
func Parallel(n int, f func(i int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				f(i)
			}
		})
	}
	wg.Wait()
}
