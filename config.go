package neargraph

import (
	"math"
	"unicode/utf8"
)

// Metric says what near means.
type Metric string

const (
	// L2 is the Euclidean distance.
	L2 Metric = "l2"
	// Cosine is 1 minus the cosine of the angle, so between 0 and 2. The
	// collection stores the vectors with length 1.
	Cosine Metric = "cosine"
)

// Config describes a collection. It can't be changed later.
type Config struct {
	// Dim is the number of elements in each vector.
	Dim    int    `json:"dim"`
	Metric Metric `json:"metric"` // Cosine if empty

	// Fields are the members of Point.Data that searches can filter by.
	Fields map[string]FieldType `json:"fields,omitempty"`

	// M and EfConstruction are the parameters of the graph. A new point gets up
	// to M links in each layer, chosen among EfConstruction candidates. More of
	// both makes searches better and adding points slower, and more links need
	// more memory. The defaults are 16 and 200.
	M              int `json:"m,omitempty"`
	EfConstruction int `json:"ef_construction,omitempty"`
}

const maxFields = 64

func (c Config) withDefaults() Config {
	if c.Metric == "" {
		c.Metric = Cosine
	}
	if c.M == 0 {
		c.M = 16
	}
	if c.EfConstruction == 0 {
		c.EfConstruction = 200
	}
	return c
}

func (c *Config) check() error {
	if c.Dim < 1 || c.Dim > maxDim {
		return invalid("dim must be 1 to %d", maxDim)
	}
	if c.Metric != L2 && c.Metric != Cosine {
		return invalid("metric must be %q or %q", L2, Cosine)
	}
	if c.M < 4 || c.M > 64 {
		return invalid("m must be 4 to 64")
	}
	if c.EfConstruction < c.M || c.EfConstruction > 10000 {
		return invalid("ef_construction must be m to 10000")
	}
	if len(c.Fields) > maxFields {
		return invalid("more than %d fields", maxFields)
	}
	for name, t := range c.Fields {
		if name == "" || len(name) > 256 || !utf8.ValidString(name) {
			return invalid("name of a field must be 1 to 256 bytes of UTF-8")
		}
		if t != String && t != Number && t != Bool {
			return invalid("type of field %q must be %q, %q or %q", name, String, Number, Bool)
		}
	}
	return nil
}

// distance converts a squared distance between stored vectors to what the
// metric calls the distance. For vectors of length 1, |a-b|² = 2 - 2 cos(a, b).
func (c *Config) distance(squared float32) float32 {
	if c.Metric == Cosine {
		return squared / 2
	}
	return float32(math.Sqrt(float64(squared)))
}
