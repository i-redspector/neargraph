package neargraph

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"slices"
	"unsafe"

	"github.com/i-redspector/neargraph/internal/graph"
	"github.com/i-redspector/neargraph/internal/grid"
	"github.com/i-redspector/neargraph/internal/vfs"
)

// A checkpoint is a file with all live points of a collection and the graph:
//
//	magic, 8 bytes
//	sections, each at a multiple of 64 bytes
//	directory in JSON
//	length and CRC-32C of the directory, uint32 each
//	magic
//
// The sections are arrays as they are in memory, so opening a checkpoint means
// to map the file and to point into it.
const checkpointMagic = "NEARGR01"

const align = 64

type directory struct {
	Config   Config             `json:"config"`
	Next     uint64             `json:"next"` // first log entry that is not in here
	Points   int                `json:"points"`
	Entry    uint64             `json:"entry"` // of the graph
	Rows     int                `json:"rows"`  // in the upper layers
	Sections map[string]section `json:"sections"`
}

type section struct {
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
	Sum    uint32 `json:"crc32c"`
}

// ErrCorrupt means that a file of the database was damaged.
var ErrCorrupt = errors.New("file is damaged")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// syncEvery is how much is written before it is synced. Without that, the
// system collects gigabytes and then lets the log wait until all is on disk.
const syncEvery = 32 << 20

// checkpointWriter writes sections. After an error it does nothing more.
type checkpointWriter struct {
	file   vfs.File
	buf    *bufio.Writer
	offset int64
	synced int64
	dir    directory
	name   string // of the current section
	start  int64
	sum    uint32
	err    error
}

func (w *checkpointWriter) raw(b []byte) {
	if w.err != nil {
		return
	}
	_, w.err = w.buf.Write(b)
	w.offset += int64(len(b))
	if w.err == nil && w.offset-w.synced >= syncEvery {
		if w.err = w.buf.Flush(); w.err == nil {
			w.err = w.file.Sync()
		}
		w.synced = w.offset
	}
}

func (w *checkpointWriter) write(b []byte) {
	w.sum = crc32.Update(w.sum, castagnoli, b)
	w.raw(b)
}

func (w *checkpointWriter) begin(name string) {
	w.raw(make([]byte, (align-w.offset%align)%align))
	w.name, w.start, w.sum = name, w.offset, 0
}

func (w *checkpointWriter) end() {
	w.dir.Sections[w.name] = section{w.start, w.offset - w.start, w.sum}
}

func writeSection[T number](w *checkpointWriter, name string, data []T) {
	w.begin(name)
	w.write(bytesOf(data))
	w.end()
}

// writeStrings writes n strings one after the other, and where each ends.
func writeStrings(w *checkpointWriter, name string, n int, at func(i int) string) {
	ends := make([]uint64, n)
	total := uint64(0)
	w.begin(name)
	for i := range n {
		s := at(i)
		w.write(unsafe.Slice(unsafe.StringData(s), len(s)))
		total += uint64(len(s))
		ends[i] = total
	}
	w.end()
	writeSection(w, name+".ends", ends)
}

// snapshot is what a checkpoint will contain.
type snapshot struct {
	next uint64
	size int // slots
	live grid.Bitmap
}

// snapshot must be called while no batch is applied. It doesn't copy much.
func (ix *index) snapshot(next uint64) *snapshot {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return &snapshot{next: next, size: ix.size, live: ix.live.Snapshot(ix.size)}
}

// save writes a checkpoint to a new file and syncs it. The index may change in
// the meantime.
func (ix *index) save(fs vfs.FS, name string, snap *snapshot) error {
	f, err := fs.Create(name)
	if err != nil {
		return err
	}
	w := &checkpointWriter{file: f, buf: bufio.NewWriterSize(f, 1<<20)}
	w.raw([]byte(checkpointMagic))
	ix.write(w, snap)
	dir, err := json.Marshal(w.dir)
	if w.err == nil {
		w.err = err
	}
	tail := binary.LittleEndian.AppendUint32(dir, uint32(len(dir)))
	tail = binary.LittleEndian.AppendUint32(tail, crc32.Checksum(dir, castagnoli))
	w.raw(append(tail, checkpointMagic...))
	if w.err == nil {
		w.err = w.buf.Flush()
	}
	if w.err == nil {
		w.err = f.Sync()
	}
	return errors.Join(w.err, f.Close())
}

