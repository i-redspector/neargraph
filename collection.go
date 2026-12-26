package neargraph

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/i-redspector/neargraph/internal/vfs"
	"github.com/i-redspector/neargraph/internal/wal"
)

// ErrClosed is returned for calls after Close or Drop.
var ErrClosed = errors.New("closed")

// Collection is a set of points with vectors of the same length. All methods
// can be called from several goroutines at once.
type Collection struct {
	name string
	cfg  Config
	fs   vfs.FS
	dir  string
	opts Options

	// swap protects ix. Whoever uses the index holds it for reading, until all
	// that may point into its file is copied.
	swap sync.RWMutex
	ix   *index

	requests chan *request
	control  chan func()   // for the writer, between batches
	closing  chan struct{} // closed by stop
	stopped  chan struct{} // closed when the writer has ended
	stop     func()

	// Only the writer uses these.
	log     *wal.Writer
	segment uint64 // number of the current log file
	since   int    // changes since the last checkpoint
	retry   int    // no checkpoint before since is that large

	checkpointing atomic.Bool
	checkpoints   sync.WaitGroup
	failed        atomic.Pointer[error] // why writing is no longer possible
	stats         struct{ checkpoints, frames, changes atomic.Int64 }
}

type request struct {
	ops     []op
	encoded []byte
	done    chan error
}

// Files of a collection. A checkpoint with some number holds all changes from
// the logs with lower numbers.
func checkpointName(n uint64) string { return fmt.Sprintf("checkpoint-%08d", n) }
func logName(n uint64) string        { return fmt.Sprintf("log-%08d", n) }

const tmpSuffix = ".tmp"

// createFiles writes the files of an empty collection.
func createFiles(fs vfs.FS, dir string, cfg *Config) error {
	ix := newIndex(cfg)
	if err := ix.save(fs, path.Join(dir, checkpointName(1)), ix.snapshot(1)); err != nil {
		return err
	}
	if err := createLog(fs, dir, 1); err != nil {
		return err
	}
	return fs.SyncDir(dir)
}

func createLog(fs vfs.FS, dir string, n uint64) error {
	f, err := fs.Create(path.Join(dir, logName(n)))
	if err != nil {
		return err
	}
	return f.Close()
}

// numbered finds files like checkpoint-00000012 and returns the numbers in
// ascending order.
func numbered(names []string, prefix string) []uint64 {
	var res []uint64
	for _, name := range names {
		if s, ok := strings.CutPrefix(name, prefix); ok {
			if n, err := strconv.ParseUint(s, 10, 64); err == nil && name == fmt.Sprintf("%s%08d", prefix, n) {
				res = append(res, n)
			}
		}
	}
	slices.Sort(res)
	return res
}

// recovered is what the files of a collection contain.
type recovered struct {
	ix      *index
	next    uint64 // number of the next log entry
	segment uint64 // the last log
	size    int64  // valid bytes in it
	torn    int64  // bytes behind that
	since   int    // changes that are not in the checkpoint
	old     []string
}

// recoverFiles reads the files of a collection. It changes none.
func recoverFiles(fs vfs.FS, dir string) (r *recovered, err error) {
	names, err := fs.List(dir)
	if err != nil {
		return nil, err
	}
	checkpoints, logs := numbered(names, "checkpoint-"), numbered(names, "log-")
	if len(checkpoints) == 0 {
		return nil, fmt.Errorf("%s: %w", dir, damaged("no checkpoint"))
	}
	first := checkpoints[len(checkpoints)-1]
	r = &recovered{segment: first}
	for _, name := range names {
		n, isLog := strings.CutPrefix(name, "log-")
		if !isLog {
			n, _ = strings.CutPrefix(name, "checkpoint-")
		}
		if i, err := strconv.ParseUint(n, 10, 64); err == nil && i < first || strings.HasSuffix(name, tmpSuffix) {
			r.old = append(r.old, name)
		}
	}
	logs = slices.DeleteFunc(logs, func(n uint64) bool { return n < first })
	if len(logs) == 0 || logs[0] != first {
		return nil, fmt.Errorf("%s: %w", dir, damaged("%s is missing", logName(first)))
	}

	sizes := map[uint64]int64{}
	for _, n := range logs {
		if sizes[n], err = fs.Size(path.Join(dir, logName(n))); err != nil {
			return nil, err
		}
	}
	// The power can fail after a new log is created and before anything is in
	// it. Then the one before is still the current one.
	for len(logs) > 1 && sizes[logs[len(logs)-1]] == 0 {
		r.old = append(r.old, logName(logs[len(logs)-1]))
		logs = logs[:len(logs)-1]
	}

	if r.ix, r.next, err = load(fs, path.Join(dir, checkpointName(first))); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			r.ix.unmap()
			r = nil
		}
	}()
	for i, n := range logs {
		if n != first+uint64(i) {
			return r, fmt.Errorf("%s: %w", dir, damaged("%s is missing", logName(first+uint64(i))))
		}
		name := path.Join(dir, logName(n))
		var count int
		r.segment = n
		r.size, r.next, r.torn, count, err = r.ix.replay(fs, name, 0, r.next)
		if err != nil {
			return r, err
		}
		r.since += count
		// The next log is created when this one is complete.
		if r.torn > 0 && i < len(logs)-1 {
			return r, fmt.Errorf("%s: %w", name, damaged("%d bytes at the end are not valid", r.torn))
		}
	}
	return r, nil
}

