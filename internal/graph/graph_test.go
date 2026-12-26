package graph

import (
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/i-redspector/neargraph/internal/data"
	"github.com/i-redspector/neargraph/internal/grid"
)

func build(vectors [][]float32, p Params) *Graph {
	g := New(p)
	add(g, vectors)
	return g
}

func add(g *Graph, vectors [][]float32) {
	first := g.Len()
	for _, v := range vectors {
		g.Add(v)
	}
	data.Parallel(len(vectors), func(i int) { g.Link(uint32(first + i)) })
}

func all(n int) grid.Bitmap {
	b := grid.NewBitmap(n)
	for i := range uint32(n) {
		b.Set(i)
	}
	return b
}

// recall is the share of the k nearest nodes that searches find.
func recall(t *testing.T, g *Graph, queries [][]float32, k, ef int, set grid.Bitmap) float64 {
	t.Helper()
	hits, total := 0, 0
	for _, q := range queries {
		truth := g.Scan(q, k, set)
		res, _, _ := g.Search(q, k, ef, set.Has, 1<<62)
		for _, r := range res {
			if !set.Has(r.Slot) {
				t.Fatalf("found node %d, which is not allowed", r.Slot)
			}
			if slices.Contains(truth, r) {
				hits++
			}
		}
		total += len(truth)
	}
	return float64(hits) / float64(total)
}

// check looks for what must never be in a graph.
func check(t *testing.T, g *Graph, live grid.Bitmap) {
	t.Helper()
	for slot := range uint32(g.Len()) {
		if !live.Has(slot) {
			continue
		}
		for l := range int(*g.levels.At(slot)) + 1 {
			row := g.list(slot, l)
			if int(row[0]) >= len(row) {
				t.Fatalf("node %d has %d links in layer %d", slot, row[0], l)
			}
			links := row[1 : 1+row[0]]
			for i, x := range links {
				if x == slot || !live.Has(x) || slices.Contains(links[:i], x) {
					t.Fatalf("node %d has a bad link to %d in layer %d", slot, x, l)
				}
				if int(*g.levels.At(x)) < l {
					t.Fatalf("node %d has a link in layer %d to node %d, which is not there", slot, l, x)
				}
			}
		}
	}
	if n := len(g.Unreachable(live)); n > g.Len()/1000 {
		t.Errorf("%d of %d nodes are out of reach", n, g.Len())
	}
}

func TestRecall(t *testing.T) {
	const n = 10000
	vectors := data.Clustered(n, 100, 1, 1)
	queries := data.Clustered(200, 100, 1, 2)
	g := build(vectors, Params{Dim: 100, M: 16, Ef: 200})
	check(t, g, all(n))
	for _, c := range []struct {
		ef   int
		want float64
	}{{20, 0.97}, {40, 0.985}, {100, 0.995}} {
		got := recall(t, g, queries, 10, c.ef, all(n))
		t.Logf("ef %d: %.4f", c.ef, got)
		if got < c.want {
			t.Errorf("recall with ef %d is %.4f, want at least %v", c.ef, got, c.want)
		}
	}
}

// Scan is what the other tests compare with, so it is tested against a third way.
func TestScan(t *testing.T) {
	vectors := data.Clustered(3001, 20, 1, 1)
	queries := data.Clustered(50, 20, 1, 2)
	g := build(vectors, Params{Dim: 20, M: 8, Ef: 20})
	for i, truth := range data.Truth(vectors, queries, 7) {
		for j, r := range g.Scan(queries[i], 7, all(3001)) {
			if r.Slot != truth[j] {
				t.Fatalf("query %d: got %v, want %v", i, r, truth)
			}
		}
	}
}

// Up to 33 nodes fit in each other's lists, so searches miss nothing.
func TestSmall(t *testing.T) {
	queries := data.Clustered(20, 10, 1, 2)
	for n := range 34 {
		g := build(data.Clustered(n, 10, 1, 1), Params{Dim: 10, M: 16, Ef: 50})
		for _, q := range queries {
			res, _, ok := g.Search(q, 5, 50, nil, 1<<62)
			if want := g.Scan(q, 5, all(n)); !ok || !slices.Equal(res, want) {
				t.Fatalf("%d nodes: got %v, want %v", n, res, want)
			}
		}
	}
}

