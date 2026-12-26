package neargraph

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/i-redspector/neargraph/internal/data"
	"github.com/i-redspector/neargraph/internal/vfs"
)

func quiet(changes int) *Options {
	return &Options{Logger: slog.New(slog.DiscardHandler), CheckpointChanges: changes}
}

var testConfig = Config{
	Dim: 5, Metric: L2, M: 4, EfConstruction: 20,
	Fields: map[string]FieldType{"color": String, "tags": String, "size": Number, "new": Bool},
}

// record is what the tests expect a point to be.
type record struct {
	vector []float32
	color  string
	tags   []string
	size   float64
	new    bool
	some   bool // whether there is any data
}

func randomRecord(r *rand.Rand) record {
	v := make([]float32, testConfig.Dim)
	for i := range v {
		v[i] = float32(r.IntN(20))
	}
	rec := record{vector: v, some: r.IntN(5) > 0}
	if rec.some {
		rec.color = []string{"red", "green", "blue"}[r.IntN(3)]
		for _, t := range []string{"a", "b", "c"} {
			if r.IntN(2) == 0 {
				rec.tags = append(rec.tags, t)
			}
		}
		rec.size = float64(r.IntN(100))
		rec.new = r.IntN(2) == 0
	}
	return rec
}

func (rec record) point(id string) Point {
	p := Point{ID: id, Vector: rec.vector}
	if rec.some {
		p.Data, _ = json.Marshal(map[string]any{"color": rec.color, "tags": rec.tags, "size": rec.size, "new": rec.new, "other": id})
	}
	return p
}

// randomFilter returns a filter and a function that does the same.
func randomFilter(r *rand.Rand) (Filter, func(record) bool) {
	low, high := float64(r.IntN(100)), float64(r.IntN(100))
	switch r.IntN(8) {
	case 0:
		return Filter{"color": Is("red")}, func(p record) bool { return p.color == "red" }
	case 1:
		return Filter{"tags": {In: []any{"a", "b"}, Not: []any{"c"}}}, func(p record) bool {
			return (slices.Contains(p.tags, "a") || slices.Contains(p.tags, "b")) && !slices.Contains(p.tags, "c")
		}
	case 2:
		return Filter{"size": {Gte: &low, Lt: &high}}, func(p record) bool { return p.some && p.size >= low && p.size < high }
	case 3:
		return Filter{"size": {Gt: &low, Lte: &high}, "new": Is(true)}, func(p record) bool { return p.size > low && p.size <= high && p.new }
	case 4:
		return Filter{"color": {Not: []any{"red"}}}, func(p record) bool { return p.some && p.color != "red" }
	case 5:
		return Filter{"size": {In: []any{low, high}}}, func(p record) bool { return p.some && (p.size == low || p.size == high) }
	case 6:
		return Filter{"new": {}, "tags": {In: []any{}}}, func(p record) bool { return false }
	}
	return nil, func(record) bool { return true }
}

// compare checks that a collection has exactly the points in want.
func compare(c *Collection, want map[string]record, r *rand.Rand) error {
	stats, err := c.Stats()
	if err != nil {
		return err
	}
	if stats.Points != len(want) {
		return fmt.Errorf("%d points instead of %d", stats.Points, len(want))
	}
	for id, rec := range want {
		p, ok, err := c.Get(id)
		if err != nil || !ok {
			return fmt.Errorf("point %q is missing, %v", id, err)
		}
		if w := rec.point(id); !slices.Equal(p.Vector, w.Vector) || string(p.Data) != string(w.Data) {
			return fmt.Errorf("point %q is %v %s instead of %v %s", id, p.Vector, p.Data, w.Vector, w.Data)
		}
	}
	for range 4 {
		q := randomRecord(r).vector
		filter, match := randomFilter(r)
		var dists []float32
		for _, rec := range want {
			if match(rec) {
				dists = append(dists, distance(q, rec.vector))
			}
		}
		slices.Sort(dists)
		dists = dists[:min(len(dists), 10)]
		hits, err := c.Search(Query{Vector: q, K: 10, Filter: filter, Exact: true})
		if err != nil {
			return err
		}
		if len(hits) != len(dists) {
			return fmt.Errorf("filter %v: %d hits instead of %d", filter, len(hits), len(dists))
		}
		for i, h := range hits {
			rec := want[h.ID]
			if h.Distance != dists[i] || h.Distance != distance(q, rec.vector) || !match(rec) || string(h.Data) != string(rec.point(h.ID).Data) {
				return fmt.Errorf("filter %v: hit %d is %v, distance should be %v", filter, i, h, dists[i])
			}
		}
		// The search in the graph can miss points, but not invent any.
		hits, err = c.Search(Query{Vector: q, K: 10, Filter: filter})
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, h := range hits {
			rec, ok := want[h.ID]
			if !ok || seen[h.ID] || !match(rec) || h.Distance != distance(q, rec.vector) {
				return fmt.Errorf("filter %v: search found %v, which is wrong", filter, h)
			}
			seen[h.ID] = true
		}
	}
	return nil
}

