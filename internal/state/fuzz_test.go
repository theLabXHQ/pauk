package state

import (
	"os"
	"path/filepath"
	"testing"
)

// Whatever bytes a journal file holds, opening it must not panic, must not
// read past the damage, and must leave a file that can be appended to and
// opened again.
func FuzzOpen(f *testing.F) {
	dir := f.TempDir()
	j, _, _ := Open(dir, [16]byte{1})
	for i := uint64(1); i < 20; i++ {
		j.Seen(i)
		s := j.Enqueued(i, []byte("payload"))
		if i%3 == 0 {
			j.Done(i, s)
		}
	}
	j.SaveLearned(map[string][][]byte{"k": {[]byte("v")}})
	j.Close()
	good, _ := os.ReadFile(filepath.Join(dir, "journal"))
	f.Add(good)
	f.Add(good[:len(good)/2])
	f.Add(append(append([]byte{}, good...), 0xff, 0xff, 0xff, 0x7f, 1, 2, 3, 4, 'E'))
	f.Add([]byte(magic))
	f.Add([]byte("not a journal"))
	f.Fuzz(func(t *testing.T, data []byte) {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "journal"), data, 0o600); err != nil {
			t.Skip()
		}
		j, rec, err := Open(d, [16]byte{2})
		if err != nil {
			return // refused as a whole: fine
		}
		n := 0
		j.Pending(func(Entry) { n++ })
		if rec != nil && n > rec.Pending {
			t.Fatalf("%d pending entries streamed, %d announced", n, rec.Pending)
		}
		s := j.Enqueued(99, []byte("x"))
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		j2, rec2, err := Open(d, [16]byte{3})
		if err != nil {
			t.Fatalf("a journal that was opened and appended to does not open again: %v", err)
		}
		found := false
		j2.Pending(func(e Entry) {
			if e.Key == 99 && e.Seq == s {
				found = true
			}
		})
		if !found && rec2 != nil {
			t.Fatal("the job appended after recovery was lost")
		}
		j2.Close()
	})
}
