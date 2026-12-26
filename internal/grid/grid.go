// Package grid has a growing table of rows that one goroutine extends while
// others read it.
package grid

import "sync/atomic"

// Rows is the number of rows in one chunk.
const (
	shift = 10
	Rows  = 1 << shift
	mask  = Rows - 1
)

// Grid is a table of rows with the same width. Rows never move: when the table
// grows, it gets another chunk. So a reader may keep a row while others are
// added.
//
// Only one goroutine may call Grow. Whoever reads a row must have learned about
// its number in a way that synchronizes with the writer.
type Grid[T any] struct {
	width  int
	chunks atomic.Pointer[[][]T]
}

// New makes an empty table.
func New[T any](width int) *Grid[T] {
	g := &Grid[T]{width: width}
	g.chunks.Store(new([][]T))
	return g
}

// From makes a table out of n rows that lie one after the other in data. It
// uses data itself, apart from the last chunk if that is not full.
func From[T any](width, n int, data []T) *Grid[T] {
	g := New[T](width)
	size := Rows * width
	var chunks [][]T
	for data = data[:n*width]; len(data) >= size && size > 0; data = data[size:] {
		chunks = append(chunks, data[:size:size])
	}
	if len(data) > 0 {
		last := make([]T, size)
		copy(last, data)
		chunks = append(chunks, last)
	}
	g.chunks.Store(&chunks)
	return g
}

// Width is the length of a row.
func (g *Grid[T]) Width() int { return g.width }

// Grow makes room for at least n rows.
func (g *Grid[T]) Grow(n int) {
	chunks := *g.chunks.Load()
	for len(chunks)*Rows < n {
		chunks = append(chunks, make([]T, Rows*g.width))
	}
	g.chunks.Store(&chunks)
}

// Row returns row i.
func (g *Grid[T]) Row(i uint32) []T {
	chunk := (*g.chunks.Load())[i>>shift]
	at := int(i&mask) * g.width
	return chunk[at : at+g.width : at+g.width]
}

// At returns the first element of row i.
func (g *Grid[T]) At(i uint32) *T {
	return &(*g.chunks.Load())[i>>shift][int(i&mask)*g.width]
}

// Chunk returns rows c*Rows and following.
func (g *Grid[T]) Chunk(c int) []T { return (*g.chunks.Load())[c] }
