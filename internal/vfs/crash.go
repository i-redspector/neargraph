package vfs

import (
	"errors"
	"io/fs"
	"maps"
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"sync"
)

// ErrCrash is returned by all calls after a crash.
var ErrCrash = errors.New("crashed")

// Crash is a file system in memory that can lose power. What was not synced
// may be lost then: any of the written sectors, and any of the changes to a
// directory, not only the latest.
type Crash struct {
	mu    sync.Mutex
	rand  *rand.Rand
	names map[string]*inode // as programs see it
	disk  map[string]*inode // as it is after a crash
	todo  []change          // changes of names since the last SyncDir
	left  int               // calls until the crash, or -1
	fail  int               // calls until one fails with failErr, or -1
	err   error
	dead  bool
}

// inode is a file, or a directory if dir is set.
type inode struct {
	dir   bool
	data  []byte
	disk  []byte
	dirty []write // since the last Sync
}

// write puts data at off. If data is nil, it cuts the file there.
type write struct {
	off  int
	data []byte
}

// change is an atomic change of names. The nodes in set may be nil, for names
// that are gone.
type change struct {
	set map[string]*inode
}

// NewCrash makes an empty file system. The seed decides what a crash loses.
func NewCrash(seed uint64) *Crash {
	root := &inode{dir: true}
	return &Crash{
		rand:  rand.New(rand.NewPCG(seed, 0)),
		names: map[string]*inode{".": root},
		disk:  map[string]*inode{".": root},
		left:  -1,
		fail:  -1,
	}
}

// CrashAfter lets the power fail in n calls that change something.
func (c *Crash) CrashAfter(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.left = n
}

// FailAfter lets one call fail with err, after n others.
func (c *Crash) FailAfter(n int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fail, c.err = n, err
}

// Restart crashes, if that has not happened yet, and returns what is on the
// disk afterwards.
func (c *Crash) Restart() *Crash {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dead = true
	for _, ch := range c.todo {
		if c.rand.IntN(2) == 0 {
			ch.apply(c.disk)
		}
	}
	n := NewCrash(c.rand.Uint64())
	// The same file can have two names after a rename.
	copies := map[*inode]*inode{}
	for name, node := range c.disk {
		if copies[node] == nil {
			data := c.survive(node)
			copies[node] = &inode{dir: node.dir, data: data, disk: slices.Clone(data)}
		}
		n.names[name] = copies[node]
	}
	// Files in directories that are gone can't be reached.
	for name := range n.names {
		for dir := path.Dir(name); ; dir = path.Dir(dir) {
			if n.names[dir] == nil {
				delete(n.names, name)
				break
			}
			if dir == "." {
				break
			}
		}
	}
	n.disk = maps.Clone(n.names)
	return n
}

const sector = 512

// survive picks which of the writes to a file reached the disk.
func (c *Crash) survive(node *inode) []byte {
	data := slices.Clone(node.disk)
	mode := c.rand.IntN(4)
	for _, w := range node.dirty {
		if w.data == nil {
			if mode == 1 || mode > 1 && c.rand.IntN(2) == 0 {
				data = resize(data, min(len(data), w.off))
			}
			continue
		}
		for at := 0; at < len(w.data); {
			end := min(len(w.data), at+sector-(w.off+at)%sector)
			if mode == 1 || mode > 1 && c.rand.IntN(mode) == 0 {
				data = resize(data, max(len(data), w.off+end))
				copy(data[w.off+at:], w.data[at:end])
			}
			at = end
		}
	}
	return data
}

func resize(data []byte, n int) []byte {
	if n <= len(data) {
		return data[:n]
	}
	return append(data, make([]byte, n-len(data))...)
}

func (ch change) apply(names map[string]*inode) {
	for name, node := range ch.set {
		if node == nil {
			delete(names, name)
		} else {
			names[name] = node
		}
	}
}

// step counts a call that changes something.
func (c *Crash) step() error {
	if c.dead || c.left == 0 {
		c.dead = true
		return ErrCrash
	}
	if c.left > 0 {
		c.left--
	}
	if c.fail == 0 {
		c.fail = -1
		return c.err
	}
	if c.fail > 0 {
		c.fail--
	}
	return nil
}

func (c *Crash) change(set map[string]*inode) {
	ch := change{set}
	ch.apply(c.names)
	c.todo = append(c.todo, ch)
}

func pathError(op, name string, err error) error {
	return &fs.PathError{Op: op, Path: name, Err: err}
}