func TestSameVectors(t *testing.T) {
	vectors := make([][]float32, 2000)
	for i := range vectors {
		vectors[i] = []float32{1, 2, 3}
	}
	g := build(vectors, Params{Dim: 3, M: 8, Ef: 50})
	if res, _, _ := g.Search(vectors[0], 10, 50, nil, 1<<62); len(res) != 10 {
		t.Errorf("found %d of 10", len(res))
	}
}

func TestLimit(t *testing.T) {
	g := build(data.Clustered(5000, 10, 1, 1), Params{Dim: 10, M: 8, Ef: 50})
	q := data.Clustered(1, 10, 1, 2)[0]
	nothing := func(uint32) bool { return false }
	if _, visited, ok := g.Search(q, 5, 50, nothing, 1000); ok || visited > 1100 {
		t.Errorf("looked at %d nodes with a limit of 1000", visited)
	}
}

// Delete and add a quarter of the nodes again and again. In the end, the graph
// must be about as good as one that is built from the same nodes at once.
func TestChurn(t *testing.T) {
	const n, step, rounds = 6000, 1500, 12
	pool := data.Clustered(n+rounds*step, 64, 1, 1)
	queries := data.Clustered(200, 64, 1, 2)
	r := rand.New(rand.NewPCG(1, 1))
	p := Params{Dim: 64, M: 12, Ef: 100}
	g := build(pool[:n], p)
	live := all(n)
	pool = pool[n:]
	for range rounds {
		for gone := 0; gone < step; {
			if x := r.Uint32N(uint32(g.Len())); live.Has(x) {
				live[x/64] &^= 1 << (x % 64)
				gone++
			}
		}
		g = g.Without(g.Len(), live)
		check(t, g, live)
		first := g.Len()
		add(g, pool[:step])
		pool = pool[step:]
		live = append(live, make(grid.Bitmap, (g.Len()+63)/64-len(live))...)
		for i := first; i < g.Len(); i++ {
			live.Set(uint32(i))
		}
	}
	var left [][]float32
	for i := range uint32(g.Len()) {
		if live.Has(i) {
			left = append(left, g.Vector(i))
		}
	}
	got := recall(t, g, queries, 10, 40, live)
	fresh := recall(t, build(left, p), queries, 10, 40, all(n))
	t.Logf("recall %.4f, built at once %.4f", got, fresh)
	if got < fresh-0.01 {
		t.Errorf("recall went down from %.4f to %.4f", fresh, got)
	}
}

func TestWithoutAll(t *testing.T) {
	g := build(data.Clustered(500, 10, 1, 1), Params{Dim: 10, M: 8, Ef: 50})
	c := g.Without(500, grid.NewBitmap(500))
	if res, _, ok := c.Search(g.Vector(0), 5, 50, nil, 1<<62); !ok || len(res) != 0 {
		t.Error(res)
	}
	c.Link(c.Add(g.Vector(7)))
	if res, _, _ := c.Search(g.Vector(7), 5, 50, nil, 1<<62); len(res) != 1 || res[0].Slot != 500 {
		t.Error(res)
	}
}

// Searches and Without run while nodes are added. This is for the race
// detector, but each search must also find something.
func TestConcurrent(t *testing.T) {
	const n = 4000
	vectors := data.Clustered(n, 32, 1, 1)
	g := build(vectors[:500], Params{Dim: 32, M: 8, Ef: 40})
	done := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 3 {
		wg.Go(func() {
			for i := w; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				if res, _, _ := g.Search(vectors[i%n], 10, 40, nil, 1<<62); len(res) != 10 {
					t.Errorf("found %d of 10", len(res))
					return
				}
			}
		})
	}
	wg.Go(func() {
		c := g.Without(500, all(500))
		check(t, c, all(500))
	})
	for i := 500; i < n; i += 100 {
		add(g, vectors[i:i+100])
	}
	close(done)
	wg.Wait()
	check(t, g, all(n))
}

func TestHeaps(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 1))
	for range 200 {
		var near nearest
		var far farthest
		var want []item
		for range 1 + r.IntN(100) {
			x := pack(float32(r.IntN(20)), r.Uint32N(50))
			near.push(x)
			far.offer(x, 10)
			want = append(want, x)
		}
		slices.Sort(want)
		slices.Sort(far)
		if first := want[:min(10, len(want))]; !slices.Equal([]item(far), first) {
			t.Fatalf("got %v, want %v", far, first)
		}
		for _, x := range want {
			if got := near.pop(); got != x {
				t.Fatalf("got %v, want %v", got, x)
			}
		}
	}
}
