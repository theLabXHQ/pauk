// Package state persists crawl progress in an append-only journal so that an
// interrupted or crashed run can be resumed.
//
// The journal is a sequence of frames:
//
//	length uint32 | crc32 uint32 | type byte | payload
//
// A torn final frame (power loss, kill -9) fails its CRC and is cut off on
// the next open; everything before it is kept.
//
// Every queued job has a sequence number, written with it and with the frame
// that ends it. The journal keeps one bit per sequence number in memory, so
// it knows how much of the file is still needed without holding the jobs,
// and rewrites the file without the dead frames when most of it is dead.
package state

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	typeHeader   = 'H' // payload: 16-byte hash key
	typeSeen     = 'S' // payload: key
	typeEnqueued = 'E' // payload: key + sequence number + opaque job description
	typeDone     = 'D' // payload: key + sequence number
	typeLearned  = 'L' // payload: generation uint32 + name length byte + name + data
	typeLearnEnd = 'G' // payload: generation uint32; that generation is complete
	magic        = "pauk-journal-2\n"
	maxFrame     = 1 << 20

	// The file is rewritten when it is larger than compactMin and less than
	// half of it is still needed.
	compactMin = 64 << 20
)

// Entry is a queued job that had not finished when the journal ended.
type Entry struct {
	Key     uint64
	Seq     uint64
	Payload []byte
}

// Recovered is the state read from an existing journal.
type Recovered struct {
	HashKey [16]byte
	Seen    []uint64
	Pending int // jobs to restore; read them with Journal.Pending
	// Learned holds the sections of the last complete set written with
	// SaveLearned.
	Learned map[string][][]byte
	Frames  int
}

// Journal appends events. Methods are safe for concurrent use.
type Journal struct {
	mu     sync.Mutex
	f      *os.File
	w      *bufio.Writer
	path   string
	err    error
	stop   chan struct{}
	done   chan struct{}
	frames int

	size, live int64 // bytes written; bytes of frames still needed
	seq        uint64
	dead       bitset // sequence numbers that are done
	sizes      sizeLog
	gen        uint32
	maxGen     uint32 // highest generation in any frame, complete or torn
	old        int64  // extent of the file as it was at Open, for Pending
	pendRead   bool   // Pending has taken its view of the file
	compactAt  int64  // override of compactMin, for tests
	Compacted  int    // rewrites so far
}

// bitset holds one bit per sequence number.
type bitset struct{ w []uint64 }

func (b *bitset) set(i uint64) bool {
	k := i >> 6
	for uint64(len(b.w)) <= k {
		b.w = append(b.w, 0)
	}
	m := uint64(1) << (i & 63)
	if b.w[k]&m != 0 {
		return false
	}
	b.w[k] |= m
	return true
}

func (b *bitset) has(i uint64) bool {
	k := i >> 6
	return k < uint64(len(b.w)) && b.w[k]&(1<<(i&63)) != 0
}

// sizeLog remembers the frame size of each queued job, to keep the count of
// live bytes exact. Two bytes per job; larger frames are rounded down, which
// only delays compaction.
type sizeLog struct{ s []uint16 }

func (l *sizeLog) put(seq uint64, n int) {
	for uint64(len(l.s)) <= seq {
		l.s = append(l.s, 0)
	}
	if n > 0xffff {
		n = 0xffff
	}
	l.s[seq] = uint16(n)
}

func (l *sizeLog) get(seq uint64) int64 {
	if seq < uint64(len(l.s)) {
		return int64(l.s[seq])
	}
	return 0
}

// Open opens or creates the journal in dir. When a journal already exists its
// contents are returned and new events are appended after the last good frame.
// For a new journal, hashKey is written as the header.
func Open(dir string, hashKey [16]byte) (*Journal, *Recovered, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	path := filepath.Join(dir, "journal")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	j := &Journal{f: f, path: path, stop: make(chan struct{}), done: make(chan struct{})}
	var rec *Recovered
	if st.Size() > 0 {
		var good int64
		rec, good, err = j.read(f)
		if err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
		if err := f.Truncate(good); err != nil {
			f.Close()
			return nil, nil, err
		}
		if _, err := f.Seek(good, io.SeekStart); err != nil {
			f.Close()
			return nil, nil, err
		}
		j.size, j.old = good, good
		j.w = bufio.NewWriterSize(f, 1<<20)
		if good > 1<<20 && j.live*2 < good {
			// Mostly finished work: start the resumed run from a short file.
			j.compact()
		}
	} else {
		j.w = bufio.NewWriterSize(f, 1<<20)
		j.w.WriteString(magic)
		j.size = int64(len(magic))
		j.live = j.size
		j.frame(typeHeader, hashKey[:], nil, nil)
		j.live = j.size
		if err := j.sync(); err != nil {
			f.Close()
			return nil, nil, err
		}
	}
	go j.flusher()
	return j, rec, nil
}

