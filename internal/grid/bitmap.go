package grid

import (
	"math/bits"
	"sync/atomic"
)

// Bitmap is a set of row numbers of a fixed size.
type Bitmap []uint64

// NewBitmap makes an empty set for numbers below n.
func NewBitmap(n int) Bitmap { return make(Bitmap, (n+63)/64) }

func (b Bitmap) Set(i uint32) { b[i/64] |= 1 << (i % 64) }

// Has reports whether i is in the set. Numbers beyond its size are not.
func (b Bitmap) Has(i uint32) bool {
	return int(i/64) < len(b) && b[i/64]&(1<<(i%64)) != 0
}

// Count returns how many numbers are in the set.
func (b Bitmap) Count() int {
	n := 0
	for _, w := range b {
		n += bits.OnesCount64(w)
	}
	return n
}

// And removes what is not in o.
func (b Bitmap) And(o Bitmap) {
	for i := range b {
		if i < len(o) {
			b[i] &= o[i]
		} else {
			b[i] = 0
		}
	}
}

// AndNot removes what is in o.
func (b Bitmap) AndNot(o Bitmap) {
	for i := range min(len(b), len(o)) {
		b[i] &^= o[i]
	}
}

// Flags is a growing set. Like a Grid, it has one writer and many readers.
type Flags struct {
	words *Grid[uint64]
}

func NewFlags() *Flags { return &Flags{New[uint64](1)} }

// Grow makes room for numbers below n.
func (f *Flags) Grow(n int) { f.words.Grow((n + 63) / 64) }

func (f *Flags) Has(i uint32) bool {
	return atomic.LoadUint64(f.words.At(i/64))&(1<<(i%64)) != 0
}

func (f *Flags) Set(i uint32)   { atomic.OrUint64(f.words.At(i/64), 1<<(i%64)) }
func (f *Flags) Clear(i uint32) { atomic.AndUint64(f.words.At(i/64), ^uint64(1<<(i%64))) }

// Snapshot copies the numbers below n.
func (f *Flags) Snapshot(n int) Bitmap {
	b := NewBitmap(n)
	for i := range b {
		b[i] = atomic.LoadUint64(f.words.At(uint32(i)))
	}
	if n%64 != 0 {
		b[len(b)-1] &= 1<<(n%64) - 1
	}
	return b
}