func (ix *index) write(w *checkpointWriter, snap *snapshot) {
	// The live points move together and get new numbers, in the same order.
	order := make([]uint32, 0, snap.live.Count())
	number := make([]uint32, snap.size)
	for slot := range uint32(snap.size) {
		if snap.live.Has(slot) {
			number[slot] = uint32(len(order))
			order = append(order, slot)
		}
	}
	n := len(order)
	w.dir = directory{Config: *ix.cfg, Next: snap.next, Points: n, Sections: map[string]section{}}

	g := ix.graph.Without(snap.size, snap.live)
	parts := g.Export(order, number)
	w.dir.Entry, w.dir.Rows = parts.Entry, len(parts.Upper)/(1+ix.cfg.M)
	writeSection(w, "links", parts.Links)
	writeSection(w, "levels", parts.Levels)
	writeSection(w, "uppers", parts.Uppers)
	writeSection(w, "upper", parts.Upper)
	parts = graph.Parts{}

	w.begin("vectors")
	for _, slot := range order {
		w.write(bytesOf(ix.graph.Row(slot)))
	}
	w.end()
	writeStrings(w, "ids", n, func(i int) string { return *ix.ids.At(order[i]) })
	writeStrings(w, "data", n, func(i int) string { return *ix.data.At(order[i]) })

	for i, name := range ix.cfg.fieldNames() {
		name = "field." + name
		c := ix.columns[i]
		if c.numbers != nil {
			numbers := make([]float64, n)
			for i, slot := range order {
				numbers[i] = *c.numbers.At(slot)
			}
			writeSection(w, name, numbers)
			continue
		}
		// Lists only grow, so it is enough to copy where they are now.
		type list struct {
			term  string
			slots []uint32
		}
		ix.mu.RLock()
		lists := make([]list, 0, len(c.terms))
		for term, slots := range c.terms {
			lists = append(lists, list{term, slots})
		}
		ix.mu.RUnlock()
		var slots []uint32
		var ends []uint64
		lists = slices.DeleteFunc(lists, func(l list) bool {
			before := len(slots)
			for _, slot := range l.slots {
				if snap.live.Has(slot) {
					slots = append(slots, number[slot])
				}
			}
			if len(slots) == before {
				return true
			}
			ends = append(ends, uint64(len(slots)))
			return false
		})
		writeSection(w, name, slots)
		writeSection(w, name+".lists", ends)
		writeStrings(w, name+".terms", len(lists), func(i int) string { return lists[i].term })
	}
}

// load opens a checkpoint. The index uses the file until its unmap is called.
func load(fs vfs.FS, name string) (ix *index, next uint64, err error) {
	data, unmap, err := fs.Map(name)
	if err != nil {
		return nil, 0, err
	}
	ix, next, err = parse(data)
	if err != nil {
		unmap()
		return nil, 0, fmt.Errorf("%s: %w", name, err)
	}
	ix.unmap = unmap
	return ix, next, nil
}

func damaged(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}

// parse makes an index that uses data. It must reject everything that would
// lead to a panic later.
func parse(data []byte) (*index, uint64, error) {
	const tail = 8 + len(checkpointMagic)
	if len(data) < len(checkpointMagic)+tail ||
		string(data[:len(checkpointMagic)]) != checkpointMagic ||
		string(data[len(data)-len(checkpointMagic):]) != checkpointMagic {
		return nil, 0, damaged("not a complete checkpoint")
	}
	body, end := data[:len(data)-tail], data[len(data)-tail:]
	size := int64(binary.LittleEndian.Uint32(end))
	if size > int64(len(body)) {
		return nil, 0, damaged("directory has %d bytes", size)
	}
	raw := body[int64(len(body))-size:]
	if crc32.Checksum(raw, castagnoli) != binary.LittleEndian.Uint32(end[4:]) {
		return nil, 0, damaged("wrong checksum of the directory")
	}
	var dir directory
	if err := json.Unmarshal(raw, &dir); err != nil {
		return nil, 0, damaged("directory: %v", err)
	}
	r := &checkpointReader{data: body, dir: &dir}
	r.check()
	ix := r.index()
	if r.err != nil {
		return nil, 0, r.err
	}
	return ix, dir.Next, nil
}

type checkpointReader struct {
	data []byte
	dir  *directory
	err  error
}

func (r *checkpointReader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = damaged(format, args...)
	}
}

