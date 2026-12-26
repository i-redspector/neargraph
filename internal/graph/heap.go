package graph

import "math"

// item is a node with its distance from what is searched for. The distance is
// in the upper half. Floats that are not negative have the same order as their
// bits, so comparing two items compares the distances first.
type item uint64

func pack(dist float32, slot uint32) item {
	return item(math.Float32bits(dist))<<32 | item(slot)
}

func (i item) dist() float32 { return math.Float32frombits(uint32(i >> 32)) }
func (i item) slot() uint32  { return uint32(i) }

// nearest is a heap with the smallest item on top.
type nearest []item

func (h *nearest) push(x item) {
	*h = append(*h, x)
	s := *h
	i := len(s) - 1
	for i > 0 {
		p := (i - 1) / 2
		if s[p] <= x {
			break
		}
		s[i] = s[p]
		i = p
	}
	s[i] = x
}

func (h *nearest) pop() item {
	s := *h
	top := s[0]
	x := s[len(s)-1]
	s = s[:len(s)-1]
	*h = s
	if len(s) == 0 {
		return top
	}
	i := 0
	for {
		c := 2*i + 1
		if c >= len(s) {
			break
		}
		if c+1 < len(s) && s[c+1] < s[c] {
			c++
		}
		if x <= s[c] {
			break
		}
		s[i] = s[c]
		i = c
	}
	s[i] = x
	return top
}

// farthest is a heap with the largest item on top.
type farthest []item

func (h *farthest) push(x item) {
	*h = append(*h, x)
	s := *h
	i := len(s) - 1
	for i > 0 {
		p := (i - 1) / 2
		if s[p] >= x {
			break
		}
		s[i] = s[p]
		i = p
	}
	s[i] = x
}

// replace puts x in the place of the top.
func (h farthest) replace(x item) {
	i := 0
	for {
		c := 2*i + 1
		if c >= len(h) {
			break
		}
		if c+1 < len(h) && h[c+1] > h[c] {
			c++
		}
		if x >= h[c] {
			break
		}
		h[i] = h[c]
		i = c
	}
	h[i] = x
}

// offer adds x if there are less than n items or x is nearer than the top.
func (h *farthest) offer(x item, n int) {
	if len(*h) < n {
		h.push(x)
	} else if x < (*h)[0] {
		h.replace(x)
	}
}
