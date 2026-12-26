// Package graph is an index for nearest neighbour search, a Hierarchical
// Navigable Small World graph.
//
// Yu. A. Malkov, D. A. Yashunin: Efficient and robust approximate nearest
// neighbor search using Hierarchical Navigable Small World graphs,
// https://arxiv.org/abs/1603.09320
//
// Each vector is a node with links to other nodes near it. A search follows the
// links towards what it looks for. All nodes are in layer 0, and in each higher
// layer there are fewer, with longer links, so a search from the top layer
// down first takes long steps and then short ones.
package graph

import (
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/i-redspector/neargraph/internal/grid"
	"github.com/i-redspector/neargraph/internal/vec"
)

// MaxLevel is the highest layer a node can be in.
const MaxLevel = 15

// Params decide the shape of a graph.
type Params struct {
	Dim int // length of the vectors
	M   int // links that a new node gets in each layer. Layer 0 has room for 2*M.
	Ef  int // how many candidates to look at for them
}

// Graph holds the vectors and the links between them. Nodes have numbers, in
// the order they were added.
//
// One goroutine may call Add. Link may run in many goroutines at once, for
// different nodes, and searches may run at any time. They take no locks: a list
// of links that is being changed can look like a mix of the old and the new
// one, but each link in it leads to a node that is there.
type Graph struct {
	Params
	vectors *grid.Grid[float32]
	links   *grid.Grid[uint32] // layer 0: the number of links, then the links
	levels  *grid.Grid[uint8]
	uppers  *grid.Grid[uint32] // where the node's rows in upper begin
	upper   *grid.Grid[uint32] // like links, one row for each layer above 0
	n       int                // nodes
	nupper  int                // rows in upper

	entry  atomic.Uint64 // where searches begin: level<<32 | node, or none
	top    sync.Mutex    // held by a node that becomes the entry
	locks  [1 << 10]sync.Mutex
	states sync.Pool
}

const none = math.MaxUint64

// New makes an empty graph.
func New(p Params) *Graph {
	g := &Graph{
		Params:  p,
		vectors: grid.New[float32](vec.Stride(p.Dim)),
		links:   grid.New[uint32](1 + 2*p.M),
		levels:  grid.New[uint8](1),
		uppers:  grid.New[uint32](1),
		upper:   grid.New[uint32](1 + p.M),
	}
	g.entry.Store(none)
	return g
}

// Len is the number of nodes. Only the goroutine that calls Add may use it.
func (g *Graph) Len() int { return g.n }

// Vector returns the vector of a node.
func (g *Graph) Vector(slot uint32) []float32 { return g.vectors.Row(slot)[:g.Dim] }

// Add stores a vector and returns the number of its node. Searches don't find
// it before Link is called.
func (g *Graph) Add(v []float32) uint32 {
	slot := uint32(g.n)
	g.n++
	level := g.pickLevel(slot)
	g.vectors.Grow(g.n)
	g.links.Grow(g.n)
	g.levels.Grow(g.n)
	g.uppers.Grow(g.n)
	copy(g.vectors.Row(slot), v)
	*g.levels.At(slot) = uint8(level)
	*g.uppers.At(slot) = uint32(g.nupper)
	g.nupper += level
	g.upper.Grow(g.nupper)
	return slot
}

// pickLevel draws the highest layer of a node, so that one of M nodes in a
// layer is also in the next. The draw depends only on the number of the node.
// This way the same log always leads to the same levels.
func (g *Graph) pickLevel(slot uint32) int {
	// SplitMix64
	x := (uint64(slot) + 1) * 0x9e3779b97f4a7c15
	x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
	x = (x ^ x>>27) * 0x94d049bb133111eb
	x ^= x >> 31
	u := (float64(x>>11) + 1) / (1 << 53) // in (0, 1]
	return min(int(-math.Log(u)/math.Log(float64(g.M))), MaxLevel)
}

// list returns the row with the links of a node in a layer.
func (g *Graph) list(slot uint32, layer int) []uint32 {
	if layer == 0 {
		return g.links.Row(slot)
	}
	return g.upper.Row(*g.uppers.At(slot) + uint32(layer) - 1)
}

// neighbours copies the links of a node in a layer to buf.
func (g *Graph) neighbours(slot uint32, layer int, buf []uint32) []uint32 {
	row := g.list(slot, layer)
	n := atomic.LoadUint32(&row[0])
	buf = buf[:0]
	for i := range row[1 : 1+n] {
		buf = append(buf, atomic.LoadUint32(&row[1+i]))
	}
	return buf
}

// state is the memory a search needs. It is used again for the next one.
type state struct {
	seen    []uint64 // set of nodes
	touched []uint32 // words of seen that are not zero
	todo    nearest
	found   farthest
	links   []uint32
	fresh   []uint32
	dists   []float32
	sorted  []item
	kept    []item
	spare   []item
	query   []float32
	Visited int // distances computed
}

func (g *Graph) state() *state {
	s, _ := g.states.Get().(*state)
	if s == nil {
		s = new(state)
	}
	s.Visited = 0
	return s
}

// visit reports whether slot was not seen before.
func (s *state) visit(slot uint32) bool {
	w := slot / 64
	if int(w) >= len(s.seen) {
		s.seen = append(s.seen, make([]uint64, int(w)+1-len(s.seen)+len(s.seen)/4+64)...)
	}
	old := s.seen[w]
	if old&(1<<(slot%64)) != 0 {
		return false
	}
	if old == 0 {
		s.touched = append(s.touched, w)
	}
	s.seen[w] = old | 1<<(slot%64)
	return true
}

