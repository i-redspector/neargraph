package neargraph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/i-redspector/neargraph/internal/grid"
	"github.com/i-redspector/neargraph/internal/vec"
)

// Filter restricts a search to some points. Its keys are names of fields, and
// a point must meet all conditions.
//
// In JSON, a condition is a value or an object with one or more of the members
// in, not, gt, gte, lt and lte:
//
//	{"lang": "en", "tag": {"in": ["go", "c"]}, "year": {"gte": 2020, "lt": 2025}}
type Filter map[string]Condition

// Condition is what a point must have in a field. The conditions that are set
// must all be met. A point without the field meets none.
type Condition struct {
	In  []any // one of these. In a list of strings, one of them must be there.
	Not []any // none of these
	Gt  *float64
	Gte *float64
	Lt  *float64
	Lte *float64
}

// Is is the condition that a field has a value.
func Is(v any) Condition { return Condition{In: []any{v}} }

// UnmarshalJSON reads a condition.
func (c *Condition) UnmarshalJSON(b []byte) error {
	if b = bytes.TrimSpace(b); len(b) == 0 || b[0] != '{' {
		var v any
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		if _, list := v.([]any); list || v == nil {
			return invalid("a condition can't be a list or null, use {\"in\": [...]}")
		}
		*c = Is(v)
		return nil
	}
	var o struct {
		In  *[]any          `json:"in"`
		Not json.RawMessage `json:"not"`
		Gt  *float64        `json:"gt"`
		Gte *float64        `json:"gte"`
		Lt  *float64        `json:"lt"`
		Lte *float64        `json:"lte"`
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&o); err != nil {
		return invalid("condition: %v", err)
	}
	*c = Condition{Gt: o.Gt, Gte: o.Gte, Lt: o.Lt, Lte: o.Lte}
	if o.In != nil {
		c.In = append([]any{}, *o.In...)
	}
	if o.Not != nil {
		var v any
		if err := json.Unmarshal(o.Not, &v); err != nil {
			return err
		}
		if list, ok := v.([]any); ok {
			c.Not = list
		} else {
			c.Not = []any{v}
		}
	}
	return nil
}

// MarshalJSON writes a condition so that UnmarshalJSON can read it.
func (c Condition) MarshalJSON() ([]byte, error) {
	o := map[string]any{}
	if c.In != nil {
		o["in"] = c.In
	}
	if c.Not != nil {
		o["not"] = c.Not
	}
	for name, v := range map[string]*float64{"gt": c.Gt, "gte": c.Gte, "lt": c.Lt, "lte": c.Lte} {
		if v != nil {
			o[name] = *v
		}
	}
	return json.Marshal(o)
}

// test is a condition whose values have the type of the field.
type test struct {
	column    int
	typ       FieldType
	in, not   []string // for strings and bools
	inNum     []float64
	notNum    []float64
	some      bool // in or inNum counts, even if it is empty
	low, high float64
}

// compile checks a filter against the fields of the collection.
func (c *Config) compile(f Filter) ([]test, error) {
	var tests []test
	for i, name := range c.fieldNames() {
		cond, ok := f[name]
		if !ok {
			continue
		}
		t := test{column: i, typ: c.Fields[name], some: cond.In != nil, low: math.Inf(-1), high: math.Inf(1)}
		convert := func(values []any, terms *[]string, numbers *[]float64) error {
			for _, v := range values {
				ok := false
				switch v := v.(type) {
				case string:
					*terms = append(*terms, v)
					ok = t.typ == String
				case bool:
					*terms = append(*terms, fmt.Sprint(v))
					ok = t.typ == Bool
				case float64:
					*numbers = append(*numbers, v)
					ok = t.typ == Number
				case int:
					*numbers = append(*numbers, float64(v))
					ok = t.typ == Number
				}
				if !ok {
					return invalid("filter: %v is not a %s, which field %q has", v, t.typ, name)
				}
			}
			return nil
		}
		if err := convert(cond.In, &t.in, &t.inNum); err != nil {
			return nil, err
		}
		if err := convert(cond.Not, &t.not, &t.notNum); err != nil {
			return nil, err
		}
		if t.typ != Number && (cond.Gt != nil || cond.Gte != nil || cond.Lt != nil || cond.Lte != nil) {
			return nil, invalid("filter: field %q is a %s, only numbers can be compared", name, t.typ)
		}
		if cond.Gte != nil {
			t.low = *cond.Gte
		}
		if cond.Lte != nil {
			t.high = *cond.Lte
		}
		// More than x is the same as at least the next number after x.
		if cond.Gt != nil {
			t.low = max(t.low, math.Nextafter(*cond.Gt, math.Inf(1)))
		}
		if cond.Lt != nil {
			t.high = min(t.high, math.Nextafter(*cond.Lt, math.Inf(-1)))
		}
		tests = append(tests, t)
	}
	if len(tests) != len(f) {
		for name := range f {
			if _, ok := c.Fields[name]; !ok {
				return nil, invalid("filter: %q is not a field of the collection", name)
			}
		}
	}
	return tests, nil
}

// match returns the points below n that pass the test.
func (t *test) match(c *column, n int) grid.Bitmap {
	set := grid.NewBitmap(n)
	if c.numbers != nil {
		for at := 0; at < n; at += grid.Rows {
			chunk := c.numbers.Chunk(at / grid.Rows)
			t.numbers(chunk[:min(grid.Rows, n-at)], set[at/64:])
		}
		return set
	}
	mark := func(terms []string, set grid.Bitmap) {
		for _, term := range terms {
			for _, slot := range c.terms[term] {
				if int(slot) >= n {
					break
				}
				set.Set(slot)
			}
		}
	}
	if t.some {
		mark(t.in, set)
	} else {
		for term := range c.terms {
			mark([]string{term}, set)
		}
	}
	if len(t.not) > 0 {
		not := grid.NewBitmap(n)
		mark(t.not, not)
		set.AndNot(not)
	}
	return set
}

// numbers sets the bits for those of the values that pass the test. NaN, for
// no value, never does.
func (t *test) numbers(values []float64, set grid.Bitmap) {
	vec.Between(values, t.low, t.high, set)
	if !t.some && t.notNum == nil {
		return
	}
	for w := range (len(values) + 63) / 64 {
		for rest := set[w]; rest != 0; rest &= rest - 1 {
			i := bits.TrailingZeros64(rest)
			x := values[w*64+i]
			if t.some && !slices.Contains(t.inNum, x) || slices.Contains(t.notNum, x) {
				set[w] &^= 1 << i
			}
		}
	}
}
