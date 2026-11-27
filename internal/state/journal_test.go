package state

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestRoundTripAndTornTail(t *testing.T) {
	dir := t.TempDir()
	key := [16]byte{1, 2, 3}
	j, rec, err := Open(dir, key)
	if err != nil || rec != nil {
		t.Fatalf("open new: %v %v", rec, err)
	}
	seqs := map[uint64]uint64{}
	for i := uint64(1); i <= 100; i++ {
		j.Seen(i)
		var seq uint64
		if i%2 == 0 {
			seq = j.Enqueued(i, []byte{byte(i)})
			seqs[i] = seq
		}
		if i%4 == 0 {
			j.Done(i, seq)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate a crash in the middle of a write: append half a frame.
	path := filepath.Join(dir, "journal")
	before, _ := os.Stat(path)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.Write([]byte{9, 0, 0, 0, 1, 2, 3, 4, 'E', 0xff, 0xff})
	f.Close()

	j, rec, err = Open(dir, [16]byte{9})
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil || rec.HashKey != key {
		t.Fatalf("hash key not recovered: %+v", rec)
	}
	if len(rec.Seen) != 100 {
		t.Errorf("seen=%d", len(rec.Seen))
	}
	pend := pending(t, j)
	if len(pend) != 25 || rec.Pending != 25 { // even and not divisible by four
		t.Errorf("pending=%d (%d)", len(pend), rec.Pending)
	}
	for i, e := range pend {
		if e.Key%2 != 0 || e.Key%4 == 0 || len(e.Payload) != 1 || e.Payload[0] != byte(e.Key) || e.Seq != seqs[e.Key] {
			t.Errorf("bad pending entry %+v", e)
		}
		if i > 0 && e.Key <= pend[i-1].Key {
			t.Error("pending order not preserved")
		}
	}
	// The torn tail must be gone and appending must continue cleanly.
	if st, _ := os.Stat(path); st.Size() != before.Size() {
		t.Errorf("torn tail not truncated: %d vs %d", st.Size(), before.Size())
	}
	j.Done(2, seqs[2])
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, rec, err = Open(dir, key)
	if err != nil || rec.Pending != 24 {
		t.Fatalf("after second run: pending=%d err=%v", rec.Pending, err)
	}
	j.Close()
}

func pending(t *testing.T, j *Journal) []Entry {
	t.Helper()
	var out []Entry
	if err := j.Pending(func(e Entry) { out = append(out, e) }); err != nil {
		t.Fatal(err)
	}
	return out
}

// Compaction drops finished work and keeps everything a resume needs; the
// run goes on appending to the new file.
func TestCompactionKeepsWhatResumeNeeds(t *testing.T) {
	dir := t.TempDir()
	j, _, err := Open(dir, [16]byte{7})
	if err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 200)
	seqs := map[uint64]uint64{}
	for i := uint64(1); i <= 5000; i++ {
		j.Seen(i)
		seqs[i] = j.Enqueued(i, payload)
	}
	j.SaveLearned(map[string][][]byte{"old": {[]byte("x")}})
	for i := uint64(1); i <= 5000; i++ {
		if i%50 != 0 {
			j.Done(i, seqs[i])
		}
	}
	j.SaveLearned(map[string][][]byte{"a": {[]byte("one"), []byte("two")}, "b": {[]byte("three")}})
	before, live := j.Size()
	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	after, _ := j.Size()
	if after >= before/4 || after > live+1024 {
		t.Errorf("compaction: %d -> %d bytes, %d live", before, after, live)
	}
	// Work after the compaction lands in the new file.
	j.Seen(9001)
	s := j.Enqueued(9001, []byte("late"))
	j.Done(100, seqs[100])
	_ = s
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "journal.tmp")); err == nil {
		t.Error("temporary file left behind")
	}
	j, rec, err := Open(dir, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if len(rec.Seen) != 5001 || rec.HashKey != [16]byte{7} {
		t.Errorf("seen=%d key=%v", len(rec.Seen), rec.HashKey[:2])
	}
	pend := pending(t, j)
	if len(pend) != 100 { // 100 multiples of 50, less one finished, plus the late one
		t.Errorf("pending=%d, want 100", len(pend))
	}
	for _, e := range pend {
		if e.Key != 9001 && (e.Key%50 != 0 || e.Key == 100 || len(e.Payload) != 200) {
			t.Errorf("unexpected pending %d", e.Key)
		}
	}
	if len(rec.Learned) != 2 || len(rec.Learned["a"]) != 2 || string(rec.Learned["b"][0]) != "three" || rec.Learned["old"] != nil {
		t.Errorf("learned = %v", rec.Learned)
	}
}

// A journal that is mostly finished work is compacted on its own while the
// run goes on, and a job finished after being restored is not restored again.
func TestCompactsDuringRunAndOnResume(t *testing.T) {
	dir := t.TempDir()
	j, _, _ := Open(dir, [16]byte{1})
	j.compactAt = 100 << 10
	payload := make([]byte, 300)
	var keep []Entry
	for i := uint64(1); i <= 4000; i++ {
		seq := j.Enqueued(i, payload)
		if i%100 == 0 {
			keep = append(keep, Entry{Key: i, Seq: seq})
		} else {
			j.Done(i, seq)
		}
	}
	j.mu.Lock()
	j.maybeCompact()
	n := j.Compacted
	j.mu.Unlock()
	if n != 1 {
		t.Fatalf("compacted %d times, want 1", n)
	}
	j.Close()
	j, rec, _ := Open(dir, [16]byte{})
	if rec.Pending != len(keep) {
		t.Fatalf("pending=%d want %d", rec.Pending, len(keep))
	}
	j.Done(keep[0].Key, keep[0].Seq)
	if got := pending(t, j); len(got) != len(keep)-1 {
		t.Errorf("restored %d, want %d", len(got), len(keep)-1)
	}
	j.Close()
}

func TestRejectsForeignFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "journal"), []byte("something else entirely"), 0o600)
	if _, _, err := Open(dir, [16]byte{}); err == nil {
		t.Error("foreign file accepted as a journal")
	}
}

// A save torn by a crash leaves parts of a generation with no end frame;
// the next save must use a new number, or those parts join its set.
func TestTornSaveDoesNotLeakIntoTheNextSet(t *testing.T) {
	dir := t.TempDir()
	j, _, err := Open(dir, [16]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	j.SaveLearned(map[string][][]byte{"k": {[]byte("A")}})
	var g [4]byte
	binary.LittleEndian.PutUint32(g[:], j.gen+1)
	j.mu.Lock()
	j.frame(typeLearned, g[:], append([]byte{1}, 'k'), []byte("STALE"))
	j.mu.Unlock()
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, rec, err := Open(dir, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.Learned["k"]; len(got) != 1 || string(got[0]) != "A" {
		t.Fatalf("after the torn save: %q", got)
	}
	j.SaveLearned(map[string][][]byte{"k": {[]byte("B")}})
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, rec, err = Open(dir, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if got := rec.Learned["k"]; len(got) != 1 || string(got[0]) != "B" {
		t.Errorf("learned k = %q, want only B", got)
	}
}