func (s *state) reset() {
	for _, w := range s.touched {
		s.seen[w] = 0
	}
	s.touched = s.touched[:0]
	s.todo = s.todo[:0]
	s.found = s.found[:0]
}

// distances computes the distances from q to nodes, into s.dists.
func (g *Graph) distances(s *state, q []float32, nodes []uint32) []float32 {
	s.Visited += len(nodes)
	s.dists = slices.Grow(s.dists[:0], len(nodes)+3)[:len(nodes)]
	out := s.dists
	last := len(nodes) - 1
	var d [4]float32
	for i := 0; i < len(nodes); i += 4 {
		if i+7 <= last {
			for _, n := range nodes[i+4 : i+8] {
				vec.Prefetch(g.vectors.Row(n))
			}
		}
		// The last group can have less than four nodes. Then one repeats.
		vec.Dist4(q,
			g.vectors.Row(nodes[i]),
			g.vectors.Row(nodes[min(i+1, last)]),
			g.vectors.Row(nodes[min(i+2, last)]),
			g.vectors.Row(nodes[min(i+3, last)]), &d)
		copy(out[i:], d[:])
	}
	return out
}

func (g *Graph) distance(s *state, q []float32, slot uint32) float32 {
	one := [1]uint32{slot}
	return g.distances(s, q, one[:])[0]
}

// descend goes from the entry down to the given layer, in each layer to the
// node nearest to q. It returns false if the graph is empty.
func (g *Graph) descend(s *state, q []float32, layer int) (item, bool) {
	e := g.entry.Load()
	if e == none {
		return 0, false
	}
	at := pack(g.distance(s, q, uint32(e)), uint32(e))
	for l := int(e >> 32); l > layer; l-- {
		for moved := true; moved; {
			moved = false
			s.links = g.neighbours(at.slot(), l, s.links)
			for i, d := range g.distances(s, q, s.links) {
				if x := pack(d, s.links[i]); x < at {
					at, moved = x, true
				}
			}
		}
	}
	return at, true
}

// Accept says which nodes a search may return. It still walks over the others.
type Accept func(slot uint32) bool

// walk is the search in one layer, algorithm 2 of the paper. It begins at the
// nodes from and leaves the ef nearest nodes in s.found. It gives up and
// returns false after it has looked at more than limit nodes.
func (g *Graph) walk(s *state, q []float32, from []item, ef, layer int, accept Accept, limit int) bool {
	s.reset()
	for _, x := range from {
		if s.visit(x.slot()) {
			s.todo.push(x)
			if accept == nil || accept(x.slot()) {
				s.found.offer(x, ef)
			}
		}
	}
	for len(s.todo) > 0 {
		x := s.todo.pop()
		if len(s.found) >= ef && x > s.found[0] {
			break
		}
		if s.Visited > limit {
			return false
		}
		s.links = g.neighbours(x.slot(), layer, s.links)
		s.fresh = s.fresh[:0]
		for _, n := range s.links {
			if s.visit(n) {
				s.fresh = append(s.fresh, n)
			}
		}
		for i, d := range g.distances(s, q, s.fresh) {
			y := pack(d, s.fresh[i])
			if len(s.found) < ef || y < s.found[0] {
				s.todo.push(y)
				if accept == nil || accept(y.slot()) {
					s.found.offer(y, ef)
				}
			}
		}
	}
	return true
}

// Result is a node with its squared distance from the query.
type Result struct {
	Slot uint32
	Dist float32
}

// Search looks for the k nodes nearest to q that accept allows, and compares q
// with at least ef nodes for that. A larger ef takes longer and misses less.
// If it looks at more than limit nodes, it gives up and returns false.
func (g *Graph) Search(q []float32, k, ef int, accept Accept, limit int) (res []Result, visited int, ok bool) {
	s := g.state()
	defer g.states.Put(s)
	q = s.pad(q, g.vectors.Width())
	from, ok := g.descend(s, q, 0)
	if !ok {
		return nil, 0, true
	}
	if !g.walk(s, q, []item{from}, max(k, ef), 0, accept, limit) {
		return nil, s.Visited, false
	}
	return s.results(k), s.Visited, true
}

// Scan compares q with all nodes in the set and returns the k nearest.
func (g *Graph) Scan(q []float32, k int, set grid.Bitmap) []Result {
	s := g.state()
	defer g.states.Put(s)
	q = s.pad(q, g.vectors.Width())
	s.reset()
	flush := func() {
		for i, d := range g.distances(s, q, s.fresh) {
			s.found.offer(pack(d, s.fresh[i]), k)
		}
		s.fresh = s.fresh[:0]
	}
	s.fresh = s.fresh[:0]
	for w, word := range set {
		for ; word != 0; word &= word - 1 {
			s.fresh = append(s.fresh, uint32(w*64+bits.TrailingZeros64(word)))
		}
		if len(s.fresh) >= 64 {
			flush()
		}
	}
	flush()
	return s.results(k)
}

func (s *state) pad(q []float32, width int) []float32 {
	s.query = append(s.query[:0], q...)
	for len(s.query) < width {
		s.query = append(s.query, 0)
	}
	return s.query
}

func (s *state) results(k int) []Result {
	slices.Sort(s.found)
	res := make([]Result, min(k, len(s.found)))
	for i := range res {
		res[i] = Result{s.found[i].slot(), s.found[i].dist()}
	}
	return res
}