func (c *Crash) Create(name string) (File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.step(); err != nil {
		return nil, err
	}
	name = path.Clean(name)
	if c.names[name] != nil {
		return nil, pathError("create", name, fs.ErrExist)
	}
	if c.names[path.Dir(name)] == nil {
		return nil, pathError("create", name, fs.ErrNotExist)
	}
	node := new(inode)
	c.change(map[string]*inode{name: node})
	return &crashFile{c, node}, nil
}

func (c *Crash) find(name string) (*inode, error) {
	if c.dead {
		return nil, ErrCrash
	}
	node := c.names[path.Clean(name)]
	if node == nil {
		return nil, pathError("open", name, fs.ErrNotExist)
	}
	return node, nil
}

func (c *Crash) Append(name string) (File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	node, err := c.find(name)
	return &crashFile{c, node}, err
}

func (c *Crash) Map(name string) ([]byte, func() error, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	node, err := c.find(name)
	if err != nil {
		return nil, nil, err
	}
	// Like mapped files, the copy must be aligned for larger types. Go aligns
	// what it allocates for the size, so make it large enough.
	data := make([]byte, len(node.data), max(len(node.data), 64))
	copy(data, node.data)
	return data, func() error {
		clear(data) // so that later use is noticed
		return nil
	}, nil
}

func (c *Crash) Size(name string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	node, err := c.find(name)
	if err != nil {
		return 0, err
	}
	return int64(len(node.data)), nil
}

func (c *Crash) List(dir string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.find(dir); err != nil {
		return nil, err
	}
	var names []string
	for name := range c.names {
		if name != "." && path.Dir(name) == path.Clean(dir) {
			names = append(names, path.Base(name))
		}
	}
	slices.Sort(names)
	return names, nil
}

func (c *Crash) Mkdir(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.step(); err != nil {
		return err
	}
	name = path.Clean(name)
	if c.names[name] != nil {
		return pathError("mkdir", name, fs.ErrExist)
	}
	c.change(map[string]*inode{name: {dir: true}})
	return nil
}

func (c *Crash) Rename(old, new string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.step(); err != nil {
		return err
	}
	old, new = path.Clean(old), path.Clean(new)
	node := c.names[old]
	if node == nil {
		return pathError("rename", old, fs.ErrNotExist)
	}
	set := map[string]*inode{old: nil, new: node}
	if node.dir {
		// What is known about the content goes along. Changes of names in it
		// that were not synced stay behind and are lost, or the other way
		// round, which is what a missing SyncDir deserves.
		for name, n := range c.names {
			if rest, ok := strings.CutPrefix(name, old+"/"); ok {
				set[name] = nil
				if c.disk[name] == n {
					set[new+"/"+rest] = n
				}
				defer func() { c.names[new+"/"+rest] = n }()
			}
		}
	}
	c.change(set)
	return nil
}

func (c *Crash) Remove(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.step(); err != nil {
		return err
	}
	name = path.Clean(name)
	if c.names[name] == nil {
		return pathError("remove", name, fs.ErrNotExist)
	}
	c.change(map[string]*inode{name: nil})
	return nil
}

func (c *Crash) RemoveAll(name string) error {
	name = path.Clean(name)
	c.mu.Lock()
	var names []string
	for n := range c.names {
		if n == name || strings.HasPrefix(n, name+"/") {
			names = append(names, n)
		}
	}
	c.mu.Unlock()
	slices.Sort(names)
	slices.Reverse(names)
	for _, n := range names {
		if err := c.Remove(n); err != nil {
			return err
		}
	}
	return nil
}

func (c *Crash) SyncDir(dir string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.step(); err != nil {
		return err
	}
	dir = path.Clean(dir)
	var rest []change
	for _, ch := range c.todo {
		here := false
		for name := range ch.set {
			here = here || path.Dir(name) == dir
		}
		if here {
			ch.apply(c.disk)
		} else {
			rest = append(rest, ch)
		}
	}
	c.todo = rest
	return nil
}

type crashFile struct {
	fs   *Crash
	node *inode
}

func (f *crashFile) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	err := f.fs.step()
	if err != nil {
		// Some of it may have been written.
		p = p[:f.fs.rand.IntN(len(p))]
	}
	if len(p) > 0 {
		f.node.dirty = append(f.node.dirty, write{len(f.node.data), slices.Clone(p)})
		f.node.data = append(f.node.data, p...)
	}
	return len(p), err
}

func (f *crashFile) Truncate(size int64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.step(); err != nil {
		return err
	}
	f.node.dirty = append(f.node.dirty, write{off: int(size)})
	f.node.data = resize(f.node.data, int(size))
	return nil
}

func (f *crashFile) Sync() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.step(); err != nil {
		return err
	}
	f.node.disk = slices.Clone(f.node.data)
	f.node.dirty = nil
	return nil
}

func (f *crashFile) Close() error { return nil }
