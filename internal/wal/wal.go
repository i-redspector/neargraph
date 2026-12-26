// Package wal is the write-ahead log. A change is in the log, on the disk,
// before the database says that it is done.
//
// A log is a series of frames:
//
//	magic     4 bytes, all 0xff
//	length    uint32, of the content
//	sequence  uint64, one more than in the frame before
//	checksum  uint32, CRC-32C of length, sequence and content
//	content
//
// All numbers are little endian. Each frame is synced before the next one is
// written. So if a frame is incomplete and nothing follows, the power failed
// while it was written, and nobody was told that it is there. But if another
// frame follows, this one was complete once and the disk has damaged it.
//
// To tell the two apart, the reader has to recognize a frame behind a damaged
// one. For that, the content must never have four bytes 0xff in a row.
package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"github.com/i-redspector/neargraph/internal/vfs"
)

const (
	headerSize = 20

	// MaxContent is the largest content of a frame.
	MaxContent = 1 << 29
)

var (
	magic      = []byte{0xff, 0xff, 0xff, 0xff}
	castagnoli = crc32.MakeTable(crc32.Castagnoli)
)

// ErrCorrupt means that the log was damaged after it had been written.
var ErrCorrupt = errors.New("log is damaged")

// Writer appends to a log.
type Writer struct {
	file vfs.File
	size int64
	next uint64
	buf  []byte
	err  error
}

// NewWriter continues a log that has size bytes. The next frame gets the given
// sequence number.
func NewWriter(f vfs.File, size int64, next uint64) *Writer {
	return &Writer{file: f, size: size, next: next}
}

// Next is the sequence number of the next frame.
func (w *Writer) Next() uint64 { return w.next }

// Size is the length of the log in bytes.
func (w *Writer) Size() int64 { return w.size }

// Append writes a frame and syncs it. The parts together are its content.
//
// After an error the end of the log is unknown, so all further calls fail too.
// Trying to sync again would not help: the kernel may have dropped the data and
// report success the second time.
func (w *Writer) Append(parts ...[]byte) error {
	if w.err != nil {
		return w.err
	}
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	if n > MaxContent {
		return fmt.Errorf("log entry with %d bytes", n)
	}
	b := append(w.buf[:0], magic...)
	b = binary.LittleEndian.AppendUint32(b, uint32(n))
	b = binary.LittleEndian.AppendUint64(b, w.next)
	b = append(b, 0, 0, 0, 0)
	for _, p := range parts {
		b = append(b, p...)
	}
	binary.LittleEndian.PutUint32(b[16:], checksum(b))
	if cap(b) <= 1<<20 {
		w.buf = b
	}
	if _, err := w.file.Write(b); err != nil {
		w.err = fmt.Errorf("write log: %w", err)
		return w.err
	}
	if err := w.file.Sync(); err != nil {
		w.err = fmt.Errorf("sync log: %w", err)
		return w.err
	}
	w.size += int64(len(b))
	w.next++
	return nil
}

func (w *Writer) Close() error { return w.file.Close() }

func checksum(frame []byte) uint32 {
	return crc32.Update(crc32.Checksum(frame[4:16], castagnoli), castagnoli, frame[headerSize:])
}

// frame returns the frame at the start of data, or nil if there is no valid
// one.
func frame(data []byte) (f []byte, seq uint64) {
	if len(data) < headerSize || !bytes.HasPrefix(data, magic) {
		return nil, 0
	}
	n := binary.LittleEndian.Uint32(data[4:])
	if n > MaxContent || int(n) > len(data)-headerSize {
		return nil, 0
	}
	f = data[:headerSize+int(n)]
	if binary.LittleEndian.Uint32(f[16:]) != checksum(f) {
		return nil, 0
	}
	return f, binary.LittleEndian.Uint64(f[8:])
}

// Read calls each for the content of the frames in data, the first of which
// must have the sequence number next. It returns the length of the valid part
// and the sequence number after it.
//
// An incomplete frame at the end is no error. The caller can see it from the
// length.
func Read(data []byte, next uint64, each func(content []byte) error) (int64, uint64, error) {
	at := 0
	for at < len(data) {
		f, seq := frame(data[at:])
		if f == nil {
			if later := find(data[at:], next); later >= 0 {
				return int64(at), next, fmt.Errorf("%w at byte %d: there is a good entry behind it at byte %d", ErrCorrupt, at, at+later)
			}
			return int64(at), next, nil
		}
		if seq != next {
			return int64(at), next, fmt.Errorf("%w at byte %d: entry %d where %d should be", ErrCorrupt, at, seq, next)
		}
		if err := each(f[headerSize:]); err != nil {
			return int64(at), next, fmt.Errorf("log entry %d: %w", seq, err)
		}
		at += len(f)
		next++
	}
	return int64(at), next, nil
}

// find looks for a frame after the one with the number seq and returns its
// position, or -1.
func find(data []byte, seq uint64) int {
	for at := 1; at < len(data); at++ {
		i := bytes.Index(data[at:], magic)
		if i < 0 {
			return -1
		}
		at += i
		if f, s := frame(data[at:]); f != nil && s > seq {
			return at
		}
	}
	return -1
}
