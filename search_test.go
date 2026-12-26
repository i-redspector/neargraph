package neargraph

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/i-redspector/neargraph/internal/data"
)

func newCollection(t *testing.T, cfg Config) *Collection {
	t.Helper()
	db, err := Open(t.TempDir(), quiet(0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := db.Create("test", cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ids(hits []Hit) []string {
	var res []string
	for _, h := range hits {
		res = append(res, h.ID)
	}
	return res
}

// The planner has to choose between scan and graph. Either way, the result must
// be good, and a bad choice must not cost much.
func TestPlan(t *testing.T) {
	const n = 20000
	c := newCollection(t, Config{Dim: 32, Metric: L2, EfConstruction: 80, Fields: map[string]FieldType{"i": Number, "side": String}})
	var points []Point
	for i, v := range data.Clustered(n, 32, 1, 1) {
		side := "left"
		if v[0] > 0 {
			side = "right"
		}
		points = append(points, Point{ID: fmt.Sprint(i), Vector: v, Data: fmt.Appendf(nil, `{"i": %d, "side": %q}`, i, side)})
	}
	if err := c.Upsert(points...); err != nil {
		t.Fatal(err)
	}
	queries := data.Clustered(100, 32, 1, 2)
	for _, test := range []struct {
		filter  func(q []float32) Filter
		scanned bool
	}{
		{func([]float32) Filter { return nil }, false},
		{func([]float32) Filter { return Filter{"i": {Lt: new(float64(n / 2))}} }, false},
		{func([]float32) Filter { return Filter{"i": {Lt: new(float64(n / 100))}} }, true},
		// Only points on the other side, so none is near.
		{func(q []float32) Filter {
			if q[0] > 0 {
				return Filter{"side": Is("left")}
			}
			return Filter{"side": Is("right")}
		}, false},
	} {
		hits, scanned, most := 0, 0, 0
		for _, v := range queries {
			q := Query{Vector: v, Filter: test.filter(v)}
			got, plan, err := c.Explain(q)
			if err != nil {
				t.Fatal(err)
			}
			q.Exact = true
			want, err := c.Search(q)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids(got) {
				if slices.Contains(ids(want), id) {
					hits++
				}
			}
			if plan.Scanned {
				scanned++
			}
			most = max(most, plan.Visited)
			if plan.Visited > plan.Matches+100 {
				t.Errorf("looked at %d points in the graph, %d match", plan.Visited, plan.Matches)
			}
		}
		t.Logf("recall %.3f, %d of 100 scanned, at most %d points visited", float64(hits)/1000, scanned, most)
		if hits < 980 {
			t.Errorf("recall is %.3f", float64(hits)/1000)
		}
		if test.scanned != (scanned == 100) {
			t.Errorf("%d of 100 were scanned", scanned)
		}
	}
}

func TestCosine(t *testing.T) {
	c := newCollection(t, Config{Dim: 2})
	err := c.Upsert(
		Point{ID: "same", Vector: []float32{10, 10}},
		Point{ID: "right angle", Vector: []float32{-1, 1}},
		Point{ID: "opposite", Vector: []float32{-0.1, -0.1}},
	)
	if err != nil {
		t.Fatal(err)
	}
	hits, err := c.Search(Query{Vector: []float32{3, 3}})
	if err != nil || !slices.Equal(ids(hits), []string{"same", "right angle", "opposite"}) {
		t.Fatal(hits, err)
	}
	for i, want := range []float64{0, 1, 2} {
		if math.Abs(float64(hits[i].Distance)-want) > 1e-6 {
			t.Errorf("distance of %q is %v, want %v", hits[i].ID, hits[i].Distance, want)
		}
	}
}

func TestInvalid(t *testing.T) {
	c := newCollection(t, testConfig)
	good := []float32{1, 2, 3, 4, 5}
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	for name, p := range map[string]Point{
		"no id":        {Vector: good},
		"long id":      {ID: strings.Repeat("x", 2000), Vector: good},
		"id not UTF-8": {ID: "\xff", Vector: good},
		"no vector":    {ID: "a"},
		"short vector": {ID: "a", Vector: good[:4]},
		"NaN":          {ID: "a", Vector: []float32{1, 2, 3, 4, nan}},
		"infinity":     {ID: "a", Vector: []float32{1, 2, 3, 4, inf}},
		"too long":     {ID: "a", Vector: []float32{1, 2, 3, 4, 1e19}},
		"no JSON":      {ID: "a", Vector: good, Data: []byte(`{`)},
		"no object":    {ID: "a", Vector: good, Data: []byte(`[1]`)},
		"null":         {ID: "a", Vector: good, Data: []byte(`null`)},
		"not UTF-8":    {ID: "a", Vector: good, Data: []byte("{\"x\": \"\xff\xff\xff\xff\"}")},
		"wrong type":   {ID: "a", Vector: good, Data: []byte(`{"size": "1"}`)},
		"wrong list":   {ID: "a", Vector: good, Data: []byte(`{"tags": ["a", 1]}`)},
		"too much":     {ID: "a", Vector: good, Data: []byte(`{"x": "` + strings.Repeat("x", maxData) + `"}`)},
	} {
		if err := c.Upsert(Point{ID: "good", Vector: good}, p); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if s, _ := c.Stats(); s.Points != 0 {
		t.Errorf("%d points were stored", s.Points)
	}
	for name, q := range map[string]Query{
		"no vector":     {},
		"negative k":    {Vector: good, K: -1},
		"large ef":      {Vector: good, Ef: 1e6},
		"unknown field": {Vector: good, Filter: Filter{"x": Is(1)}},
		"wrong type":    {Vector: good, Filter: Filter{"color": Is(1)}},
		"not a number":  {Vector: good, Filter: Filter{"color": {Lt: new(1.0)}}},
	} {
		if _, err := c.Search(q); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The distance of the longest vectors that are allowed is still finite.
func TestLargest(t *testing.T) {
	c := newCollection(t, Config{Dim: 1, Metric: L2})
	x := float32(math.Sqrt(maxNorm2)) * 0.999999
	if err := c.Upsert(Point{ID: "a", Vector: []float32{x}}, Point{ID: "b", Vector: []float32{-x}}); err != nil {
		t.Fatal(err)
	}
	hits, err := c.Search(Query{Vector: []float32{x}})
	if err != nil || len(hits) != 2 || math.IsInf(float64(hits[1].Distance), 0) {
		t.Error(hits, err)
	}
}

func TestConditionJSON(t *testing.T) {
	two, five := 2.0, 5.0
	for in, want := range map[string]Condition{
		`"x"`:                       Is("x"),
		`true`:                      Is(true),
		`2`:                         Is(2.0),
		`{"in": ["a", "b"]}`:        {In: []any{"a", "b"}},
		`{"in": []}`:                {In: []any{}},
		`{"not": "a"}`:              {Not: []any{"a"}},
		`{"not": [1, 2], "gte": 2}`: {Not: []any{1.0, 2.0}, Gte: &two},
		` {"gt": 2, "lte": 5}`:      {Gt: &two, Lte: &five},
		`{"lt": 5}`:                 {Lt: &five},
		`{}`:                        {},
	} {
		var got Condition
		if err := json.Unmarshal([]byte(in), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v", in, got, err)
		}
		b, err := json.Marshal(got)
		var again Condition
		if err != nil || json.Unmarshal(b, &again) != nil || !reflect.DeepEqual(again, want) {
			t.Errorf("%s was written as %s", in, b)
		}
	}
	for _, in := range []string{`null`, `[1]`, `{"gt": "x"}`, `{"eq": 1}`} {
		var c Condition
		if err := json.Unmarshal([]byte(in), &c); err == nil {
			t.Errorf("%s was read as %+v", in, c)
		}
	}
}

// The log format relies on this, see package wal.
func TestNoMagic(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 1))
	cfg := Config{Dim: 3, Metric: L2}.withDefaults()
	stored := 0
	for range 200000 {
		p := Point{ID: strings.Repeat("\u07ff\U0010ffff", 1+r.IntN(80)), Vector: make([]float32, 3), Data: []byte("{}")}
		for i := range p.Vector {
			// Random bits with many ones.
			p.Vector[i] = math.Float32frombits(r.Uint32() | r.Uint32() | r.Uint32())
		}
		o, err := cfg.upsert(&p)
		if err != nil {
			continue
		}
		stored++
		remove := op{remove: true, id: p.ID}
		b := remove.encode(o.encode(nil))
		if strings.Contains(string(b), "\xff\xff\xff\xff") {
			t.Fatalf("%x", b)
		}
		ops, err := cfg.decode(b)
		if err != nil || len(ops) != 2 || ops[0].id != p.ID || !slices.Equal(ops[0].vector, o.vector) || !ops[1].remove {
			t.Fatal(ops, err)
		}
	}
	if stored < 100 {
		t.Errorf("only %d vectors were valid", stored)
	}
}
