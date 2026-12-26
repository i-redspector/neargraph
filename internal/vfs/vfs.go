// Package vfs is the part of the file system that the database uses. Tests put
// one in its place that forgets what was not synced.
package vfs

// FS works with files. Names are paths with slashes.
type FS interface {
	// Create makes a new file for writing. It must not exist.
	Create(name string) (File, error)
	// Append opens a file for writing at its end.
	Append(name string) (File, error)
	// Map returns the content of a file. It may be changed, which has no effect
	// on the file, until unmap is called.
	Map(name string) (data []byte, unmap func() error, err error)
	Size(name string) (int64, error)
	// List returns the names in a directory.
	List(dir string) ([]string, error)
	Mkdir(name string) error
	Rename(old, new string) error
	Remove(name string) error
	RemoveAll(name string) error
	// SyncDir makes the names in a directory durable.
	SyncDir(dir string) error
}

// File is an open file.
type File interface {
	Write(p []byte) (int, error)
	Truncate(size int64) error
	// Sync makes the content durable.
	Sync() error
	Close() error
}