// check compares the checksums of all sections.
func (r *checkpointReader) check() {
	cfg := &r.dir.Config
	if err := cfg.check(); err != nil {
		r.fail("config: %v", err)
	}
	if r.dir.Points < 0 || r.dir.Points > maxSlots || r.dir.Rows < 0 || r.dir.Rows > maxSlots {
		r.fail("%d points, %d rows", r.dir.Points, r.dir.Rows)
	}
	names := make([]string, 0, len(r.dir.Sections))
	for name, s := range r.dir.Sections {
		if s.Offset < 0 || s.Size < 0 || s.Offset%align != 0 || s.Offset > int64(len(r.data)) || s.Size > int64(len(r.data))-s.Offset {
			r.fail("section %q is outside of the file", name)
			return
		}
		names = append(names, name)
	}
	good := make([]bool, len(names))
	parallel(len(names), func(i int) {
		s := r.dir.Sections[names[i]]
		good[i] = crc32.Checksum(r.data[s.Offset:s.Offset+s.Size], castagnoli) == s.Sum
	})
	for i, ok := range good {
		if !ok {
			r.fail("wrong checksum of section %q", names[i])
		}
	}
}

// readSection returns a section. If n is not negative, it must have n elements.
func readSection[T number](r *checkpointReader, name string, n int) []T {
	if r.err != nil {
		return nil
	}
	s, ok := r.dir.Sections[name]
	var t T
	width := int64(unsafe.Sizeof(t))
	if !ok || s.Size%width != 0 || n >= 0 && s.Size/width != int64(n) {
		r.fail("section %q is missing or has the wrong size", name)
		return nil
	}
	return viewOf[T](r.data[s.Offset : s.Offset+s.Size])
}

func (r *checkpointReader) strings(name string, n int) func(i int) string {
	text := readSection[uint8](r, name, -1)
	ends := readSection[uint64](r, name+".ends", n)
	r.ascending(name, ends, len(text))
	return func(i int) string {
		start := uint64(0)
		if i > 0 {
			start = ends[i-1]
		}
		if start == ends[i] {
			return ""
		}
		return unsafe.String(&text[start], ends[i]-start)
	}
}

// ascending checks that ends divide an array with the given length.
func (r *checkpointReader) ascending(name string, ends []uint64, length int) {
	last := uint64(0)
	for _, e := range ends {
		if e < last {
			r.fail("section %q has parts with a negative size", name)
		}
		last = e
	}
	if last != uint64(length) {
		r.fail("section %q is divided in a wrong way", name)
	}
}

func (r *checkpointReader) index() *index {
	if r.err != nil {
		return nil
	}
	cfg, n := &r.dir.Config, r.dir.Points
	ix := newIndex(cfg)
	g, err := graph.Import(cfg.params(), n, graph.Parts{
		Entry:   r.dir.Entry,
		Vectors: readSection[float32](r, "vectors", -1),
		Links:   readSection[uint32](r, "links", -1),
		Levels:  readSection[uint8](r, "levels", n),
		Uppers:  readSection[uint32](r, "uppers", n),
		Upper:   readSection[uint32](r, "upper", r.dir.Rows*(1+cfg.M)),
	})
	if err != nil {
		r.fail("graph: %v", err)
	}
	ids := r.strings("ids", n)
	data := r.strings("data", n)
	if r.err != nil {
		return nil
	}
	ix.graph = g
	ix.size = n
	ix.ids.Grow(n)
	ix.data.Grow(n)
	ix.died.Grow(n)
	ix.live.Grow(n)
	ix.slots = make(map[string]uint32, n)
	for i := range n {
		slot := uint32(i)
		id := ids(i)
		*ix.ids.At(slot) = id
		*ix.data.At(slot) = data(i)
		ix.slots[id] = slot
		ix.live.Set(slot)
	}
	if len(ix.slots) != n {
		r.fail("an id occurs twice")
	}
	for i, name := range cfg.fieldNames() {
		name = "field." + name
		c := ix.columns[i]
		if c.numbers != nil {
			if numbers := readSection[float64](r, name, n); r.err == nil {
				c.numbers = grid.From(1, n, numbers)
			}
			continue
		}
		slots := readSection[uint32](r, name, -1)
		lists := readSection[uint64](r, name+".lists", -1)
		terms := r.strings(name+".terms", len(lists))
		r.ascending(name+".lists", lists, len(slots))
		for _, slot := range slots {
			if int(slot) >= n {
				r.fail("section %q names point %d of %d", name, slot, n)
			}
		}
		if r.err != nil {
			return nil
		}
		start := uint64(0)
		for i, end := range lists {
			// With the limit to the capacity, append copies the list.
			c.terms[terms(i)] = slots[start:end:end]
			start = end
		}
	}
	return ix
}

// maxSlots is how many slots a collection can have.
const maxSlots = math.MaxUint32 - 1
