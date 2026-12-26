package vec

// Between sets bit i of out if low <= values[i] <= high, and clears it
// otherwise, also if values[i] is NaN. out has a word for each 64 values.
func Between(values []float64, low, high float64, out []uint64) {
	words := len(values) / 64
	if len(out) < (len(values)+63)/64 {
		panic("vec: output too short")
	}
	if words > 0 {
		between(&values[0], words, low, high, &out[0])
	}
	if rest := values[words*64:]; len(rest) > 0 {
		out[words] = betweenGeneric(rest, low, high)
	}
}

func betweenGeneric(values []float64, low, high float64) (word uint64) {
	for i, x := range values {
		if x >= low && x <= high {
			word |= 1 << i
		}
	}
	return word
}

func betweenWords(values *float64, words int, low, high float64, out *uint64) {
	in, res := slice(values, 64*words), slice(out, words)
	for w := range res {
		res[w] = betweenGeneric(in[64*w:64*w+64], low, high)
	}
}