// replay applies the changes in a log from position from on. It returns the
// length of the valid part, the next entry, the bytes behind and the number of
// changes.
func (ix *index) replay(fs vfs.FS, name string, from int64, next uint64) (size int64, _ uint64, torn int64, count int, err error) {
	data, unmap, err := fs.Map(name)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer unmap()
	// Many changes at once are faster, because they are linked in parallel.
	const batch = 1 << 12
	var ops []op
	size, next, err = wal.Read(data[from:], next, func(content []byte) error {
		o, err := ix.cfg.decode(content)
		if err != nil {
			return damaged("%v", err)
		}
		ops = append(ops, o...)
		count += len(o)
		if len(ops) >= batch {
			ix.apply(ops)
			ops = ops[:0]
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, wal.ErrCorrupt) {
			err = damaged("%v", err)
		}
		return 0, 0, 0, 0, fmt.Errorf("%s: %w", name, err)
	}
	ix.apply(ops)
	size += from
	return size, next, int64(len(data)) - size, count, nil
}

func openCollection(fs vfs.FS, dir, name string, opts Options) (*Collection, error) {
	r, err := recoverFiles(fs, dir)
	if err != nil {
		return nil, err
	}
	c := &Collection{
		name: name, cfg: *r.ix.cfg, fs: fs, dir: dir, opts: opts, ix: r.ix,
		requests: make(chan *request, 256),
		control:  make(chan func()),
		closing:  make(chan struct{}),
		stopped:  make(chan struct{}),
		segment:  r.segment,
		since:    r.since,
	}
	c.stop = sync.OnceFunc(func() { close(c.closing) })
	f, err := fs.Append(path.Join(dir, logName(r.segment)))
	if err == nil && r.torn > 0 {
		opts.Logger.Info("the last log entry is incomplete and was never confirmed, dropping it", "collection", name, "bytes", r.torn)
		// The next entry syncs this too.
		err = f.Truncate(r.size)
	}
	if err != nil {
		r.ix.unmap()
		return nil, err
	}
	c.log = wal.NewWriter(f, r.size, r.next)
	c.removeOld(r.old)
	go c.write()
	return c, nil
}

// removeOld deletes files that are no longer needed. If that fails, the next
// start tries again.
func (c *Collection) removeOld(names []string) {
	for _, name := range names {
		if err := c.fs.Remove(path.Join(c.dir, name)); err != nil {
			c.opts.Logger.Warn("can't delete an old file", "collection", c.name, "error", err)
		}
	}
}

// Name returns the name of the collection.
func (c *Collection) Name() string { return c.name }

// Config returns the config of the collection, with the defaults filled in.
func (c *Collection) Config() Config { return c.cfg }

// Upsert adds points, or replaces those with the same id. When it returns nil,
// the points are on the disk and searches find them. After a crash, either all
// points of a call are there or none.
//
// After an error that is not ErrInvalid, the points may or may not be there
// when the database is opened again.
func (c *Collection) Upsert(points ...Point) error {
	r := &request{ops: make([]op, len(points))}
	size := 0
	for i := range points {
		o, err := c.cfg.upsert(&points[i])
		if err != nil {
			return err
		}
		r.ops[i] = o
		size += 16 + len(o.id) + len(o.data) + 4*len(o.vector)
	}
	if size > maxBatch {
		return invalid("%d bytes at once, the limit is %d", size, maxBatch)
	}
	r.encoded = make([]byte, 0, size)
	return c.submit(r)
}

// Delete removes points. It is no error if there are none with these ids. For
// crashes and errors, the same is true as for Upsert.
func (c *Collection) Delete(ids ...string) error {
	r := &request{}
	for _, id := range ids {
		if err := checkID(id); err != nil {
			return err
		}
		r.ops = append(r.ops, op{remove: true, id: id})
	}
	return c.submit(r)
}

const maxBatch = 1 << 28

func (c *Collection) submit(r *request) error {
	if len(r.ops) == 0 {
		return nil
	}
	for i := range r.ops {
		r.encoded = r.ops[i].encode(r.encoded)
	}
	r.done = make(chan error, 1)
	select {
	case <-c.closing:
		return ErrClosed
	default:
	}
	select {
	case c.requests <- r:
	case <-c.closing:
		return ErrClosed
	}
	select {
	case err := <-r.done:
		return err
	case <-c.stopped:
		// It may have been answered just before.
		select {
		case err := <-r.done:
			return err
		default:
			return ErrClosed
		}
	}
}

// write is the only goroutine that changes the collection. It takes all
// requests that are waiting, writes them to the log as one entry, and then
// applies them. So many small requests at the same time share one sync.
func (c *Collection) write() {
	defer close(c.stopped)
	for {
		var first *request
		select {
		case first = <-c.requests:
		case f := <-c.control:
			f()
			continue
		case <-c.closing:
			return
		}
		requests := []*request{first}
		size := len(first.encoded)
	collect:
		for size < maxBatch/4 {
			select {
			case r := <-c.requests:
				requests = append(requests, r)
				size += len(r.encoded)
			default:
				break collect
			}
		}
		err := c.commit(requests)
		for _, r := range requests {
			r.done <- err
		}
		c.maybeCheckpoint()
	}
}

func (c *Collection) commit(requests []*request) error {
	if err := c.Err(); err != nil {
		return err
	}
	var parts [][]byte
	var ops []op
	for _, r := range requests {
		parts = append(parts, r.encoded)
		ops = append(ops, r.ops...)
	}
	if c.ix.graph.Len()+len(ops) > maxSlots {
		return errors.New("collection is full")
	}
	if err := c.log.Append(parts...); err != nil {
		c.fail(err)
		return c.Err()
	}
	c.ix.apply(ops)
	c.since += len(ops)
	c.stats.frames.Add(1)
	c.stats.changes.Add(int64(len(ops)))
	return nil
}

func (c *Collection) fail(err error) {
	err = fmt.Errorf("collection %q accepts no changes until it is opened again: %w", c.name, err)
	c.opts.Logger.Error("writing failed", "collection", c.name, "error", err)
	c.failed.Store(&err)
}

// Err returns why the collection accepts no changes any more, or nil. That
// happens when its log can't be written. Searches still work.
func (c *Collection) Err() error {
	if err := c.failed.Load(); err != nil {
		return *err
	}
	return nil
}

// Get returns a point.
func (c *Collection) Get(id string) (Point, bool, error) {
	c.swap.RLock()
	defer c.swap.RUnlock()
	if c.ix == nil {
		return Point{}, false, ErrClosed
	}
	p, ok := c.ix.get(id)
	return p, ok, nil
}

// Query is what to search for.
type Query struct {
	Vector []float32 `json:"vector"`
	K      int       `json:"k"` // how many points to return, 10 if 0
	// Ef is how many points the search keeps as candidates. More make it slower
	// and miss less. If it is 0, it is 64, and it is at least K.
	Ef     int    `json:"ef,omitempty"`
	Filter Filter `json:"filter,omitempty"`
	// Exact compares the vector with all points that match the filter.
	Exact bool `json:"exact,omitempty"`
}

// Hit is a point that a search found.
type Hit struct {
	ID       string          `json:"id"`
	Distance float32         `json:"distance"`
	Data     json.RawMessage `json:"data,omitempty"`
}

const maxEf = 10000

// Search returns the points nearest to a vector, the nearest first. It sees the
// collection as it was when the search began.
func (c *Collection) Search(q Query) ([]Hit, error) {
	hits, _, err := c.Explain(q)
	return hits, err
}

// Plan says how a search was done.
type Plan struct {
	Matches int  `json:"matches"` // points that match the filter
	Scanned bool `json:"scanned"` // whether all of them were compared
	Visited int  `json:"visited"` // points compared on the way through the graph
}

// Explain is like Search and also says how it was done.
func (c *Collection) Explain(q Query) ([]Hit, Plan, error) {
	if q.K == 0 {
		q.K = 10
	}
	if q.Ef == 0 {
		q.Ef = 64
	}
	if q.K < 1 || q.K > maxEf || q.Ef < 1 || q.Ef > maxEf {
		return nil, Plan{}, invalid("k and ef must be 1 to %d", maxEf)
	}
	v, err := c.cfg.prepare(q.Vector)
	if err != nil {
		return nil, Plan{}, err
	}
	tests, err := c.cfg.compile(q.Filter)
	if err != nil {
		return nil, Plan{}, err
	}
	c.swap.RLock()
	defer c.swap.RUnlock()
	if c.ix == nil {
		return nil, Plan{}, ErrClosed
	}
	hits, p := c.ix.search(v, q.K, max(q.Ef, q.K), tests, q.Exact)
	return hits, p, nil
}

// Stats are numbers about a collection.
type Stats struct {
	Points      int   `json:"points"`
	Dead        int   `json:"dead"`        // replaced and deleted points that a checkpoint will drop
	Changes     int64 `json:"changes"`     // since the start
	Syncs       int64 `json:"syncs"`       // of the log, since the start
	Checkpoints int64 `json:"checkpoints"` // since the start
}

// Stats returns numbers about the collection.
func (c *Collection) Stats() (Stats, error) {
	c.swap.RLock()
	defer c.swap.RUnlock()
	if c.ix == nil {
		return Stats{}, ErrClosed
	}
	c.ix.mu.RLock()
	defer c.ix.mu.RUnlock()
	return Stats{
		Points: len(c.ix.slots), Dead: c.ix.size - len(c.ix.slots),
		Changes: c.stats.changes.Load(), Syncs: c.stats.frames.Load(), Checkpoints: c.stats.checkpoints.Load(),
	}, nil
}

// maybeCheckpoint starts a checkpoint when the log has got long compared to the
// collection. It runs in the writer.
func (c *Collection) maybeCheckpoint() {
	c.ix.mu.RLock()
	live := len(c.ix.slots)
	c.ix.mu.RUnlock()
	if c.since < max(c.opts.CheckpointChanges, live/4, c.retry) || c.Err() != nil {
		return
	}
	if !c.checkpointing.CompareAndSwap(false, true) {
		return
	}
	cut, err := c.rotate()
	if err != nil {
		c.checkpointing.Store(false)
		c.checkpointFailed(err)
		return
	}
	c.checkpoints.Go(func() {
		defer c.checkpointing.Store(false)
		if err := c.checkpoint(cut); err != nil && err != ErrClosed {
			c.do(func() { c.checkpointFailed(err) })
		}
	})
}

// checkpointFailed puts off the next try. Without a checkpoint nothing is lost,
// but the log gets longer.
func (c *Collection) checkpointFailed(err error) {
	c.opts.Logger.Error("checkpoint failed", "collection", c.name, "error", err)
	c.retry = 2 * c.since
}

// do runs f in the writer, between two batches.
func (c *Collection) do(f func()) error {
	done := make(chan struct{})
	select {
	case c.control <- func() { f(); close(done) }:
		<-done
		return nil
	case <-c.stopped:
		return ErrClosed
	}
}

// Checkpoint writes a checkpoint now and waits for it. Normally there is no
// need to call it.
func (c *Collection) Checkpoint() error {
	for !c.checkpointing.CompareAndSwap(false, true) {
		select {
		case <-c.stopped:
			return ErrClosed
		case <-time.After(time.Millisecond):
		}
	}
	defer c.checkpointing.Store(false)
	var cut *cut
	var err error
	if e := c.do(func() { cut, err = c.rotate() }); e != nil {
		return e
	}
	if err != nil {
		return err
	}
	return c.checkpoint(cut)
}

// cut is the point in the history that a checkpoint is about.
type cut struct {
	ix      *index
	snap    *snapshot
	segment uint64 // the first log with later changes
	since   int
}

// rotate begins a new log. What was there before goes into the checkpoint. It
// runs in the writer.
func (c *Collection) rotate() (*cut, error) {
	if err := c.Err(); err != nil {
		return nil, err
	}
	n := c.segment + 1
	name := path.Join(c.dir, logName(n))
	err := createLog(c.fs, c.dir, n)
	if err == nil {
		err = c.fs.SyncDir(c.dir)
	}
	var f vfs.File
	if err == nil {
		f, err = c.fs.Append(name)
	}
	if err != nil {
		// An empty log at the end is ignored at the start, but the next try must
		// not find it.
		if e := c.fs.Remove(name); e != nil {
			c.fail(errors.Join(err, e))
		}
		return nil, err
	}
	c.log.Close()
	c.log = wal.NewWriter(f, 0, c.log.Next())
	c.segment = n
	return &cut{ix: c.ix, snap: c.ix.snapshot(c.log.Next()), segment: n, since: c.since}, nil
}

// checkpoint writes the file and then does what a restart would do: it opens
// the checkpoint, applies the log and continues with the result. This way dead
// points go away, memory goes back to the system, and the code for recovery
// runs all the time and not only after a crash.
func (c *Collection) checkpoint(cut *cut) error {
	start := time.Now()
	name := path.Join(c.dir, checkpointName(cut.segment))
	remove := func() {
		c.fs.Remove(name + tmpSuffix)
	}
	if err := cut.ix.save(c.fs, name+tmpSuffix, cut.snap); err != nil {
		remove()
		return err
	}
	// Read it back before the old files are deleted.
	ix, next, err := load(c.fs, name+tmpSuffix)
	if err != nil {
		remove()
		return err
	}
	if err := errors.Join(c.fs.Rename(name+tmpSuffix, name), c.fs.SyncDir(c.dir)); err != nil {
		ix.unmap()
		// Now it is not known which checkpoint a restart will find. Both are
		// good, as long as no log is deleted.
		return err
	}

	// Catch up with the writer. It goes on in the meantime, so the last part
	// has to be done while it waits.
	log := path.Join(c.dir, logName(cut.segment))
	var size int64
	catchUp := func() (err error) {
		var n int64
		n, next, _, _, err = ix.replay(c.fs, log, size, next)
		if err == nil {
			size = n
		}
		return err
	}
	for range 3 {
		if err = catchUp(); err != nil {
			break
		}
	}
	if err == nil {
		e := c.do(func() {
			// After a failed write, the log may contain a change that was not
			// confirmed. It must not appear now.
			if err = c.Err(); err != nil {
				return
			}
			if err = catchUp(); err != nil {
				return
			}
			c.swap.Lock()
			old := c.ix
			c.ix = ix
			c.swap.Unlock()
			old.unmap()
			c.since -= cut.since
			c.retry = 0
		})
		if e != nil {
			err = e
		}
	}
	if err != nil {
		ix.unmap()
		return err
	}
	c.stats.checkpoints.Add(1)
	c.opts.Logger.Info("checkpoint", "collection", c.name, "points", cut.snap.live.Count(), "time", time.Since(start).Round(time.Millisecond))

	names, err := c.fs.List(c.dir)
	if err != nil {
		return nil
	}
	var old []string
	for _, prefix := range []string{"checkpoint-", "log-"} {
		for _, n := range numbered(names, prefix) {
			if n < cut.segment {
				old = append(old, fmt.Sprintf("%s%08d", prefix, n))
			}
		}
	}
	c.removeOld(old)
	return nil
}

// close stops the writer and frees the memory.
func (c *Collection) close() error {
	c.stop()
	<-c.stopped
	c.checkpoints.Wait()
	for !c.checkpointing.CompareAndSwap(false, true) {
		time.Sleep(time.Millisecond)
	}
	c.swap.Lock()
	defer c.swap.Unlock()
	if c.ix == nil {
		return nil
	}
	err := errors.Join(c.log.Close(), c.ix.unmap())
	c.ix = nil
	return err
}
