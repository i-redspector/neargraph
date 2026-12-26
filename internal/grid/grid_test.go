package grid

import (
	"slices"
	"testing"
)

func TestFrom(t *testing.T) {
	for _, n := range []int{0, 1, Rows - 1, Rows, Rows + 1, 3*Rows + 5} {
		data := make([]int, 3*n)
		for i := range data {
			data[i] = i
		}
		g := From(3, n, data)
		g.Grow(n + 1)
		copy(g.Row(uint32(n)), []int{-1, -2, -3})
		for i := range n {
			if !slices.Equal(g.Row(uint32(i)), data[3*i:3*i+3]) {
				t.Fatalf("%d rows: row %d is %v", n, i, g.Row(uint32(i)))
			}
		}
		if n > 0 && data[len(data)-1] != 3*n-1 {
			t.Errorf("a new row changed the old data")
		}
	}
}

func TestBitmaps(t *testing.T) {
	f := NewFlags()
	f.Grow(200)
	for _, i := range []uint32{0, 63, 64, 130, 199} {
		f.Set(i)
	}
	f.Clear(64)
	b := f.Snapshot(131)
	if b.Count() != 3 || !b.Has(130) || b.Has(64) || b.Has(199) || b.Has(100000) {
		t.Error(b)
	}
	o := NewBitmap(64)
	o.Set(63)
	b.And(o)
	if b.Count() != 1 || !b.Has(63) {
		t.Error(b)
	}
	b.AndNot(o)
	if b.Count() != 0 {
		t.Error(b)
	}
}
