// Package neargraph is a vector database that lives in the process that uses
// it, like SQLite. It stores vectors with ids and JSON data in a directory, and
// finds those that are nearest to a given vector.
//
//	db, err := neargraph.Open("data", nil)
//	docs, err := db.Create("docs", neargraph.Config{Dim: 384})
//	err = docs.Upsert(neargraph.Point{ID: "a", Vector: v, Data: []byte(`{"title": "A"}`)})
//	hits, err := docs.Search(neargraph.Query{Vector: q, K: 5})
package neargraph

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/i-redspector/neargraph/internal/vfs"
)

// Options are settings for a database that are not stored in it.
type Options struct {
	// Logger gets messages about recovery, checkpoints and errors. The default
	// is slog.Default().
	Logger *slog.Logger
	// CheckpointChanges is the least number of changes between two checkpoints,
	// 10000 if it is 0. In a large collection there are more, a quarter of its
	// points.
	CheckpointChanges int
}

var (
	ErrExists   = errors.New("collection exists already")
	ErrNotFound = errors.New("no such collection")
)

// DB is an open database. All methods can be called from several goroutines at
// once.
type DB struct {
	fs     vfs.FS
	dir    string
	opts   Options
	unlock func() error

	mu          sync.RWMutex
	collections map[string]*Collection
	closed      bool
}

// Open opens the database in a directory and creates it if there is none. Only
// one process at a time can do that.
func Open(dir string, opts *Options) (*DB, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := vfs.Lock(dir)
	if err != nil {
		return nil, err
	}
	db, err := open(vfs.OS{}, filepath.ToSlash(dir), opts)
	if err != nil {
		unlock()
		return nil, err
	}
	db.unlock = unlock
	return db, nil
}

func open(fsys vfs.FS, dir string, opts *Options) (*DB, error) {
	db := &DB{fs: fsys, dir: dir, unlock: func() error { return nil }, collections: map[string]*Collection{}}
	if opts != nil {
		db.opts = *opts
	}
	if db.opts.Logger == nil {
		db.opts.Logger = slog.Default()
	}
	if db.opts.CheckpointChanges <= 0 {
		db.opts.CheckpointChanges = 10000
	}
	names, err := fsys.List(dir)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if strings.HasPrefix(name, partial) {
			// Left over from Create or Drop.
			if err := fsys.RemoveAll(path.Join(dir, name)); err != nil {
				db.opts.Logger.Warn("can't delete an old directory", "error", err)
			}
			continue
		}
		if !validName.MatchString(name) {
			continue
		}
		c, err := openCollection(fsys, path.Join(dir, name), name, db.opts)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("collection %q: %w", name, err)
		}
		db.collections[name] = c
	}
	return db, nil
}

// partial begins the names of directories that are not a collection yet or no
// longer.
const partial = ".partial-"

// Names have no upper case, because some file systems don't distinguish it.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Create makes a new collection.
func (db *DB) Create(name string, cfg Config) (*Collection, error) {
	if !validName.MatchString(name) {
		return nil, invalid("name must be 1 to 64 of a-z, 0-9, _ and -, and not begin with the last two")
	}
	cfg = cfg.withDefaults()
	cfg.Fields = maps.Clone(cfg.Fields)
	if err := cfg.check(); err != nil {
		return nil, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return nil, ErrClosed
	}
	if db.collections[name] != nil {
		return nil, ErrExists
	}
	// Prepare everything under another name. The rename makes it a collection.
	tmp, dir := path.Join(db.dir, partial+name), path.Join(db.dir, name)
	err := db.fs.RemoveAll(tmp)
	if err == nil {
		err = db.fs.Mkdir(tmp)
	}
	if err == nil {
		err = createFiles(db.fs, tmp, &cfg)
	}
	if err == nil {
		err = db.fs.Rename(tmp, dir)
	}
	if err != nil {
		db.fs.RemoveAll(tmp)
		return nil, err
	}
	var c *Collection
	if err = db.fs.SyncDir(db.dir); err == nil {
		c, err = openCollection(db.fs, dir, name, db.opts)
	}
	if err != nil {
		db.discard(dir, tmp)
		return nil, err
	}
	db.collections[name] = c
	return c, nil
}

// Drop deletes a collection with all its points.
func (db *DB) Drop(name string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	c := db.collections[name]
	if c == nil {
		return ErrNotFound
	}
	tmp := path.Join(db.dir, partial+name)
	if err := db.fs.RemoveAll(tmp); err != nil {
		return err
	}
	if err := c.close(); err != nil {
		db.opts.Logger.Warn("close", "collection", name, "error", err)
	}
	delete(db.collections, name)
	return db.discard(c.dir, tmp)
}

// discard deletes the directory of a collection. First it gets another name, so
// that after a crash there is never a collection with only some of its files.
func (db *DB) discard(dir, tmp string) error {
	if err := db.fs.Rename(dir, tmp); err != nil {
		return err
	}
	if err := db.fs.SyncDir(db.dir); err != nil {
		return err
	}
	// It is gone now. If this fails, the next start tries again.
	if err := db.fs.RemoveAll(tmp); err != nil {
		db.opts.Logger.Warn("can't delete an old directory", "error", err)
	}
	return nil
}

// Collection returns a collection, or ErrNotFound.
func (db *DB) Collection(name string) (*Collection, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed {
		return nil, ErrClosed
	}
	if c := db.collections[name]; c != nil {
		return c, nil
	}
	return nil, ErrNotFound
}

// Collections returns all collections, sorted by name.
func (db *DB) Collections() []*Collection {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return slices.SortedFunc(maps.Values(db.collections), func(a, b *Collection) int {
		return strings.Compare(a.name, b.name)
	})
}

// Close closes the database. All confirmed changes are on the disk already.
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return nil
	}
	db.closed = true
	var errs []error
	for _, c := range db.collections {
		errs = append(errs, c.close())
	}
	return errors.Join(append(errs, db.unlock())...)
}