func distance(a, b []float32) float32 {
	var s float32
	for i := range a {
		s += (a[i] - b[i]) * (a[i] - b[i]) // exact, all are small integers
	}
	return float32(math.Sqrt(float64(s)))
}

// batch makes random changes to want and returns the calls for them.
func batch(r *rand.Rand, want map[string]record) (points []Point, ids []string) {
	id := func() string { return fmt.Sprint("p", r.IntN(150)) }
	if r.IntN(4) == 0 {
		for range 1 + r.IntN(10) {
			ids = append(ids, id())
			delete(want, ids[len(ids)-1])
		}
		return nil, ids
	}
	for range 1 + r.IntN(10) {
		id, rec := id(), randomRecord(r)
		points = append(points, rec.point(id))
		want[id] = rec
	}
	return points, nil
}

func do(c *Collection, points []Point, ids []string) error {
	if ids != nil {
		return c.Delete(ids...)
	}
	return c.Upsert(points...)
}

// Random changes, searches, checkpoints and restarts, compared with a map.
func TestModel(t *testing.T) {
	for seed := range uint64(8) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 1))
			dir := t.TempDir()
			db, err := Open(dir, quiet(200))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { db.Close() }()
			c, err := db.Create("test", testConfig)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]record{}
			for step := range 400 {
				switch r.IntN(30) {
				case 0:
					err = c.Checkpoint()
				case 1:
					if err = db.Close(); err == nil {
						if db, err = Open(dir, quiet(200)); err == nil {
							c, err = db.Collection("test")
						}
					}
				default:
					points, ids := batch(r, want)
					err = do(c, points, ids)
				}
				if err == nil && step%5 == 0 {
					err = compare(c, want, r)
				}
				if err != nil {
					t.Fatalf("step %d: %v", step, err)
				}
			}
		})
	}
}

