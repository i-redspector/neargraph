package data

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
)

// ReadFvecs reads a file in the format of the SIFT and GIST data sets: for each
// vector its length as an int32, then the elements as float32.
func ReadFvecs(name string) ([][]float32, error) {
	var res [][]float32
	err := readVecs(name, func(raw []byte) {
		v := make([]float32, len(raw)/4)
		for i := range v {
			v[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
		}
		res = append(res, v)
	})
	return res, err
}

// ReadIvecs is like ReadFvecs for a file with integers.
func ReadIvecs(name string) ([][]uint32, error) {
	var res [][]uint32
	err := readVecs(name, func(raw []byte) {
		v := make([]uint32, len(raw)/4)
		for i := range v {
			v[i] = binary.LittleEndian.Uint32(raw[4*i:])
		}
		res = append(res, v)
	})
	return res, err
}

func readVecs(name string, each func(raw []byte)) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	var raw []byte
	for {
		var head [4]byte
		if _, err := io.ReadFull(r, head[:]); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		n := binary.LittleEndian.Uint32(head[:])
		if n == 0 || n > 1<<16 {
			return fmt.Errorf("%s: a vector with %d elements", name, n)
		}
		if raw == nil {
			raw = make([]byte, 4*n)
		} else if len(raw) != int(4*n) {
			return fmt.Errorf("%s: vectors with different lengths", name)
		}
		if _, err := io.ReadFull(r, raw); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		each(raw)
	}
}

// WriteFvecs writes a file that ReadFvecs can read.
func WriteFvecs(name string, vectors [][]float32) error {
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	for _, v := range vectors {
		binary.Write(w, binary.LittleEndian, uint32(len(v)))
		binary.Write(w, binary.LittleEndian, v)
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
