package graph

import (
	"slices"
	"sync/atomic"
)

// Link connects a node with its neighbours.
func (g *Graph) Link(slot uint32) {
	level := int(*g.levels.At(slot))

	// A node above all others becomes the entry, one node at a time.
	if e := g.entry.Load(); e == none || level > int(e>>32) {
		g.top.Lock()
		defer g.top.Unlock()
		e = g.entry.Load()
		if e == none {
			g.entry.Store(uint64(level)<<32 | uint64(slot))
			return
		}
		if level > int(e>>32) {
			defer g.entry.Store(uint64(level)<<32 | uint64(slot))
		}
	}

	s := g.state()
	defer g.states.Put(s)
	q := g.vectors.Row(slot)
	top := min(level, int(g.entry.Load()>>32))
	at, _ := g.descend(s, q, top)
	from := []item{at}
	var chosen [MaxLevel + 1][]item
	for l := top; l >= 0; l-- {
		g.walk(s, q, from, g.Ef, l, nil, 1<<62)
		slices.Sort(s.found)
		from = slices.Clone(s.found)
		others := slices.DeleteFunc(slices.Clone(s.found), func(x item) bool { return x.slot() == slot })
		chosen[l] = slices.Clone(g.choose(s, others, g.M, 1))
	}

	// First all links from this node, then the links to it. Whoever comes here
	// must be able to go on in the layers below.
	for l := top; l >= 0; l-- {
		g.connect(s, slot, l, chosen[l])
	}
	for l := 0; l <= top; l++ {
		for _, x := range chosen[l] {
			g.connect(s, x.slot(), l, []item{pack(x.dist(), slot)})
		}
	}
}

// choose picks up to m of the candidates, which are sorted by their distance.
// This is the heuristic of the paper, algorithm 4: skip a candidate that is
// nearer to one of the chosen nodes than to the node the links are for. A
// search gets to it through that one, and there is room left for links in other
// directions.
//
// With alpha above 1, a candidate is skipped only if it is that much nearer.
// That leaves more links that look superfluous.
func (g *Graph) choose(s *state, candidates []item, m int, alpha float32) []item {
	s.kept = s.kept[:0]
	var kept [256]uint32
next:
	for _, c := range candidates {
		if len(s.kept) == m {
			break
		}
		v := g.vectors.Row(c.slot())
		for i := 0; i < len(s.kept); i += 4 {
			for _, d := range g.distances(s, v, kept[i:min(i+4, len(s.kept))]) {
				if alpha*alpha*d < c.dist() {
					continue next
				}
			}
		}
		kept[len(s.kept)] = c.slot()
		s.kept = append(s.kept, c)
	}
	return s.kept
}

// connect adds links to a node. If there is no room, it chooses again among
// the old and the new ones.
func (g *Graph) connect(s *state, slot uint32, layer int, add []item) {
	lock := &g.locks[slot%uint32(len(g.locks))]
	lock.Lock()
	defer lock.Unlock()
	row := g.list(slot, layer)
	room := len(row) - 1
	n := int(row[0])
	old := row[1 : 1+n]
	add = slices.DeleteFunc(slices.Clone(add), func(x item) bool { return slices.Contains(old, x.slot()) })
	if n+len(add) <= room {
		for i, x := range add {
			atomic.StoreUint32(&row[1+n+i], x.slot())
		}
		atomic.StoreUint32(&row[0], uint32(n+len(add)))
		return
	}
	all := add
	for i, d := range g.distances(s, g.vectors.Row(slot), old) {
		all = append(all, pack(d, old[i]))
	}
	slices.Sort(all)
	for i, x := range g.choose(s, all, room, 1) {
		atomic.StoreUint32(&row[1+i], x.slot())
	}
	atomic.StoreUint32(&row[0], uint32(len(s.kept)))
}
