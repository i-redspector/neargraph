package neargraph

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
	"unsafe"

	"github.com/i-redspector/neargraph/internal/vec"
)

// Point is a vector with an id and some data.
type Point struct {
	ID     string    `json:"id"`
	Vector []float32 `json:"vector,omitempty"`
	// Data is a JSON object, or empty. Searches can filter by those of its
	// members that are listed in Config.Fields.
	Data json.RawMessage `json:"data,omitempty"`
}

const (
	maxID   = 1 << 10
	maxData = 1 << 20
	maxDim  = 1 << 13

	// maxNorm2 is the largest squared length of a vector. The distance of two
	// vectors is at most the sum of their lengths, so the squared distance
	// stays below 4*maxNorm2 and doesn't overflow a float32.
	maxNorm2 = math.MaxFloat32 / 8
)

// ErrInvalid is the kind of error for input that can't be stored or searched.
var ErrInvalid = errors.New("invalid")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// op is one change of a collection: a point that is added or replaced, or the
// id of one that is deleted.
type op struct {
	remove bool
	id     string
	vector []float32 // as stored
	data   []byte
	values []value // of data, one for each field
}

func checkID(id string) error {
	if id == "" || len(id) > maxID || !utf8.ValidString(id) {
		return invalid("id must be 1 to %d bytes of UTF-8", maxID)
	}
	return nil
}

// prepare checks a vector and returns a copy in the form that is stored.
func (c *Config) prepare(v []float32) ([]float32, error) {
	if len(v) != c.Dim {
		return nil, invalid("vector has %d elements, the collection has %d", len(v), c.Dim)
	}
	v = append([]float32(nil), v...)
	n := vec.Norm2(v)
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return nil, invalid("vector has an element that is not a finite number")
	}
	if c.Metric == Cosine {
		if !vec.Normalize(v) {
			return nil, invalid("a vector of zeros has no direction, which cosine needs")
		}
	} else if n > maxNorm2 {
		return nil, invalid("vector is too long")
	}
	return v, nil
}

func (c *Config) upsert(p *Point) (op, error) {
	o := op{id: p.ID}
	err := checkID(p.ID)
	if err != nil {
		return o, err
	}
	if o.vector, err = c.prepare(p.Vector); err != nil {
		return o, fmt.Errorf("point %q: %w", p.ID, err)
	}
	if len(p.Data) > maxData {
		return o, fmt.Errorf("point %q: %w", p.ID, invalid("data is larger than %d bytes", maxData))
	}
	if len(p.Data) > 0 {
		if !utf8.Valid(p.Data) {
			return o, fmt.Errorf("point %q: %w", p.ID, invalid("data is not UTF-8"))
		}
		o.data = p.Data
	}
	if o.values, err = c.extract(o.data); err != nil {
		return o, fmt.Errorf("point %q: %w", p.ID, err)
	}
	return o, nil
}

// The log holds changes in this form. UTF-8 has no byte 0xff, no length comes
// near 2^32, and the floats are finite and far from the largest ones. So there
// are never four bytes 0xff in a row, as package wal wants it.
//
//	kind, 1 byte | length of id, uint32 | id
//	and for a point: length of data, uint32 | data | elements of the vector
const (
	kindUpsert = 1
	kindRemove = 2
)

func (o *op) encode(b []byte) []byte {
	if o.remove {
		b = append(b, kindRemove)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(o.id)))
		return append(b, o.id...)
	}
	b = append(b, kindUpsert)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(o.id)))
	b = append(b, o.id...)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(o.data)))
	b = append(b, o.data...)
	return append(b, bytesOf(o.vector)...)
}

// decode reads changes from the log. They keep no reference to b.
func (c *Config) decode(b []byte) ([]op, error) {
	short := errors.New("entry is too short")
	take := func(n int) []byte {
		if n > len(b) {
			return nil
		}
		p := b[:n:n]
		b = b[n:]
		return p
	}
	text := func() ([]byte, bool) {
		if n := take(4); n != nil {
			p := take(int(binary.LittleEndian.Uint32(n)))
			return p, p != nil
		}
		return nil, false
	}
	var ops []op
	for len(b) > 0 {
		kind := take(1)[0]
		id, ok := text()
		if !ok {
			return nil, short
		}
		o := op{remove: kind == kindRemove, id: string(id)}
		switch kind {
		case kindRemove:
		case kindUpsert:
			data, ok := text()
			if !ok {
				return nil, short
			}
			raw := take(4 * c.Dim)
			if raw == nil {
				return nil, short
			}
			o.vector = make([]float32, c.Dim)
			copy(bytesOf(o.vector), raw)
			o.data = append([]byte(nil), data...)
			var err error
			if o.values, err = c.extract(o.data); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown kind of change %d", kind)
		}
		ops = append(ops, o)
	}
	return ops, nil
}

// The files hold numbers as they are in memory. All processors that Go calls
// little endian agree on that.
func init() {
	if binary.NativeEndian.Uint16([]byte{1, 0}) != 1 {
		panic("neargraph needs a little endian processor")
	}
}

type number interface {
	uint8 | uint32 | uint64 | float32 | float64
}

func bytesOf[T number](s []T) []byte {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(&s[0])), len(s)*int(unsafe.Sizeof(s[0])))
}

// viewOf is the reverse of bytesOf. b must be aligned.
func viewOf[T number](b []byte) []T {
	if len(b) == 0 {
		return nil
	}
	var t T
	return unsafe.Slice((*T)(unsafe.Pointer(&b[0])), len(b)/int(unsafe.Sizeof(t)))
}