// The power fails at a random moment, in a file system that then forgets
// anything that was not synced. All confirmed batches must be there afterwards,
// and the one that was not confirmed must be there completely or not at all.
// The same goes for calls that fail because of the disk.
func TestCrash(t *testing.T) {
	rounds := uint64(1000)
	if testing.Short() {
		rounds = 300
	}
	var crashed, failed, finished, kept, lost atomic.Int64
	data.Parallel(int(rounds), func(i int) {
		if t.Failed() {
			return
		}
		seed := uint64(i)
		r := rand.New(rand.NewPCG(seed, 2))
		fs := vfs.NewCrash(seed)
		want := map[string]record{}
		var before map[string]record // the batch that is not confirmed may be missing
		exists := false
		for range 3 {
			fs.CrashAfter(r.IntN(250))
			if r.IntN(3) == 0 {
				fs.FailAfter(r.IntN(150), errDisk)
			}
			err := func() error {
				db, err := open(fs, ".", quiet(40))
				if err != nil {
					return err
				}
				defer db.Close()
				c, err := db.Collection("test")
				if err == ErrNotFound && !exists {
					if c, err = db.Create("test", testConfig); err == nil {
						exists = true
					}
				}
				if err != nil {
					return err
				}
				// First see what is there.
				if err := compare(c, want, r); err != nil {
					if before == nil || compare(c, before, r) != nil {
						t.Errorf("seed %d: %v", seed, err)
						return nil
					}
					want = before
					lost.Add(1)
				} else if before != nil {
					kept.Add(1)
				}
				before = nil
				for range 60 {
					old := maps.Clone(want)
					points, ids := batch(r, want)
					if err := do(c, points, ids); err != nil {
						before = old
						if errors.Is(err, errDisk) {
							// Reading still works.
							if err := compare(c, before, r); err != nil {
								t.Errorf("seed %d, after a failed write: %v", seed, err)
							}
						}
						return err
					}
				}
				return nil
			}()
			if t.Failed() {
				return
			}
			if err == nil {
				finished.Add(1)
			} else if errors.Is(err, vfs.ErrCrash) {
				crashed.Add(1)
			} else if errors.Is(err, errDisk) {
				failed.Add(1)
			} else {
				t.Errorf("seed %d: %v", seed, err)
				return
			}
			fs = fs.Restart()
		}
	})
	t.Logf("%d crashes, %d failed writes, %d runs without either, last batch there %d times, not there %d times", crashed.Load(), failed.Load(), finished.Load(), kept.Load(), lost.Load())
}

