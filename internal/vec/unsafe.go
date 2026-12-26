package vec

import "unsafe"

func slice[T any](p *T, n int) []T { return unsafe.Slice(p, n) }