// scan calls fn for every good frame of r, which must be positioned after
// the magic. It returns the number of bytes of good frames.
func scan(r *bufio.Reader, fn func(typ byte, payload []byte, off int64, size int)) int64 {
	var good int64
	var hdr [9]byte
	var buf []byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			break
		}
		n := binary.LittleEndian.Uint32(hdr[0:4])
		if n > maxFrame {
			break
		}
		if cap(buf) < int(n) {
			buf = make([]byte, n)
		}
		buf = buf[:n]
		if _, err := io.ReadFull(r, buf); err != nil {
			break
		}
		crc := crc32.NewIEEE()
		crc.Write(hdr[8:9])
		crc.Write(buf)
		if crc.Sum32() != binary.LittleEndian.Uint32(hdr[4:8]) {
			break
		}
		fn(hdr[8], buf, good, int(9+n))
		good += int64(9 + n)
	}
	return good
}

func (j *Journal) read(f *os.File) (*Recovered, int64, error) {
	r := bufio.NewReaderSize(f, 1<<20)
	head := make([]byte, len(magic))
	if _, err := io.ReadFull(r, head); err != nil || string(head) != magic {
		if len(head) > 12 && string(head[:12]) == "pauk-journal" {
			return nil, 0, errors.New("journal written by another version of pauk; start with a new --state directory")
		}
		return nil, 0, errors.New("not a pauk journal")
	}
	rec := &Recovered{Learned: map[string][][]byte{}}
	gens := map[uint32]map[string][][]byte{}
	var lastGen uint32
	haveGen := false
	live := int64(len(magic))
	good := scan(r, func(typ byte, buf []byte, _ int64, size int) {
		n := len(buf)
		switch typ {
		case typeHeader:
			if n == 16 {
				copy(rec.HashKey[:], buf)
				live += int64(size)
			}
		case typeSeen:
			if n == 8 {
				rec.Seen = append(rec.Seen, binary.LittleEndian.Uint64(buf))
				live += int64(size)
			}
		case typeEnqueued:
			if n >= 16 {
				seq := binary.LittleEndian.Uint64(buf[8:])
				if seq > j.seq {
					j.seq = seq
				}
				j.sizes.put(seq, size)
				if !j.dead.has(seq) {
					live += int64(size)
					rec.Pending++
				}
			}
		case typeDone:
			if n == 16 {
				seq := binary.LittleEndian.Uint64(buf[8:])
				if seq > j.seq {
					j.seq = seq
				}
				if j.dead.set(seq) {
					if sz := j.sizes.get(seq); sz > 0 {
						live -= sz
						rec.Pending--
					}
				}
			}
		case typeLearned:
			if n >= 5 && n >= 5+int(buf[4]) {
				g := binary.LittleEndian.Uint32(buf)
				if gens[g] == nil {
					gens[g] = map[string][][]byte{}
				}
				j.maxGen = max(j.maxGen, g)
				name := string(buf[5 : 5+int(buf[4])])
				gens[g][name] = append(gens[g][name], append([]byte(nil), buf[5+int(buf[4]):]...))
			}
		case typeLearnEnd:
			if n == 4 {
				g := binary.LittleEndian.Uint32(buf)
				if gens[g] == nil {
					gens[g] = map[string][][]byte{}
				}
				if !haveGen || g >= lastGen {
					lastGen, haveGen = g, true
				}
				for o := range gens { // older sets are superseded
					if o != g && o < g {
						delete(gens, o)
					}
				}
			}
		}
		rec.Frames++
	})
	if haveGen {
		rec.Learned = gens[lastGen]
		j.gen = lastGen
	}
	j.live = live
	j.frames = rec.Frames
	return rec, good + int64(len(magic)), nil
}