// A new log is created, but can't be synced. The old one stays in use, and after
// a crash the new one may be there or not.
func TestFailedRotation(t *testing.T) {
	for seed := range uint64(200) {
		fs := vfs.NewCrash(seed)
		db, err := open(fs, ".", quiet(0))
		if err != nil {
			t.Fatal(err)
		}
		c, err := db.Create("test", testConfig)
		if err != nil {
			t.Fatal(err)
		}
		r := rand.New(rand.NewPCG(seed, 3))
		want := map[string]record{}
		change := func() error {
			rec := randomRecord(r)
			id := fmt.Sprint(len(want))
			err := c.Upsert(rec.point(id))
			if err == nil {
				want[id] = rec
			}
			return err
		}
		change()
		fs.FailAfter(1, errDisk)
		if err := c.Checkpoint(); !errors.Is(err, errDisk) {
			t.Fatal(err)
		}
		if err := change(); err != nil {
			t.Fatal(err)
		}
		fs.CrashAfter(0)
		if err := change(); !errors.Is(err, vfs.ErrCrash) {
			t.Fatal(err)
		}
		db.Close()
		if db, err = open(fs.Restart(), ".", quiet(0)); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		c, _ = db.Collection("test")
		if err := compare(c, want, r); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if err := errors.Join(change(), c.Checkpoint(), change(), compare(c, want, r), db.Close()); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
}

var errDisk = errors.New("no space left")

func files(t *testing.T, dir, prefix string) []string {
	names, err := filepath.Glob(filepath.Join(dir, "test", prefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// Damage each byte of a small database, one at a time. Opening it must fail,
// unless the byte doesn't matter or it is in the last log entry.
func TestDamage(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, quiet(0))
	if err != nil {
		t.Fatal(err)
	}
	c, err := db.Create("test", testConfig)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 1))
	want := map[string]record{}
	for i := range 12 {
		points, ids := batch(r, want)
		if err := do(c, points, ids); err != nil {
			t.Fatal(err)
		}
		if i == 8 {
			if err := c.Checkpoint(); err != nil {
				t.Fatal(err)
			}
		}
	}
	without := maps.Clone(want)
	want["last"] = randomRecord(r)
	if err := c.Upsert(want["last"].point("last")); err != nil {
		t.Fatal(err)
	}
	db.Close()

	for _, name := range append(files(t, dir, "checkpoint-"), files(t, dir, "log-")...) {
		good, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		opened := 0
		for at := range good {
			bad := slices.Clone(good)
			bad[at] ^= 1 << (at % 8)
			if err := os.WriteFile(name, bad, 0o600); err != nil {
				t.Fatal(err)
			}
			r, err := recoverFiles(vfs.OS{}, filepath.Join(dir, "test"))
			if err != nil {
				if !errors.Is(err, ErrCorrupt) {
					t.Fatalf("%s, byte %d: %v", name, at, err)
				}
				continue
			}
			opened++
			// Then it was between two sections, or in the last log entry.
			c := &Collection{cfg: *r.ix.cfg, ix: r.ix}
			expect := want
			if r.torn > 0 {
				expect = without
			}
			if err := compare(c, expect, rand.New(rand.NewPCG(1, 1))); err != nil {
				t.Fatalf("%s, byte %d, %d bytes dropped: %v", name, at, r.torn, err)
			}
			r.ix.unmap()
		}
		t.Logf("%s: %d bytes, opened with %d of them damaged", filepath.Base(name), len(good), opened)
		if err := os.WriteFile(name, good, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A log or checkpoint that is gone is noticed too.
	for _, name := range append(files(t, dir, "checkpoint-"), files(t, dir, "log-")...) {
		if err := os.Rename(name, name+"x"); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir, quiet(0)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("without %s: %v", name, err)
		}
		os.Rename(name+"x", name)
	}
	if db, err = Open(dir, quiet(0)); err != nil {
		t.Fatal(err)
	}
	db.Close()
}

// Writers, readers and checkpoints at the same time. Each writer changes its
// own point again and again. A search must always find exactly one version of
// each, and none that is older than what was confirmed before.
func TestConcurrent(t *testing.T) {
	db, err := Open(t.TempDir(), quiet(100))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := db.Create("test", Config{Dim: 2, Metric: L2, Fields: map[string]FieldType{"even": Bool}})
	if err != nil {
		t.Fatal(err)
	}
	const writers, versions = 8, 150
	var confirmed [writers]atomic.Int64
	put := func(w, version int) error {
		return c.Upsert(Point{
			ID: fmt.Sprint(w), Vector: []float32{float32(w), float32(version)},
			Data: fmt.Appendf(nil, `{"writer": %d, "version": %d, "even": %v}`, w, version, version%2 == 0),
		})
	}
	for w := range writers {
		if err := put(w, 0); err != nil {
			t.Fatal(err)
		}
	}
	// So many others that searches use the graph.
	var others []Point
	for i, v := range data.Clustered(3000, 2, 1, 1) {
		others = append(others, Point{ID: fmt.Sprint("other", i), Vector: []float32{v[0] + 1000, v[1]}})
	}
	if err := c.Upsert(others...); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg, readers sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for v := 1; v <= versions; v++ {
				if err := put(w, v); err != nil {
					t.Error(err)
					return
				}
				confirmed[w].Store(int64(v))
			}
		})
	}
	var scans, walks atomic.Int64
	for i := range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				var least [writers]int64
				for w := range least {
					least[w] = confirmed[w].Load()
				}
				hits, plan, err := c.Explain(Query{Vector: []float32{0, 0}, K: writers, Ef: 100, Exact: i == 0})
				if err != nil {
					t.Error(err)
					return
				}
				if plan.Scanned {
					scans.Add(1)
				} else {
					walks.Add(1)
				}
				var seen [writers]bool
				for _, h := range hits {
					var d struct{ Writer, Version int64 }
					if h.Data == nil || json.Unmarshal(h.Data, &d) != nil || seen[d.Writer] || d.Version < least[d.Writer] {
						t.Errorf("found %s %s, version %d was confirmed before", h.ID, h.Data, least[d.Writer])
						return
					}
					seen[d.Writer] = true
				}
				if len(hits) != writers {
					t.Errorf("%d hits, scanned: %v", len(hits), plan.Scanned)
					return
				}
			}
		})
	}
	wg.Wait()
	close(done)
	readers.Wait()
	s, _ := c.Stats()
	t.Logf("%d scans, %d walks, %+v", scans.Load(), walks.Load(), s)
	if s.Points != writers+len(others) || s.Checkpoints == 0 {
		t.Errorf("%+v", s)
	}
}
