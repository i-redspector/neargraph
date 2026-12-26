package graph

import (
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/i-redspector/neargraph/internal/grid"
)

// repairAlpha is the alpha for choose when nodes lose their neighbours.
const repairAlpha = 1.1

// Without returns a graph with the nodes below n that are in live. It has the
// same vectors and numbers as g, but no links lead to other nodes. All nodes
// below n must be linked in g. Searches in g and changes to nodes from n on may
// go on in the meantime.
//
// A node that loses neighbours chooses new ones among the neighbours of those
// neighbours. The idea is from A. Singh et al.: FreshDiskANN: A Fast and
// Accurate Graph-Based ANN Index for Streaming Similarity Search,
// https://arxiv.org/abs/2105.09613, algorithm 4.
func (g *Graph) Without(n int, live grid.Bitmap) *Graph {
	c := &Graph{
		Params:  g.Params,
		vectors: g.vectors,
		links:   grid.New[uint32](g.links.Width()),
		levels:  g.levels,
		uppers:  g.uppers,
		upper:   grid.New[uint32](g.upper.Width()),
		n:       n,
	}
	if n > 0 {
		last := uint32(n - 1)
		c.nupper = int(*g.uppers.At(last)) + int(*g.levels.At(last))
	}
	c.links.Grow(c.n)
	c.upper.Grow(c.nupper)

	parallel(n, func(from, to int) {
		s := g.state()
		defer g.states.Put(s)
		for slot := uint32(from); slot < uint32(to); slot++ {
			if !live.Has(slot) {
				continue
			}
			for l := range int(*g.levels.At(slot)) + 1 {
				g.keep(s, slot, l, live, c.list(slot, l))
			}
		}
	})

	entry := uint64(none)
	level := -1
	if e := g.entry.Load(); e != none && live.Has(uint32(e)) {
		entry, level = e, int(e>>32)
	}
	for slot := range uint32(n) {
		if l := int(*g.levels.At(slot)); l > level && live.Has(slot) {
			entry, level = uint64(l)<<32|uint64(slot), l
		}
	}
	c.entry.Store(entry)
	c.attach(c.Unreachable(live))
	return c
}

// attach adds links to nodes that a search can't get to. Choosing links drops
// some, and now and then the last one that led to a node.
func (g *Graph) attach(nodes []uint32) {
	s := g.state()
	defer g.states.Put(s)
	for _, slot := range nodes {
		at, ok := g.descend(s, g.vectors.Row(slot), 0)
		if !ok {
			return
		}
		g.walk(s, g.vectors.Row(slot), []item{at}, g.Ef, 0, nil, 1<<62)
		slices.Sort(s.found)
		if g.list(slot, 0)[0] == 0 {
			chosen := slices.Clone(g.choose(s, s.found, g.M, 1))
			g.connect(s, slot, 0, chosen)
		}
		for _, x := range s.found {
			row := g.list(x.slot(), 0)
			if n := row[0]; x.slot() != slot && int(n) < len(row)-1 {
				row[1+n] = slot
				row[0] = n + 1
				break
			}
		}
	}
}

// keep writes to row the links that a node has when only the nodes in live are
// left.
func (g *Graph) keep(s *state, slot uint32, layer int, live grid.Bitmap, row []uint32) {
	links := g.neighbours(slot, layer, s.links)
	s.links = links
	n := 0
	for _, x := range links {
		if live.Has(x) {
			n++
			row[n] = x
		}
	}
	row[0] = uint32(n)
	if n == len(links) {
		return
	}
	s.reset()
	s.visit(slot)
	var candidates []uint32
	for _, x := range row[1 : 1+n] {
		s.visit(x)
		candidates = append(candidates, x)
	}
	var next []uint32
	for _, gone := range links {
		if live.Has(gone) {
			continue
		}
		next = g.neighbours(gone, layer, next)
		for _, x := range next {
			if live.Has(x) && s.visit(x) {
				candidates = append(candidates, x)
			}
		}
	}
	all := s.sorted[:0]
	for i, d := range g.distances(s, g.vectors.Row(slot), candidates) {
		all = append(all, pack(d, candidates[i]))
	}
	s.sorted = all
	slices.Sort(all)
	chosen := g.choose(s, all, len(row)-1, repairAlpha)
	for i, x := range chosen {
		row[1+i] = x.slot()
	}
	row[0] = uint32(len(chosen))
}

// Unreachable returns the nodes in live that no path in layer 0 leads to.
func (g *Graph) Unreachable(live grid.Bitmap) []uint32 {
	e := g.entry.Load()
	if e == none {
		return nil
	}
	seen := grid.NewBitmap(g.n)
	seen.Set(uint32(e))
	todo := []uint32{uint32(e)}
	var links []uint32
	for len(todo) > 0 {
		x := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		links = g.neighbours(x, 0, links)
		for _, y := range links {
			if !seen.Has(y) {
				seen.Set(y)
				todo = append(todo, y)
			}
		}
	}
	var res []uint32
	for slot := range uint32(g.n) {
		if live.Has(slot) && !seen.Has(slot) {
			res = append(res, slot)
		}
	}
	return res
}

// parallel divides the numbers below n into ranges and calls f for each, on all
// processors.
func parallel(n int, f func(from, to int)) {
	const size = 1 << 10
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), (n+size-1)/size) {
		wg.Go(func() {
			for {
				from := int(next.Add(size)) - size
				if from >= n {
					return
				}
				f(from, min(n, from+size))
			}
		})
	}
	wg.Wait()
}
