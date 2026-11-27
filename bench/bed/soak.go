package bed

import (
	"encoding/json"
	"iter"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
)

// TechSoak labels the pages of the soak bed.
const TechSoak = "soak"

const (
	soakFanout   = 10
	soakBodySize = 1024 // every page is padded to this size
	// SoakMaxPages bounds the soak bed.
	SoakMaxPages = 10_000_000
)

// Soak is a procedural site of N pages that keeps no per-page state. Page i
// lives at "/p/<i>" and links to pages 10i+1 … 10i+10 below N, plus two
// pseudo-random earlier pages; "/" links to page 0, so every page is
// reachable. The only memory that grows with N is one bit per page, recording
// which pages were requested.
type Soak struct {
	pages int
	seed  uint64

	seen      []uint64 // bit i: page i was requested
	requests  atomic.Int64
	distinct  atomic.Int64
	notFound  atomic.Int64
	bufs      sync.Pool
	ctype     []string
	clen      []string
	rootBody  []byte
	rootCLen  []string
	notFoundB []byte
}

// NewSoak builds a soak site of the given number of pages (1 to SoakMaxPages).
func NewSoak(pages int, seed int64) *Soak {
	pages = min(max(pages, 1), SoakMaxPages)
	s := &Soak{
		pages: pages, seed: uint64(seed),
		seen:      make([]uint64, (pages+63)/64),
		ctype:     []string{ctHTML},
		clen:      []string{strconv.Itoa(soakBodySize)},
		rootBody:  []byte(`<!doctype html><html><head><title>Soak bed</title></head><body><a href="/p/0">start</a></body></html>` + "\n"),
		notFoundB: []byte("<!doctype html><title>404 Not Found</title><h1>Not Found</h1>\n"),
	}
	s.rootCLen = []string{strconv.Itoa(len(s.rootBody))}
	s.bufs.New = func() any {
		b := make([]byte, 0, soakBodySize)
		return &b
	}
	return s
}

// Pages returns the number of pages.
func (s *Soak) Pages() int { return s.pages }

// Entries iterates over the inventory: the root and every page.
func (s *Soak) Entries() iter.Seq[Entry] {
	return func(yield func(Entry) bool) {
		if !yield(Entry{Path: "/", Technique: TechStructure, Kind: KindPage}) {
			return
		}
		for i := range s.pages {
			if !yield(Entry{Path: "/p/" + strconv.Itoa(i), Technique: TechSoak, Kind: KindPage}) {
				return
			}
		}
	}
}

// pageID parses "/p/<i>" with the canonical spelling of i < pages.
func (s *Soak) pageID(p string) (int, bool) {
	if len(p) < 4 || len(p) > 11 || p[:3] != "/p/" || (len(p) > 4 && p[3] == '0') {
		return 0, false
	}
	n := 0
	for i := 3; i < len(p); i++ {
		c := p[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, n < s.pages
}

// earlier returns the k-th pseudo-random page before page i (i > 0).
func (s *Soak) earlier(i, k int) int {
	return int(mix64(s.seed^mix64(uint64(i)*2+uint64(k)+1)) % uint64(i))
}

// ServeHTTP implements http.Handler.
func (s *Soak) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if i, ok := s.pageID(p); ok {
		s.requests.Add(1)
		if bit := uint64(1) << (i & 63); atomic.OrUint64(&s.seen[i>>6], bit)&bit == 0 {
			s.distinct.Add(1)
		}
		bp := s.bufs.Get().(*[]byte)
		buf := s.appendPage((*bp)[:0], i)
		h := w.Header()
		h["Content-Type"] = s.ctype
		h["Content-Length"] = s.clen
		_, _ = w.Write(buf)
		*bp = buf
		s.bufs.Put(bp)
		return
	}
	switch p {
	case "/":
		s.requests.Add(1)
		h := w.Header()
		h["Content-Type"] = s.ctype
		h["Content-Length"] = s.rootCLen
		_, _ = w.Write(s.rootBody)
	case "/__bed/stats":
		body, _ := json.MarshalIndent(s.Stats(), "", " ")
		write(w, http.StatusOK, ctJSON, append(body, '\n'))
	case "/__bed/inventory":
		w.Header().Set("Content-Type", ctJSON)
		_ = WriteEntries(w, s.Entries())
	default:
		s.requests.Add(1)
		s.notFound.Add(1)
		write(w, http.StatusNotFound, ctHTML, s.notFoundB)
	}
}

const soakFiller = "Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor incididunt ut labore et dolore magna aliqua. "

// appendPage renders page i, padded with filler text to soakBodySize bytes.
func (s *Soak) appendPage(b []byte, i int) []byte {
	const tail = "</p></body></html>\n"
	b = append(b, `<!doctype html><html><head><meta charset="utf-8"><title>Page `...)
	b = strconv.AppendInt(b, int64(i), 10)
	b = append(b, `</title></head><body><p>`...)
	for c := soakFanout*i + 1; c <= soakFanout*i+soakFanout && c < s.pages; c++ {
		b = appendSoakLink(b, c)
	}
	if i > 0 {
		b = appendSoakLink(b, s.earlier(i, 0))
		b = appendSoakLink(b, s.earlier(i, 1))
	}
	b = append(b, `</p><p>`...)
	for len(b)+len(tail) < soakBodySize {
		b = append(b, soakFiller[:min(len(soakFiller), soakBodySize-len(tail)-len(b))]...)
	}
	return append(b, tail...)
}

func appendSoakLink(b []byte, i int) []byte {
	b = append(b, `<a href="/p/`...)
	b = strconv.AppendInt(b, int64(i), 10)
	b = append(b, `">`...)
	b = strconv.AppendInt(b, int64(i), 10)
	return append(b, "</a>\n"...)
}

// SoakStats is the body of /__bed/stats.
type SoakStats struct {
	Pages    int   `json:"pages"`
	Requests int64 `json:"requests"`  // everything but /__bed/
	Distinct int64 `json:"distinct"`  // distinct page ids requested
	NotFound int64 `json:"not_found"` // requests answered 404
}

// Stats returns a snapshot of the counters.
func (s *Soak) Stats() SoakStats {
	return SoakStats{Pages: s.pages, Requests: s.requests.Load(), Distinct: s.distinct.Load(), NotFound: s.notFound.Load()}
}
