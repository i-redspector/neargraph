package wal

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/i-redspector/neargraph/internal/vfs"
)

// record makes a log with n frames and returns it with their positions.
func record(t testing.TB, n int) (data []byte, starts []int) {
	fs := vfs.NewCrash(1)
	f, err := fs.Create("log")
	if err != nil {
		t.Fatal(err)
	}
	w := NewWriter(f, 0, 7)
	for i := range n {
		starts = append(starts, int(w.Size()))
		if err := w.Append(fmt.Appendf(nil, "entry %d ", i), bytes.Repeat([]byte{byte(i)}, 10*i)); err != nil {
			t.Fatal(err)
		}
	}
	data, _, err = fs.Map("log")
	if err != nil || int64(len(data)) != w.Size() {
		t.Fatal(len(data), w.Size(), err)
	}
	return data, append(starts, len(data))
}

func count(data []byte) (n int, size int64, err error) {
	size, next, err := Read(data, 7, func(content []byte) error {
		if want := fmt.Appendf(nil, "entry %d ", n); !bytes.HasPrefix(content, want) || len(content) != len(want)+10*n {
			return fmt.Errorf("frame %d is %q", n, content)
		}
		n++
		return nil
	})
	if next != uint64(7+n) {
		return n, size, fmt.Errorf("next is %d after %d frames", next, n)
	}
	return n, size, err
}

func TestCut(t *testing.T) {
	data, starts := record(t, 6)
	for cut := range len(data) + 1 {
		want, _ := slices.BinarySearch(starts, cut+1)
		want--
		n, size, err := count(data[:cut])
		if err != nil || n != want || size != int64(starts[want]) {
			t.Fatalf("cut at %d: %d frames, %d bytes, %v", cut, n, size, err)
		}
	}
}

// Any damaged byte must be noticed. In the last frame it looks like a write
// that was cut short, in all others it is an error.
func TestDamage(t *testing.T) {
	data, starts := record(t, 6)
	for at := range data {
		for _, flip := range []byte{1, 0x80, 0xff} {
			data[at] ^= flip
			n, _, err := count(data)
			data[at] ^= flip
			if at >= starts[5] {
				if err != nil || n != 5 {
					t.Fatalf("byte %d in the last frame: %d frames, %v", at, n, err)
				}
			} else if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("byte %d: %d frames, %v", at, n, err)
			}
		}
	}
}

func TestMissingFrame(t *testing.T) {
	data, starts := record(t, 4)
	if _, _, err := count(slices.Delete(slices.Clone(data), starts[1], starts[2])); !errors.Is(err, ErrCorrupt) {
		t.Error(err)
	}
}

func TestErrorStays(t *testing.T) {
	broken := errors.New("broken")
	for n := range 2 {
		fs := vfs.NewCrash(1)
		f, _ := fs.Create("log")
		w := NewWriter(f, 0, 0)
		fs.FailAfter(n, broken)
		for range 2 {
			if err := w.Append([]byte("x")); !errors.Is(err, broken) {
				t.Errorf("got %v", err)
			}
		}
	}
}

func FuzzRead(f *testing.F) {
	data, _ := record(f, 3)
	f.Add(data)
	f.Fuzz(func(t *testing.T, data []byte) {
		size, _, err := Read(data, 7, func([]byte) error { return nil })
		if size > int64(len(data)) || err != nil && !errors.Is(err, ErrCorrupt) {
			t.Error(size, err)
		}
	})
}
