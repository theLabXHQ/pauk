// Package simhash fingerprints the tag structure of HTML documents so that
// pages built from the same template can be recognised although their text,
// and to a small degree their markup, differs.
//
// PAUK uses these fingerprints to decide where effort goes (which pages are
// worth another request or another render) and to annotate output. It never
// uses them to drop a link or a finding.
package simhash

import (
	"math/bits"
)

// maxTags bounds the work per document.
const maxTags = 3000

// Sig is the structural fingerprint of one document.
type Sig struct {
	Exact uint64 // hash of the exact sequence of start-tag names
	Sim   uint64 // SimHash over 3-grams of start-tag names
	Tags  int    // start tags read
}

const (
	fnvOffset = 14695981039346656037
	fnvPrime  = 1099511628211
)

func mix(x uint64) uint64 {
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	x ^= x >> 33
	return x
}

// Structure reads the document once and returns its fingerprint.
func Structure(body []byte) Sig {
	var (
		s      Sig
		counts [64]int32
		h1, h2 uint64
	)
	exact := uint64(fnvOffset)
	startTags(body, func(name []byte) bool {
		h := uint64(fnvOffset)
		for _, c := range name {
			h = (h ^ uint64(c)) * fnvPrime
			exact = (exact ^ uint64(c)) * fnvPrime
		}
		exact = (exact ^ 0xff) * fnvPrime
		s.Tags++
		if s.Tags >= 3 {
			g := mix(h1*0x9e3779b97f4a7c15 ^ h2*0xc2b2ae3d27d4eb4f ^ h)
			for i := 0; i < 64; i++ {
				// +1 where the bit is set, -1 where it is not.
				counts[i] += int32(g>>uint(i)&1)<<1 - 1
			}
		}
		h1, h2 = h2, h
		return s.Tags < maxTags
	})
	s.Exact = exact
	for i := 0; i < 64; i++ {
		if counts[i] > 0 {
			s.Sim |= 1 << uint(i)
		}
	}
	return s
}

// minTags is the document size below which a SimHash says too little, and
// only exact structure is compared.
const minTags = 24

// Near reports whether two documents have almost the same structure: at
// most maxDist of the 64 fingerprint bits differ. Small documents must match
// exactly.
func Near(a, b Sig, maxDist int) bool {
	if a.Exact == b.Exact {
		return true
	}
	if a.Tags < minTags || b.Tags < minTags {
		return false
	}
	return bits.OnesCount64(a.Sim^b.Sim) <= maxDist
}

// Index finds earlier documents whose structure is within distance 3 of a
// new one. It holds at most max fingerprints; when full it keeps answering
// but stops learning. An Index is not safe for concurrent use.
type Index struct {
	bands [4]map[uint16][]uint64
	exact map[uint64]struct{}
	n     int
	max   int
}

// NewIndex returns an index bounded to max documents.
func NewIndex(max int) *Index {
	ix := &Index{exact: map[uint64]struct{}{}, max: max}
	for i := range ix.bands {
		ix.bands[i] = map[uint16][]uint64{}
	}
	return ix
}

// Seen reports whether a document with nearly the same structure was added
// before, and adds this one.
func (ix *Index) Seen(s Sig) bool {
	if _, ok := ix.exact[s.Exact]; ok {
		return true
	}
	found := false
	if s.Tags >= minTags {
		// Two 64-bit values that differ in at most 3 bits agree on at least
		// one of four 16-bit bands.
	search:
		for b := 0; b < 4; b++ {
			for _, c := range ix.bands[b][uint16(s.Sim>>(16*uint(b)))] {
				if bits.OnesCount64(c^s.Sim) <= 3 {
					found = true
					break search
				}
			}
		}
	}
	if ix.n < ix.max {
		ix.n++
		ix.exact[s.Exact] = struct{}{}
		if s.Tags >= minTags && !found {
			for b := 0; b < 4; b++ {
				k := uint16(s.Sim >> (16 * uint(b)))
				if l := ix.bands[b][k]; len(l) < 64 {
					ix.bands[b][k] = append(l, s.Sim)
				}
			}
		}
	}
	return found
}