// Pending calls fn for every job that was queued and not finished when the
// journal was opened, in the order they were queued. It reads the file as it
// was then, so it may run while new events are appended. A job that finishes
// before it is reached is skipped.
func (j *Journal) Pending(fn func(Entry)) error {
	if j == nil || j.old == 0 {
		return nil
	}
	j.mu.Lock()
	if err := j.w.Flush(); err != nil {
		j.mu.Unlock()
		return err
	}
	f, err := os.Open(j.path)
	old := j.old
	j.pendRead = true
	j.mu.Unlock()
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(io.LimitReader(f, old), 1<<20)
	if _, err := r.Discard(len(magic)); err != nil {
		return err
	}
	scan(r, func(typ byte, buf []byte, _ int64, _ int) {
		if typ != typeEnqueued || len(buf) < 16 {
			return
		}
		seq := binary.LittleEndian.Uint64(buf[8:])
		j.mu.Lock()
		gone := j.dead.has(seq)
		j.mu.Unlock()
		if !gone {
			fn(Entry{Key: binary.LittleEndian.Uint64(buf), Seq: seq, Payload: append([]byte(nil), buf[16:]...)})
		}
	})
	return nil
}

// frame appends one frame made of up to three parts.
func (j *Journal) frame(typ byte, a, b, c []byte) int {
	var hdr [9]byte
	n := len(a) + len(b) + len(c)
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(n))
	hdr[8] = typ
	crc := crc32.NewIEEE()
	crc.Write(hdr[8:9])
	crc.Write(a)
	crc.Write(b)
	crc.Write(c)
	binary.LittleEndian.PutUint32(hdr[4:8], crc.Sum32())
	j.w.Write(hdr[:])
	j.w.Write(a)
	j.w.Write(b)
	if _, err := j.w.Write(c); err != nil && j.err == nil {
		j.err = err
	}
	j.frames++
	j.size += int64(9 + n)
	return 9 + n
}

// Seen records that a request identity has been decided.
func (j *Journal) Seen(key uint64) {
	if j == nil {
		return
	}
	var kb [8]byte
	binary.LittleEndian.PutUint64(kb[:], key)
	j.mu.Lock()
	j.live += int64(j.frame(typeSeen, kb[:], nil, nil))
	j.mu.Unlock()
}

// Enqueued records a queued job; payload must be enough to rebuild it. It
// returns the job's sequence number, to be passed to Done.
func (j *Journal) Enqueued(key uint64, payload []byte) uint64 {
	if j == nil || len(payload) > maxFrame-64 {
		return 0
	}
	var kb [16]byte
	binary.LittleEndian.PutUint64(kb[:], key)
	j.mu.Lock()
	j.seq++
	seq := j.seq
	binary.LittleEndian.PutUint64(kb[8:], seq)
	n := j.frame(typeEnqueued, kb[:], payload, nil)
	j.sizes.put(seq, n)
	j.live += int64(n)
	j.mu.Unlock()
	return seq
}

// Done records that a queued job will not run again.
func (j *Journal) Done(key, seq uint64) {
	if j == nil || seq == 0 {
		return
	}
	var kb [16]byte
	binary.LittleEndian.PutUint64(kb[:], key)
	binary.LittleEndian.PutUint64(kb[8:], seq)
	j.mu.Lock()
	if j.dead.set(seq) {
		j.live -= j.sizes.get(seq)
		j.frame(typeDone, kb[:], nil, nil)
	}
	j.mu.Unlock()
}

// SaveLearned writes a complete set of named sections, replacing the set
// written before. A section may be given in several parts; no part may
// exceed 1 MiB less a small margin.
func (j *Journal) SaveLearned(sections map[string][][]byte) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	// After a torn save the next number must be new: its parts are in the
	// file and would otherwise be read as part of this set.
	j.gen = max(j.gen, j.maxGen) + 1
	j.maxGen = j.gen
	var g [4]byte
	binary.LittleEndian.PutUint32(g[:], j.gen)
	for name, parts := range sections {
		if len(name) > 255 {
			continue
		}
		for _, p := range parts {
			if len(p) > maxFrame-300 {
				continue
			}
			j.frame(typeLearned, g[:], append([]byte{byte(len(name))}, name...), p)
		}
	}
	j.frame(typeLearnEnd, g[:], nil, nil)
}

