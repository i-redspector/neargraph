package main

import (
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"time"

	"github.com/i-redspector/neargraph"
	"github.com/i-redspector/neargraph/internal/data"
)

// bench loads vectors into a new database and measures searches.
func bench(args []string) error {
	flags := flag.NewFlagSet("bench", flag.ExitOnError)
	n := flags.Int("n", 100000, "how many vectors to make up")
	dim := flags.Int("dim", 128, "length of the vectors")
	base := flags.String("base", "", "`file` in fvecs format to take the vectors from instead")
	query := flags.String("query", "", "`file` in fvecs format with the queries")
	truth := flags.String("truth", "", "`file` in ivecs format with the right answers. Without it, they are computed.")
	most := flags.Int("queries", 1000, "how many queries to use at most")
	k := flags.Int("k", 10, "how many neighbours to look for")
	batch := flags.Int("batch", 1000, "how many points to add at once")
	parent := flags.String("dir", "", "`directory` for the database, which is deleted afterwards. The default is the one for temporary files.")
	flags.Parse(args)

	var vectors, queries [][]float32
	if *base == "" {
		vectors = data.Clustered(*n, *dim, 1, 1)
		queries = data.Clustered(1000, *dim, 1, 2)
	} else {
		var err error
		if vectors, err = data.ReadFvecs(*base); err != nil {
			return err
		}
		if queries, err = data.ReadFvecs(*query); err != nil {
			return err
		}
	}
	queries = queries[:min(len(queries), *most)]
	var want [][]uint32
	if *truth != "" {
		var err error
		if want, err = data.ReadIvecs(*truth); err != nil {
			return err
		}
	} else {
		want = data.Truth(vectors, queries, *k)
	}

	dir, err := os.MkdirTemp(*parent, "neargraph-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	opts := &neargraph.Options{Logger: slog.New(slog.DiscardHandler)}
	db, err := neargraph.Open(dir, opts)
	if err != nil {
		return err
	}
	defer func() { db.Close() }()
	// The share of points with bucket < b is b/1000.
	c, err := db.Create("bench", neargraph.Config{
		Dim: len(vectors[0]), Metric: neargraph.L2,
		Fields: map[string]neargraph.FieldType{"bucket": neargraph.Number},
	})
	if err != nil {
		return err
	}
	bucket := func(i int) int { return i * 7919 % 1000 }

	fmt.Printf("%d vectors with %d elements, %d processors\n", len(vectors), len(vectors[0]), runtime.GOMAXPROCS(0))
	start := time.Now()
	points := make([]neargraph.Point, 0, *batch)
	for i, v := range vectors {
		points = append(points, neargraph.Point{ID: strconv.Itoa(i), Vector: v, Data: fmt.Appendf(nil, `{"bucket":%d}`, bucket(i))})
		if len(points) == *batch || i == len(vectors)-1 {
			if err := c.Upsert(points...); err != nil {
				return err
			}
			points = points[:0]
		}
	}
	load := time.Since(start)
	stats, _ := c.Stats()
	fmt.Printf("load        %.1f s, %.0f per second, %d checkpoints on the way\n", load.Seconds(), float64(len(vectors))/load.Seconds(), stats.Checkpoints)
	start = time.Now()
	if err := c.Checkpoint(); err != nil {
		return err
	}
	fmt.Printf("checkpoint  %.1f s\n", time.Since(start).Seconds())
	if err := db.Close(); err != nil {
		return err
	}
	fmt.Printf("disk        %.0f MB\n", float64(size(dir))/1e6)
	start = time.Now()
	if db, err = neargraph.Open(dir, opts); err != nil {
		return err
	}
	fmt.Printf("open        %.2f s\n", time.Since(start).Seconds())
	if c, err = db.Collection("bench"); err != nil {
		return err
	}

	// run checks the answers, then measures with one goroutine and with one for
	// each processor.
	run := func(name string, want [][]uint32, make func(q []float32) neargraph.Query) error {
		hits, total, scanned := 0, 0, 0
		for i, q := range queries {
			res, plan, err := c.Explain(make(q))
			if err != nil {
				return err
			}
			if plan.Scanned {
				scanned++
			}
			right := want[i][:min(*k, len(want[i]))]
			total += len(right)
			for _, h := range res {
				slot, _ := strconv.Atoi(h.ID)
				if slices.Contains(right, uint32(slot)) {
					hits++
				}
			}
		}
		var times []time.Duration
		start := time.Now()
		for _, q := range queries {
			t := time.Now()
			c.Search(make(q))
			times = append(times, time.Since(t))
		}
		one := float64(len(queries)) / time.Since(start).Seconds()
		slices.Sort(times)
		rounds := max(1, 4000/len(queries))
		start = time.Now()
		data.Parallel(rounds*len(queries), func(i int) { c.Search(make(queries[i%len(queries)])) })
		all := float64(rounds*len(queries)) / time.Since(start).Seconds()
		fmt.Printf("%-14s %8.4f %12.0f %12.0f %9.3f %9.3f %8.0f%%\n", name, float64(hits)/float64(total), one, all,
			ms(times[len(times)/2]), ms(times[len(times)*99/100]), 100*float64(scanned)/float64(len(queries)))
		return nil
	}
	fmt.Printf("\n%-14s %8s %12s %12s %9s %9s %9s\n", "", "recall", "1 thread/s", "all/s", "p50 ms", "p99 ms", "scanned")
	for _, ef := range []int{16, 32, 64, 128, 256} {
		err := run(fmt.Sprint("ef ", ef), want, func(q []float32) neargraph.Query {
			return neargraph.Query{Vector: q, K: *k, Ef: ef}
		})
		if err != nil {
			return err
		}
	}
	for _, permille := range []int{500, 100, 50, 20, 10, 1} {
		// The right answers among the points that match.
		var some [][]float32
		var number []uint32
		for i, v := range vectors {
			if bucket(i) < permille {
				some = append(some, v)
				number = append(number, uint32(i))
			}
		}
		want := data.Truth(some, queries, *k)
		for _, w := range want {
			for i, x := range w {
				w[i] = number[x]
			}
		}
		limit := float64(permille)
		err := run(fmt.Sprintf("filter %g%%", limit/10), want, func(q []float32) neargraph.Query {
			return neargraph.Query{Vector: q, K: *k, Filter: neargraph.Filter{"bucket": {Lt: &limit}}}
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func size(dir string) int64 {
	var total int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
