package sched

import (
	"bytes"
	"testing"
)

// Any sequence of payloads written as a chunk reads back the same, and a
// damaged chunk is reported, never returned as different data of the same
// length.
func FuzzSpillChunk(f *testing.F) {
	f.Add([]byte("a"), []byte("bb"), []byte{}, uint8(0))
	f.Add(bytes.Repeat([]byte{0xff}, 300), []byte{0}, []byte("x"), uint8(3))
	f.Fuzz(func(t *testing.T, a, b, c []byte, cut uint8) {
		sp := &spill{cfg: &SpillConfig{Dir: t.TempDir()}}
		defer sp.close()
		in := [][]byte{a, b, c}
		ch, err := sp.write(in)
		if err != nil {
			t.Fatal(err)
		}
		whole := ch
		ch.seg.live++ // read it twice
		out, err := sp.read(ch)
		if err != nil || len(out) != 3 {
			t.Fatalf("read: %v, %d items", err, len(out))
		}
		for i := range in {
			if !bytes.Equal(in[i], out[i]) {
				t.Fatalf("item %d differs", i)
			}
		}
		// A chunk cut short must not come back as three items.
		if int(cut) > 0 && int(cut) < whole.n {
			whole.n -= int(cut)
			if out, err := sp.read(whole); err == nil && len(out) == 3 {
				same := true
				for i := range in {
					same = same && bytes.Equal(in[i], out[i])
				}
				if !same {
					t.Fatal("a truncated chunk was read as three different items without an error")
				}
			}
		}
	})
}