func (j *Journal) sync() error {
	if err := j.w.Flush(); err != nil {
		return err
	}
	return j.f.Sync()
}

func (j *Journal) flusher() {
	defer close(j.done)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	n := 0
	for {
		select {
		case <-j.stop:
			return
		case <-t.C:
			j.mu.Lock()
			n++
			if n%5 == 0 { // fsync every five seconds bounds the loss window
				if err := j.sync(); err != nil && j.err == nil {
					j.err = err
				}
				j.maybeCompact()
			} else if err := j.w.Flush(); err != nil && j.err == nil {
				j.err = err
			}
			j.mu.Unlock()
		}
	}
}

func (j *Journal) maybeCompact() {
	min := int64(compactMin)
	if j.compactAt > 0 {
		min = j.compactAt
	}
	if j.err != nil || j.size < min || j.live*2 > j.size {
		return
	}
	if j.old > 0 && !j.pendRead {
		return // the jobs of the previous run have not been read back yet
	}
	if err := j.compact(); err != nil {
		// The old file is intact and still open: carry on with it.
		j.compactAt = j.size * 4
		if j.compactAt < compactMin*4 {
			j.compactAt = compactMin * 4
		}
	}
}

// Compact rewrites the journal without the frames that are no longer needed.
func (j *Journal) Compact() error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.compact()
}

// compact copies the needed frames to a new file and puts it in place of the
// old one. The caller holds the lock. A crash at any point leaves either the
// old file or the new one, both complete.
func (j *Journal) compact() error {
	if err := j.sync(); err != nil {
		return err
	}
	src, err := os.Open(j.path)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := j.path + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		dst.Close()
		os.Remove(tmp)
		return err
	}
	w := bufio.NewWriterSize(dst, 1<<20)
	w.WriteString(magic)
	r := bufio.NewReaderSize(io.LimitReader(src, j.size), 1<<20)
	if _, err := r.Discard(len(magic)); err != nil {
		return fail(err)
	}
	size := int64(len(magic))
	frames := 0
	var hdr [9]byte
	scan(r, func(typ byte, buf []byte, _ int64, n int) {
		keep := false
		switch typ {
		case typeHeader, typeSeen:
			keep = true
		case typeEnqueued:
			keep = len(buf) >= 16 && !j.dead.has(binary.LittleEndian.Uint64(buf[8:]))
		case typeLearned, typeLearnEnd:
			keep = len(buf) >= 4 && binary.LittleEndian.Uint32(buf) == j.gen
		}
		if !keep {
			return
		}
		binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(buf)))
		hdr[8] = typ
		crc := crc32.NewIEEE()
		crc.Write(hdr[8:9])
		crc.Write(buf)
		binary.LittleEndian.PutUint32(hdr[4:8], crc.Sum32())
		w.Write(hdr[:])
		w.Write(buf)
		size += int64(n)
		frames++
	})
	if err := w.Flush(); err != nil {
		return fail(err)
	}
	if err := dst.Sync(); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp, j.path); err != nil {
		return fail(err)
	}
	if d, err := os.Open(filepath.Dir(j.path)); err == nil {
		d.Sync()
		d.Close()
	}
	j.f.Close()
	j.f = dst
	j.w = bufio.NewWriterSize(dst, 1<<20)
	j.size, j.live, j.frames = size, size, frames
	// Pending reads the old extent of the old file; the new file holds the
	// same pending jobs in its first j.size bytes.
	if j.old > 0 && !j.pendRead {
		j.old = size
	}
	j.Compacted++
	return nil
}

// Size returns the bytes written and the bytes still needed.
func (j *Journal) Size() (size, live int64) {
	if j == nil {
		return 0, 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.size, j.live
}

// Close flushes, syncs and closes the journal, returning the first write
// error seen during the run.
func (j *Journal) Close() error {
	if j == nil {
		return nil
	}
	close(j.stop)
	<-j.done
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.sync(); err != nil && j.err == nil {
		j.err = err
	}
	if err := j.f.Close(); err != nil && j.err == nil {
		j.err = err
	}
	return j.err
}
