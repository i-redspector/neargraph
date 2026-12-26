package graph

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/i-redspector/neargraph/internal/grid"
	"github.com/i-redspector/neargraph/internal/vec"
)

// Parts are the arrays that a graph consists of, for a file.
type Parts struct {
	Entry   uint64
	Vectors []float32 // only for Import
	Links   []uint32
	Levels  []uint8
	Uppers  []uint32
	Upper   []uint32
}

// Row returns the vector of a node with the zeros behind it.
func (g *Graph) Row(slot uint32) []float32 { return g.vectors.Row(slot) }

// Export copies a graph that Without returned. Node order[i] gets the number i,
// and number is the reverse of order.
func (g *Graph) Export(order, number []uint32) Parts {
	p := Parts{
		Entry:  g.entry.Load(),
		Links:  make([]uint32, 0, len(order)*g.links.Width()),
		Levels: make([]uint8, len(order)),
		Uppers: make([]uint32, len(order)),
	}
	if p.Entry != none {
		p.Entry = p.Entry>>32<<32 | uint64(number[uint32(p.Entry)])
	}
	copyRow := func(to, row []uint32) []uint32 {
		to = append(to, row[0])
		for i, x := range row[1:] {
			if i < int(row[0]) {
				to = append(to, number[x])
			} else {
				to = append(to, 0)
			}
		}
		return to
	}
	for i, slot := range order {
		p.Links = copyRow(p.Links, g.list(slot, 0))
		level := *g.levels.At(slot)
		p.Levels[i] = level
		p.Uppers[i] = uint32(len(p.Upper) / g.upper.Width())
		for l := range int(level) {
			p.Upper = copyRow(p.Upper, g.list(slot, l+1))
		}
	}
	return p
}

// Import makes a graph with n nodes that uses the arrays. It returns an error
// if they don't fit together, so that no search can panic later.
func Import(params Params, n int, p Parts) (*Graph, error) {
	g := New(params)
	if len(p.Vectors) != n*g.vectors.Width() || len(p.Links) != n*g.links.Width() ||
		len(p.Levels) != n || len(p.Uppers) != n || len(p.Upper)%g.upper.Width() != 0 {
		return nil, errors.New("arrays with wrong sizes")
	}
	g.n = n
	g.nupper = len(p.Upper) / g.upper.Width()
	g.vectors = grid.From(vec.Stride(params.Dim), n, p.Vectors)
	g.links = grid.From(g.links.Width(), n, p.Links)
	g.levels = grid.From(1, n, p.Levels)
	g.uppers = grid.From(1, n, p.Uppers)
	g.upper = grid.From(g.upper.Width(), g.nupper, p.Upper)

	if n == 0 {
		return g, nil
	}
	if e := uint32(p.Entry); p.Entry>>32 > MaxLevel || int(e) >= n || uint64(p.Levels[e]) != p.Entry>>32 {
		return nil, errors.New("wrong entry")
	}
	g.entry.Store(p.Entry)

	rows := 0
	for i, l := range p.Levels {
		if l > MaxLevel || int(p.Uppers[i]) != rows {
			return nil, fmt.Errorf("node %d has a wrong level", i)
		}
		rows += int(l)
	}
	if rows != g.nupper {
		return nil, errors.New("rows without a node")
	}
	var bad atomic.Int64
	bad.Store(-1)
	parallel(n, func(from, to int) {
		for slot := from; slot < to; slot++ {
			for l := range int(p.Levels[slot]) + 1 {
				row := g.list(uint32(slot), l)
				if int(row[0]) >= len(row) {
					bad.Store(int64(slot))
					return
				}
				for _, x := range row[1 : 1+row[0]] {
					if int(x) >= n || int(p.Levels[x]) < l {
						bad.Store(int64(slot))
						return
					}
				}
			}
		}
	})
	if i := bad.Load(); i >= 0 {
		return nil, fmt.Errorf("node %d has a wrong link", i)
	}
	return g, nil
}
