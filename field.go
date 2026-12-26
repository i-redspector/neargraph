package neargraph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/i-redspector/neargraph/internal/grid"
)

// FieldType is the type of the values in a field.
type FieldType string

const (
	String FieldType = "string" // or a list of strings
	Number FieldType = "number"
	Bool   FieldType = "bool"
)

// value is what a point has in a field: a number, or a set of strings. A bool
// is the string "true" or "false".
type value struct {
	number float64 // NaN if there is none
	terms  []string
}

// fieldNames returns the names of the fields in the order that values have.
func (c *Config) fieldNames() []string {
	return slices.Sorted(maps.Keys(c.Fields))
}

// extract finds the values of the fields in data.
func (c *Config) extract(data []byte) ([]value, error) {
	if len(data) == 0 {
		data = []byte("{}")
	}
	if len(c.Fields) == 0 {
		if !json.Valid(data) || bytes.TrimLeft(data, " \t\r\n")[0] != '{' {
			return nil, invalid("data is not a JSON object")
		}
		return nil, nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil || members == nil {
		return nil, invalid("data is not a JSON object")
	}
	var values []value
	for _, name := range c.fieldNames() {
		v := value{number: math.NaN()}
		raw := members[name]
		if raw != nil && string(raw) != "null" {
			var err error
			switch c.Fields[name] {
			case Number:
				err = json.Unmarshal(raw, &v.number)
			case Bool:
				var b bool
				err = json.Unmarshal(raw, &b)
				v.terms = []string{fmt.Sprint(b)}
			case String:
				if raw[0] == '[' {
					err = json.Unmarshal(raw, &v.terms)
					slices.Sort(v.terms)
					v.terms = slices.Compact(v.terms)
				} else {
					var s string
					err = json.Unmarshal(raw, &s)
					v.terms = []string{s}
				}
			}
			if err != nil {
				return nil, invalid("field %q is not a %s", name, c.Fields[name])
			}
		}
		values = append(values, v)
	}
	return values, nil
}

// column holds the values of one field for all points. For numbers it is an
// array. For strings it is the list of points for each string, in ascending
// order.
type column struct {
	numbers *grid.Grid[float64]
	terms   map[string][]uint32
}

func newColumn(t FieldType) *column {
	if t == Number {
		return &column{numbers: grid.New[float64](1)}
	}
	return &column{terms: map[string][]uint32{}}
}

func (c *column) add(slot uint32, v value) {
	if c.numbers != nil {
		c.numbers.Grow(int(slot) + 1)
		*c.numbers.At(slot) = v.number
	}
	for _, t := range v.terms {
		c.terms[t] = append(c.terms[t], slot)
	}
}
