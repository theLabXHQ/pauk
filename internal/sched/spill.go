package sched

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SpillConfig turns on the disk part of the frontier.
type SpillConfig struct {
	// Dir receives the segment files. They are removed when the run ends.
	Dir string
	// MaxMem is how many queued items are kept in memory before new ones go
	// to disk. Default 200,000.
	MaxMem int
	// Encode returns the stored form of an item's payload, or nil for a
	// payload that must stay in memory. Decode is its inverse.
	Encode func(v any) []byte
	Decode func(b []byte) (any, error)
}

const (
	chunkItems = 256      // items written together
	segmentMax = 64 << 20 // bytes per segment file
)

// chunk is a run of consecutive items of one tier on disk.
type chunk struct {
	seg   *segment
	off   int64
	n     int // bytes
	count int // items
}

type segment struct {
	f    *os.File
	path string
	size int64
	live int // chunks not yet read back
}

// spill is the disk store. Only the scheduler goroutine uses it.
type spill struct {
	cfg    *SpillConfig
	cur    *segment
	segs   map[*segment]bool
	seq    int
	broken bool
	buf    []byte
}

func (sp *spill) write(encs [][]byte) (chunk, error) {
	if sp.cur == nil || sp.cur.size >= segmentMax {
		if err := os.MkdirAll(sp.cfg.Dir, 0o700); err != nil {
			return chunk{}, err
		}
		sp.seq++
		path := filepath.Join(sp.cfg.Dir, fmt.Sprintf("frontier-%06d.spill", sp.seq))
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return chunk{}, err
		}
		if old := sp.cur; old != nil && old.live == 0 {
			sp.drop(old)
		}
		sp.cur = &segment{f: f, path: path}
		if sp.segs == nil {
			sp.segs = map[*segment]bool{}
		}
		sp.segs[sp.cur] = true
	}
	b := sp.buf[:0]
	for _, e := range encs {
		b = binary.AppendUvarint(b, uint64(len(e)))
		b = append(b, e...)
	}
	sp.buf = b
	seg := sp.cur
	if _, err := seg.f.WriteAt(b, seg.size); err != nil {
		return chunk{}, err
	}
	c := chunk{seg: seg, off: seg.size, n: len(b), count: len(encs)}
	seg.size += int64(len(b))
	seg.live++
	return c, nil
}

func (sp *spill) read(c chunk) ([][]byte, error) {
	b := make([]byte, c.n)
	_, err := c.seg.f.ReadAt(b, c.off)
	sp.release(c)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, c.count)
	for len(b) > 0 {
		n, k := binary.Uvarint(b)
		if k <= 0 || uint64(len(b)-k) < n {
			return out, errors.New("corrupt spill chunk")
		}
		out = append(out, b[k:k+int(n)])
		b = b[k+int(n):]
	}
	return out, nil
}

// release ends a chunk; a segment no chunk needs any more is deleted.
func (sp *spill) release(c chunk) {
	c.seg.live--
	if c.seg.live == 0 && c.seg != sp.cur {
		sp.drop(c.seg)
	}
}

func (sp *spill) drop(seg *segment) {
	seg.f.Close()
	os.Remove(seg.path)
	delete(sp.segs, seg)
}

func (sp *spill) close() {
	if sp == nil {
		return
	}
	for seg := range sp.segs {
		seg.f.Close()
		os.Remove(seg.path)
	}
	sp.segs, sp.cur = nil, nil
}
