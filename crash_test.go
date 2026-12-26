package neargraph

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-redspector/neargraph/internal/vfs"
)

// The power fails while a collection is created and dropped. Afterwards it must
// be there with all points or not at all.
func TestCrashCreateDrop(t *testing.T) {
	there, gone := 0, 0
	for seed := range uint64(2000) {
		r := rand.New(rand.NewPCG(seed, 4))
		fs := vfs.NewCrash(seed)
		want := map[string]record{}
		drop := r.IntN(2) == 0
		if !drop {
			fs.CrashAfter(r.IntN(12))
		}
		created, dropped := false, false
		func() {
			db, err := open(fs, ".", quiet(0))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			c, err := db.Create("test", testConfig)
			if err != nil {
				return
			}
			created = true
			points, ids := batch(r, want)
			if err := do(c, points, ids); err != nil {
				clear(want)
				return
			}
			if drop {
				fs.CrashAfter(r.IntN(6))
				dropped = db.Drop("test") == nil
			}
		}()
		db, err := open(fs.Restart(), ".", quiet(0))
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		c, err := db.Collection("test")
		switch {
		case err != nil && created && !drop:
			t.Fatalf("seed %d: collection is lost", seed)
		case err == nil && dropped:
			t.Fatalf("seed %d: collection is still there", seed)
		case err == nil:
			there++
			if s, _ := c.Stats(); s.Points != len(want) && len(want) > 0 {
				t.Fatalf("seed %d: %d points instead of %d", seed, s.Points, len(want))
			}
		default:
			gone++
			if _, err := db.Create("test", testConfig); err != nil {
				t.Fatalf("seed %d: %v", seed, err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("there %d times, not there %d times", there, gone)
}

const childDir = "NEARGRAPH_TEST_CHILD"

func TestMain(m *testing.M) {
	if dir := os.Getenv(childDir); dir != "" {
		child(dir)
	}
	os.Exit(m.Run())
}

// child writes points until it is killed, and prints the id of each one when it
// is confirmed.
func child(dir string) {
	db, err := Open(dir, quiet(300))
	if err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	c, err := db.Collection("test")
	if err == ErrNotFound {
		c, err = db.Create("test", Config{Dim: 3, Metric: L2, M: 4, EfConstruction: 20})
	}
	if err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				id := fmt.Sprintf("%d-%d-%d", os.Getpid(), w, i)
				if err := c.Upsert(Point{ID: id, Vector: []float32{float32(w), float32(i), 1}}); err != nil {
					fmt.Println("error", err)
					os.Exit(1)
				}
				os.Stdout.WriteString("ok " + id + "\n")
			}
		})
	}
	wg.Wait()
}

// The same with a real process and real files. The kernel survives, so this
// says nothing about syncs, but it tests the rest.
func TestKill(t *testing.T) {
	dir := t.TempDir()
	r := rand.New(rand.NewPCG(1, 1))
	confirmed := map[string]bool{}
	for range 12 {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), childDir+"="+dir)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(time.Duration(50+r.IntN(300))*time.Millisecond, func() { cmd.Process.Kill() })
		for s := bufio.NewScanner(out); s.Scan(); {
			if id, ok := strings.CutPrefix(s.Text(), "ok "); ok {
				confirmed[id] = true
			} else {
				t.Error(s.Text())
			}
		}
		cmd.Wait()

		db, err := Open(dir, quiet(300))
		if err != nil {
			t.Fatal(err)
		}
		c, err := db.Collection("test")
		if err != nil {
			if err == ErrNotFound && len(confirmed) == 0 {
				db.Close()
				continue
			}
			t.Fatal(err)
		}
		for id := range confirmed {
			if _, ok, _ := c.Get(id); !ok {
				t.Fatalf("point %s was confirmed and is lost", id)
			}
		}
		// Each of the 4 writers can have one point that it had not reported yet.
		if s, _ := c.Stats(); s.Points > len(confirmed)+12*4 {
			t.Errorf("%d points, %d were confirmed", s.Points, len(confirmed))
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d points", len(confirmed))
	if len(confirmed) == 0 {
		t.Error("nothing was written")
	}
}

func TestLock(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, quiet(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, quiet(0)); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Error(err)
	}
	db.Close()
	if db, err = Open(dir, quiet(0)); err != nil {
		t.Error(err)
	}
	db.Close()
}

// A checkpoint with good checksums but wrong content must lead to an error or
// to an index that works in some way, never to a panic.
func FuzzCheckpoint(f *testing.F) {
	fs := vfs.NewCrash(1)
	db, err := open(fs, ".", quiet(0))
	if err != nil {
		f.Fatal(err)
	}
	c, err := db.Create("test", testConfig)
	if err != nil {
		f.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 1))
	want := map[string]record{}
	for range 12 {
		points, ids := batch(r, want)
		if err := do(c, points, ids); err != nil {
			f.Fatal(err)
		}
	}
	if err := errors.Join(c.Checkpoint(), db.Close()); err != nil {
		f.Fatal(err)
	}
	good, _, err := fs.Map("test/" + checkpointName(2))
	if err != nil {
		f.Fatal(err)
	}
	size := int(binary.LittleEndian.Uint32(good[len(good)-16:]))
	dir := good[len(good)-16-size : len(good)-16]
	f.Add(uint32(100), uint32(7), dir)
	f.Add(uint32(200), uint32(1<<31), dir)
	f.Fuzz(func(t *testing.T, at, change uint32, dir []byte) {
		body := append([]byte(nil), good[:len(good)-16-size]...)
		at = at % uint32(len(body)/4) * 4
		binary.LittleEndian.PutUint32(body[at:], binary.LittleEndian.Uint32(body[at:])^change)
		// Repair the checksums.
		var d directory
		if json.Unmarshal(dir, &d) != nil {
			return
		}
		for name, s := range d.Sections {
			if s.Offset >= 0 && s.Size >= 0 && s.Offset <= int64(len(body)) && s.Size <= int64(len(body))-s.Offset {
				s.Sum = crc32.Checksum(body[s.Offset:s.Offset+s.Size], castagnoli)
				d.Sections[name] = s
			}
		}
		dir, err := json.Marshal(d)
		if err != nil {
			return
		}
		file := append(body, dir...)
		file = binary.LittleEndian.AppendUint32(file, uint32(len(dir)))
		file = binary.LittleEndian.AppendUint32(file, crc32.Checksum(dir, castagnoli))
		file = append(file, checkpointMagic...)

		ix, next, err := parse(file)
		if err != nil {
			if !errors.Is(err, ErrCorrupt) {
				t.Error(err)
			}
			return
		}
		cfg := ix.cfg
		q := make([]float32, cfg.Dim)
		q[0] = 1
		for _, exact := range []bool{false, true} {
			ix.search(q, 5, 20, nil, exact)
		}
		ix.graph.Search(q, 5, 20, nil, 1000)
		p := Point{ID: "p1", Vector: q}
		o, err := cfg.upsert(&p)
		if err != nil {
			t.Fatal(err)
		}
		ix.apply([]op{o, {remove: true, id: "p2"}})
		if err := ix.save(vfs.NewCrash(1), "x", ix.snapshot(next)); err != nil {
			t.Error(err)
		}
	})
}
