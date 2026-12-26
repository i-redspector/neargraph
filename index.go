package neargraph

import (
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/i-redspector/neargraph/internal/graph"
	"github.com/i-redspector/neargraph/internal/grid"
)

// index is the state of a collection in memory. A point has a slot, the number
// of its node in the graph. A changed point gets a new slot, and the old one
// is dead until a checkpoint leaves it out.
//
// One goroutine calls apply, others may search at the same time.
type index struct {
	cfg   *Config
	graph *graph.Graph
	ids   *grid.Grid[string]
	data  *grid.Grid[string]
	unmap func() error // for the file that all this may point into

	// mu protects what follows. It is held for writing only for a moment, when
	// the points of a batch become visible.
	mu      sync.RWMutex
	size    int                // slots that are visible
	epoch   uint32             // counts the batches
	died    *grid.Grid[uint32] // the epoch in which a slot died, or 0
	live    *grid.Flags        // the same as a set
	slots   map[string]uint32  // live points by id
	columns []*column
}

func newIndex(cfg *Config) *index {
	ix := &index{
		cfg:   cfg,
		graph: graph.New(cfg.params()),
		ids:   grid.New[string](1),
		data:  grid.New[string](1),
		unmap: func() error { return nil },
		died:  grid.New[uint32](1),
		live:  grid.NewFlags(),
		slots: map[string]uint32{},
	}
	for _, name := range cfg.fieldNames() {
		ix.columns = append(ix.columns, newColumn(cfg.Fields[name]))
	}
	return ix
}

func (c *Config) params() graph.Params {
	return graph.Params{Dim: c.Dim, M: c.M, Ef: c.EfConstruction}
}

// parallel calls f for all numbers below n, in several goroutines.
func parallel(n int, f func(i int)) {
	workers := min(n, runtime.GOMAXPROCS(0))
	if workers <= 1 {
		for i := range n {
			f(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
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

// apply makes changes, in their order. Linking the nodes takes most of the
// time, and searches go on meanwhile. They don't see the new points until all
// of them become visible at once.
func (ix *index) apply(ops []op) {
	first := ix.graph.Len()
	n := first
	for i := range ops {
		if o := &ops[i]; !o.remove {
			ix.graph.Add(o.vector)
			ix.ids.Grow(n + 1)
			ix.data.Grow(n + 1)
			*ix.ids.At(uint32(n)) = o.id
			*ix.data.At(uint32(n)) = string(o.data)
			n++
		}
	}
	ix.died.Grow(n)
	ix.live.Grow(n)
	parallel(n-first, func(i int) { ix.graph.Link(uint32(first + i)) })

	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.epoch++
	slot := uint32(first)
	for i := range ops {
		o := &ops[i]
		if old, ok := ix.slots[o.id]; ok {
			atomic.StoreUint32(ix.died.At(old), ix.epoch)
			ix.live.Clear(old)
			delete(ix.slots, o.id)
		}
		if o.remove {
			continue
		}
		ix.slots[*ix.ids.At(slot)] = slot
		ix.live.Set(slot)
		for i, c := range ix.columns {
			c.add(slot, o.values[i])
		}
		slot++
	}
	ix.size = n
}

func (ix *index) get(id string) (p Point, ok bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	slot, ok := ix.slots[id]
	if !ok {
		return Point{}, false
	}
	return ix.point(slot, true), true
}

// point copies a point. The original may be in a file that will be unmapped.
func (ix *index) point(slot uint32, vector bool) Point {
	p := Point{ID: strings.Clone(*ix.ids.At(slot))}
	if d := *ix.data.At(slot); d != "" {
		p.Data = []byte(d)
	}
	if vector {
		p.Vector = append([]float32(nil), ix.graph.Vector(slot)...)
	}
	return p
}

// scanFactor balances the two ways to search, see scanLimit.
const scanFactor = 24

// scanLimit is the number of matching points up to which comparing with all of
// them costs less than a search in the graph.
//
// If one of n/m points passes the filter, a search in the graph has to look at
// about n/m times as many until it has found ef of them. So the scan costs less
// if m < scanFactor*ef*n/m. The factor is from measurements with 100000 and
// 1000000 points and an ef from 32 to 200.
func scanLimit(ef, n int) int {
	return int(math.Sqrt(scanFactor * float64(ef) * float64(n)))
}

// search returns what was there when it began. Slots from size on are newer, and
// points that die in the meantime are still in their slots.
func (ix *index) search(q []float32, k, ef int, tests []test, exact bool) (hits []Hit, p Plan) {
	ix.mu.RLock()
	n, epoch := ix.size, ix.epoch
	p.Matches = len(ix.slots)
	limit := scanLimit(ef, n)
	var set grid.Bitmap
	if len(tests) > 0 || exact || p.Matches <= limit {
		set = ix.live.Snapshot(n)
		for i := range tests {
			set.And(tests[i].match(ix.columns[tests[i].column], n))
		}
		p.Matches = set.Count()
	}
	ix.mu.RUnlock()

	p.Scanned = exact || p.Matches <= limit
	var found []graph.Result
	if !p.Scanned {
		alive := func(slot uint32) bool {
			if int(slot) >= n {
				return false
			}
			died := atomic.LoadUint32(ix.died.At(slot))
			return died == 0 || died > epoch
		}
		accept := graph.Accept(alive)
		if set != nil {
			accept = set.Has
		}
		var ok bool
		found, p.Visited, ok = ix.graph.Search(q, k, ef, accept, p.Matches)
		if !ok {
			// The points that match are far from the query, and the graph is a
			// bad way to get there. It has cost as much as the scan would have.
			p.Scanned = true
			if set == nil {
				set = grid.NewBitmap(n)
				for slot := range uint32(n) {
					if alive(slot) {
						set.Set(slot)
					}
				}
			}
		}
	}
	if p.Scanned {
		found = ix.graph.Scan(q, k, set)
	}
	hits = make([]Hit, len(found))
	for i, r := range found {
		pt := ix.point(r.Slot, false)
		hits[i] = Hit{ID: pt.ID, Distance: ix.cfg.distance(r.Dist), Data: pt.Data}
	}
	return hits, p
}
