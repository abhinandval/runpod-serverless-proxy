package agent

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strings"
)

// GGUF metadata value types that need special handling when skipping values.
const (
	ggufString = 8
	ggufArray  = 9
)

// ggufScalarSize is the size in bytes of each fixed-size metadata type.
var ggufScalarSize = map[uint32]int64{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

// hasMTPHead reports whether any of the GGUF files (the shards of one model)
// carries a multi-token prediction head, which can draft for the model itself.
// It looks for the tensor llama.cpp uses to recognise one.
func hasMTPHead(files []string) (bool, error) {
	for _, path := range files {
		found, err := ggufHasTensor(path, ".nextn.eh_proj.weight")
		if err != nil {
			return false, fmt.Errorf("read GGUF header of %s: %w", path, err)
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

// ggufHasTensor reads the file's header, not its weights, and reports whether a
// tensor name ends in suffix.
func ggufHasTensor(path, suffix string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	r := &ggufReader{r: bufio.NewReaderSize(f, 1<<20)}

	if magic := r.bytes(4); r.err == nil && string(magic) != "GGUF" {
		return false, fmt.Errorf("not a GGUF file")
	}
	if v := r.u32(); r.err == nil && (v < 2 || v > 3) {
		return false, fmt.Errorf("unsupported GGUF version %d", v)
	}
	tensors, pairs := r.u64(), r.u64()
	for i := uint64(0); i < pairs && r.err == nil; i++ {
		r.str() // key
		r.skipValue(r.u32())
	}
	for i := uint64(0); i < tensors && r.err == nil; i++ {
		if name := r.str(); r.err == nil && strings.HasSuffix(name, suffix) {
			return true, nil
		}
		r.skip(int64(r.u32())*8 + 4 + 8) // dimensions, type, offset
	}
	return false, r.err
}

// ggufReader reads little-endian GGUF fields and keeps the first error.
type ggufReader struct {
	r   *bufio.Reader
	err error
}

func (g *ggufReader) bytes(n uint64) []byte {
	if g.err == nil && n > 1<<16 {
		g.err = fmt.Errorf("name of %d bytes is too long", n)
	}
	if g.err != nil {
		return nil
	}
	b := make([]byte, n)
	_, g.err = io.ReadFull(g.r, b)
	return b
}

func (g *ggufReader) u32() uint32 {
	if b := g.bytes(4); g.err == nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (g *ggufReader) u64() uint64 {
	if b := g.bytes(8); g.err == nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

func (g *ggufReader) str() string { return string(g.bytes(g.u64())) }

func (g *ggufReader) skip(n int64) {
	if g.err == nil && n < 0 {
		g.err = fmt.Errorf("negative length")
	}
	if g.err == nil {
		_, g.err = io.CopyN(io.Discard, g.r, n)
	}
}

func (g *ggufReader) skipValue(kind uint32) {
	switch kind {
	case ggufString:
		g.skip(int64(g.u64()))
	case ggufArray:
		elem, n := g.u32(), g.u64()
		if size, ok := ggufScalarSize[elem]; ok && n < 1<<40 {
			g.skip(int64(n) * size)
			return
		}
		for i := uint64(0); i < n && g.err == nil; i++ {
			g.skipValue(elem)
		}
	default:
		size, ok := ggufScalarSize[kind]
		if !ok && g.err == nil {
			g.err = fmt.Errorf("unknown metadata type %d", kind)
		}
		g.skip(size)
	}
}
