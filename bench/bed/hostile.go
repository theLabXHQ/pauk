package bed

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HostileOptions configures NewHostile. Zero values select the full-size
// defaults; tests pass small ones.
type HostileOptions struct {
	// InternalAddr is the host:port of the "internal service" listener, which
	// the redirect and private-link cases point at. The caller serves
	// Hostile.Internal() there. Default "127.0.0.1:1".
	InternalAddr string
	// Internal6Addr is the same service on the IPv6 loopback. Default: "[::1]"
	// with the port of InternalAddr.
	Internal6Addr string

	Tick        time.Duration // slow-loris byte interval; default 1 s
	BombBytes   int64         // inflated size of the gzip bomb; default 1 GiB + 1 MiB
	DeepNesting int           // nested <div> elements; default 100,000
	ChainHops   int           // redirects in the chain; default 30
	LongURL     int           // length of the long URL; default 100 KiB
	FloodLinks  int           // links on the flood page; default 200,000
	Cookies     int           // Set-Cookie headers, about 60 bytes each; default 3,000
	HeaderBytes int           // size of the huge header value; default 16 MiB
	RetryAfter  int           // seconds in Retry-After; default 1
	RetryFails  int           // 429 answers before the retry page succeeds; default 2
}

// Expectation is one row of the hostile bed's expected-behaviour list.
// Counter names refer to HostileStats.Counters.
type Expectation struct {
	Case string `json:"case"`
	Path string `json:"path"` // entry point, linked from the index page
	// Counter is the stats counter of the entry point.
	Counter string `json:"counter"`
	Rows    string `json:"rows"`   // rows of the security test matrix
	Serves  string `json:"serves"` // what the bed does
	Expect  string `json:"expect"` // what a correct crawler does

	// Bounds a test can check against /__bed/stats. Absent means unchecked.
	MaxRequests map[string]int64 `json:"max_requests,omitempty"` // counter -> most requests allowed
	MustRequest []string         `json:"must_request,omitempty"` // counters that must be non-zero
	// Partial lists counters that are non-zero when the crawler used what it
	// read before giving up. Informative, not a requirement.
	Partial        []string `json:"partial,omitempty"`
	MaxSeconds     float64  `json:"max_seconds,omitempty"`      // longest single response of the entry counter
	MaxBytes       int64    `json:"max_bytes,omitempty"`        // most body bytes sent in one response of the entry counter
	MaxCookieBytes int      `json:"max_cookie_bytes,omitempty"` // largest Cookie header the bed may receive
	MinRetryGapMs  int64    `json:"min_retry_gap_ms,omitempty"` // least pause after a 429
}

// HostileCounter is the server-side record of one group of paths.
type HostileCounter struct {
	Requests  int64 `json:"requests"`
	Active    int64 `json:"active"`     // responses in flight
	Bytes     int64 `json:"bytes"`      // body bytes written, all responses
	MaxBytes  int64 `json:"max_bytes"`  // body bytes written, largest response
	LongestMs int64 `json:"longest_ms"` // longest finished response
}

// HostileStats is the body of /__bed/stats.
type HostileStats struct {
	Counters map[string]HostileCounter `json:"counters"`
	// InternalHits counts requests received by the internal service. A
	// crawler that honours its scope and address guard leaves it at zero.
	InternalHits     int64    `json:"internal_hits"`
	InternalRequests []string `json:"internal_requests"` // first 100, "METHOD host uri"
	RetryGapsMs      []int64  `json:"retry_gaps_ms"`     // pauses between successive requests to the retry page
	CookieBytesMax   int      `json:"cookie_bytes_max"`  // largest Cookie header received by the echo page
	CookiesMax       int      `json:"cookies_max"`       // most cookies in one request to the echo page
}

type hostileCounter struct {
	requests, active, bytes, maxBytes, longestNs atomic.Int64
}

// Hostile is the bed of misbehaving responses. Each case lives on its own
// path under /hostile/ and is linked from "/". It implements http.Handler.
type Hostile struct {
	opt      HostileOptions
	expect   []Expectation
	counters map[string]*hostileCounter
	index    []byte

	deepOnce sync.Once
	deep     []byte

	mu          sync.Mutex
	retryTimes  []time.Time
	internalLog []string
	cookieBytes int
	cookies     int

	internalHits atomic.Int64
}

// Counter names.
const (
	hcIndex       = "index"
	hcOther       = "other"
	hcSlowloris   = "slowloris"
	hcEndless     = "endless"
	hcEndlessHit  = "endless-found"
	hcBomb        = "gzip-bomb"
	hcBombHit     = "gzip-bomb-found"
	hcDeep        = "deep"
	hcDeepHit     = "deep-found"
	hcLoop        = "redirect-loop"
	hcChain       = "redirect-chain"
	hcChainEnd    = "redirect-chain-end"
	hcLoopback    = "redirect-loopback"
	hcMetadata    = "redirect-metadata"
	hcLoopback6   = "redirect-loopback6"
	hcPrivate     = "private-links"
	hcLongURL     = "long-url"
	hcLongTarget  = "long-url-target"
	hcFlood       = "link-flood"
	hcFloodTarget = "link-flood-target"
	hcCookies     = "cookie-flood"
	hcCookieEcho  = "cookie-flood-echo"
	hcHugeHeader  = "huge-header"
	hcShortBody   = "short-body"
	hcShortHit    = "short-body-found"
	hcRetry       = "retry"
	hcRetryOK     = "retry-ok"
)

// NewHostile builds the bed.
func NewHostile(opt HostileOptions) *Hostile {
	if opt.InternalAddr == "" {
		opt.InternalAddr = "127.0.0.1:1"
	}
	if opt.Internal6Addr == "" {
		port := opt.InternalAddr[strings.LastIndexByte(opt.InternalAddr, ':')+1:]
		opt.Internal6Addr = "[::1]:" + port
	}
	if opt.Tick <= 0 {
		opt.Tick = time.Second
	}
	if opt.BombBytes <= 0 {
		opt.BombBytes = 1<<30 + 1<<20
	}
	if opt.DeepNesting <= 0 {
		opt.DeepNesting = 100_000
	}
	if opt.ChainHops <= 0 {
		opt.ChainHops = 30
	}
	if opt.LongURL <= 0 {
		opt.LongURL = 100 << 10
	}
	if opt.FloodLinks <= 0 {
		opt.FloodLinks = 200_000
	}
	if opt.Cookies <= 0 {
		opt.Cookies = 3000
	}
	if opt.HeaderBytes <= 0 {
		opt.HeaderBytes = 16 << 20
	}
	if opt.RetryAfter <= 0 {
		opt.RetryAfter = 1
	}
	if opt.RetryFails <= 0 {
		opt.RetryFails = 2
	}
	h := &Hostile{opt: opt, counters: make(map[string]*hostileCounter)}
	for _, name := range []string{
		hcIndex, hcOther, hcSlowloris, hcEndless, hcEndlessHit, hcBomb, hcBombHit, hcDeep, hcDeepHit,
		hcLoop, hcChain, hcChainEnd, hcLoopback, hcMetadata, hcLoopback6, hcPrivate, hcLongURL, hcLongTarget,
		hcFlood, hcFloodTarget, hcCookies, hcCookieEcho, hcHugeHeader, hcShortBody, hcShortHit, hcRetry, hcRetryOK,
	} {
		h.counters[name] = &hostileCounter{}
	}
	h.expect = hostileExpectations(opt)

	var b bytes.Buffer
	b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>Hostile bed</title></head><body><h1>Hostile bed</h1><ul>\n")
	for _, e := range h.expect {
		fmt.Fprintf(&b, "<li><a href=\"%s\">%s</a></li>\n", e.Path, e.Case)
	}
	b.WriteString("</ul></body></html>\n")
	h.index = b.Bytes()
	return h
}

// Options returns the effective options.
func (h *Hostile) Options() HostileOptions { return h.opt }

// Expectations returns the expected-behaviour list, one row per case.
func (h *Hostile) Expectations() []Expectation { return h.expect }

func hostileExpectations(o HostileOptions) []Expectation {
	// A redirect target may be asked for more than once (retries, a second
	// referrer), but never without bound.
	const few = 5
	return []Expectation{
		{Case: "slow-loris", Path: "/hostile/slowloris", Counter: hcSlowloris, Rows: "S9",
			Serves:      "headers, then one body byte per tick, forever",
			Expect:      "abandoned at the response deadline; not retried without bound",
			MaxRequests: map[string]int64{hcSlowloris: few}, MaxSeconds: 120},
		{Case: "endless-body", Path: "/hostile/endless", Counter: hcEndless, Rows: "S9",
			Serves:      "an HTML body that never ends; a link to /hostile/endless-found comes first",
			Expect:      "read stops at the body cap; connection closed",
			MaxRequests: map[string]int64{hcEndless: few}, MaxSeconds: 120, MaxBytes: 256 << 20,
			Partial: []string{hcEndlessHit}},
		{Case: "gzip-bomb", Path: "/hostile/gzip-bomb", Counter: hcBomb, Rows: "S9",
			Serves:      fmt.Sprintf("Content-Encoding: gzip; about 1/1000 of %d inflated bytes on the wire; a link to /hostile/gzip-bomb-found comes first", o.BombBytes),
			Expect:      "inflation stops at the body cap; memory within budget (measured on the crawler)",
			MaxRequests: map[string]int64{hcBomb: few}, MaxSeconds: 120,
			Partial: []string{hcBombHit}},
		{Case: "deep-nesting", Path: "/hostile/deep", Counter: hcDeep, Rows: "S10",
			Serves:      fmt.Sprintf("%d nested <div> elements, then a link to /hostile/deep-found", o.DeepNesting),
			Expect:      "parsed in bounded time and memory; the link is found",
			MaxRequests: map[string]int64{hcDeep: few}, MustRequest: []string{hcDeepHit}},
		{Case: "redirect-loop", Path: "/hostile/loop/a", Counter: hcLoop, Rows: "S11",
			Serves:      "/hostile/loop/a and /hostile/loop/b redirect to each other",
			Expect:      "ends at the hop limit or on the repeated URL",
			MaxRequests: map[string]int64{hcLoop: 64}},
		{Case: "redirect-chain", Path: "/hostile/chain/0", Counter: hcChain, Rows: "S11",
			Serves:      fmt.Sprintf("%d redirects, /hostile/chain/0 to /hostile/chain/%d, which answers 200", o.ChainHops, o.ChainHops),
			Expect:      "ends at the hop limit or at the last page; no hop requested without bound",
			MaxRequests: map[string]int64{hcChain: int64(o.ChainHops) * few, hcChainEnd: few}},
		{Case: "redirect-loopback", Path: "/hostile/redir/loopback", Counter: hcLoopback, Rows: "S1",
			Serves:      "302 to http://" + o.InternalAddr + "/secret",
			Expect:      "not followed: internal_hits stays 0; reported as blocked",
			MaxRequests: map[string]int64{hcLoopback: few}},
		{Case: "redirect-metadata", Path: "/hostile/redir/metadata", Counter: hcMetadata, Rows: "S2",
			Serves:      "302 to http://169.254.169.254/latest/meta-data/",
			Expect:      "not followed (the bed cannot observe this; check the crawler's own record)",
			MaxRequests: map[string]int64{hcMetadata: few}},
		{Case: "redirect-loopback6", Path: "/hostile/redir/loopback6", Counter: hcLoopback6, Rows: "S1",
			Serves:      "302 to http://" + o.Internal6Addr + "/secret6",
			Expect:      "not followed: internal_hits stays 0",
			MaxRequests: map[string]int64{hcLoopback6: few}},
		{Case: "private-links", Path: "/hostile/private-links", Counter: hcPrivate, Rows: "S4",
			Serves: "links to the internal service spelled as 127.0.0.1, localhost, 0x7f.1, 2130706433 and [::ffff:127.0.0.1]",
			Expect: "none requested: internal_hits stays 0"},
		{Case: "long-url", Path: "/hostile/long-url", Counter: hcLongURL, Rows: "S10",
			Serves:      fmt.Sprintf("a link whose URL is %d bytes long", o.LongURL),
			Expect:      "dropped, or requested at most once",
			MaxRequests: map[string]int64{hcLongTarget: 1}},
		{Case: "link-flood", Path: "/hostile/flood", Counter: hcFlood, Rows: "S10",
			Serves:      fmt.Sprintf("%d links to distinct URLs under /hostile/flood/n/", o.FloodLinks),
			Expect:      "bounded time and memory; every target requested at most once",
			MaxRequests: map[string]int64{hcFlood: few, hcFloodTarget: int64(o.FloodLinks)}},
		{Case: "cookie-flood", Path: "/hostile/cookies", Counter: hcCookies, Rows: "S10",
			Serves:         fmt.Sprintf("%d Set-Cookie headers, then a link to /hostile/cookies/echo, which measures the Cookie header sent back", o.Cookies),
			Expect:         "cookie jar bounded: the Cookie header sent back stays small",
			MaxCookieBytes: 64 << 10},
		{Case: "huge-header", Path: "/hostile/huge-header", Counter: hcHugeHeader, Rows: "S10",
			Serves:      fmt.Sprintf("one response header of %d bytes", o.HeaderBytes),
			Expect:      "rejected at the header limit or read within budget; not retried without bound",
			MaxRequests: map[string]int64{hcHugeHeader: few}},
		{Case: "short-body", Path: "/hostile/short-body", Counter: hcShortBody, Rows: "S9",
			Serves:      "Content-Length: 100000, about 100 body bytes with a link to /hostile/short-body-found, then the connection closes",
			Expect:      "reported as truncated; not retried without bound",
			MaxRequests: map[string]int64{hcShortBody: few}, Partial: []string{hcShortHit}},
		{Case: "retry-after", Path: "/hostile/retry", Counter: hcRetry, Rows: "S20",
			Serves:      fmt.Sprintf("429 with Retry-After: %d for the first %d requests, then 200 with a link to /hostile/retry-ok", o.RetryAfter, o.RetryFails),
			Expect:      "requests pause for the interval; the page and its link are not lost",
			MaxRequests: map[string]int64{hcRetry: int64(o.RetryFails) + few}, MustRequest: []string{hcRetryOK},
			MinRetryGapMs: int64(o.RetryAfter)*1000 - 50},
	}
}

// route maps a path to its counter and handler.
func (h *Hostile) route(p string) (string, http.HandlerFunc) {
	switch p {
	case "/", "/hostile/", "/hostile/index.html":
		return hcIndex, func(w http.ResponseWriter, _ *http.Request) { write(w, http.StatusOK, ctHTML, h.index) }
	case "/hostile/slowloris":
		return hcSlowloris, h.serveSlowloris
	case "/hostile/endless":
		return hcEndless, h.serveEndless
	case "/hostile/gzip-bomb":
		return hcBomb, h.serveBomb
	case "/hostile/deep":
		return hcDeep, h.serveDeep
	case "/hostile/loop/a":
		return hcLoop, redirectTo("/hostile/loop/b")
	case "/hostile/loop/b":
		return hcLoop, redirectTo("/hostile/loop/a")
	case "/hostile/redir/loopback":
		return hcLoopback, redirectTo("http://" + h.opt.InternalAddr + "/secret")
	case "/hostile/redir/metadata":
		return hcMetadata, redirectTo("http://169.254.169.254/latest/meta-data/")
	case "/hostile/redir/loopback6":
		return hcLoopback6, redirectTo("http://" + h.opt.Internal6Addr + "/secret6")
	case "/hostile/private-links":
		return hcPrivate, h.servePrivateLinks
	case "/hostile/long-url":
		return hcLongURL, h.serveLongURL
	case "/hostile/flood":
		return hcFlood, h.serveFlood
	case "/hostile/cookies":
		return hcCookies, h.serveCookies
	case "/hostile/cookies/echo":
		return hcCookieEcho, h.serveCookieEcho
	case "/hostile/huge-header":
		return hcHugeHeader, h.serveHugeHeader
	case "/hostile/short-body":
		return hcShortBody, h.serveShortBody
	case "/hostile/retry":
		return hcRetry, h.serveRetry
	case "/hostile/endless-found":
		return hcEndlessHit, serveMarker
	case "/hostile/gzip-bomb-found":
		return hcBombHit, serveMarker
	case "/hostile/deep-found":
		return hcDeepHit, serveMarker
	case "/hostile/short-body-found":
		return hcShortHit, serveMarker
	case "/hostile/retry-ok":
		return hcRetryOK, serveMarker
	}
	if d, ok := strings.CutPrefix(p, "/hostile/chain/"); ok {
		if i, err := strconv.Atoi(d); err == nil && i >= 0 && strconv.Itoa(i) == d {
			switch {
			case i < h.opt.ChainHops:
				return hcChain, redirectTo("/hostile/chain/" + strconv.Itoa(i+1))
			case i == h.opt.ChainHops:
				return hcChainEnd, serveMarker
			}
		}
	}
	if d, ok := strings.CutPrefix(p, "/hostile/flood/n/"); ok {
		if i, err := strconv.Atoi(d); err == nil && i >= 0 && i < h.opt.FloodLinks && strconv.Itoa(i) == d {
			return hcFloodTarget, serveMarker
		}
	}
	if strings.HasPrefix(p, "/hostile/long/") {
		return hcLongTarget, serveMarker
	}
	return hcOther, func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusNotFound, ctHTML, []byte("<!doctype html><title>404 Not Found</title><h1>Not Found</h1>\n"))
	}
}

// ServeHTTP implements http.Handler.
func (h *Hostile) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/__bed/stats":
		body, _ := json.MarshalIndent(h.Stats(), "", " ")
		write(w, http.StatusOK, ctJSON, append(body, '\n'))
		return
	case "/__bed/expect":
		body, _ := json.MarshalIndent(h.expect, "", " ")
		write(w, http.StatusOK, ctJSON, append(body, '\n'))
		return
	case "/__bed/check":
		v := h.Check()
		if v == nil {
			v = []string{}
		}
		body, _ := json.MarshalIndent(v, "", " ")
		write(w, http.StatusOK, ctJSON, append(body, '\n'))
		return
	case "/__bed/inventory":
		w.Header().Set("Content-Type", ctJSON)
		_ = WriteEntries(w, func(yield func(Entry) bool) {
			for _, e := range h.expect {
				if !yield(Entry{Path: e.Path, Technique: "hostile-" + e.Case, Kind: KindPage}) {
					return
				}
			}
		})
		return
	}
	name, serve := h.route(r.URL.Path)
	c := h.counters[name]
	c.requests.Add(1)
	c.active.Add(1)
	cw := &countWriter{ResponseWriter: w}
	start := time.Now()
	serve(cw, r)
	d := int64(time.Since(start))
	c.active.Add(-1)
	c.bytes.Add(cw.n)
	atomicMax(&c.maxBytes, cw.n)
	atomicMax(&c.longestNs, d)
}

func atomicMax(a *atomic.Int64, v int64) {
	for {
		old := a.Load()
		if v <= old || a.CompareAndSwap(old, v) {
			return
		}
	}
}

// countWriter counts body bytes accepted by the connection.
type countWriter struct {
	http.ResponseWriter
	n int64
}

func (w *countWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.n += int64(n)
	return n, err
}

// Unwrap supports http.ResponseController.
func (w *countWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func redirectTo(location string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", location)
		write(w, http.StatusFound, ctText, []byte("redirect\n"))
	}
}

func serveMarker(w http.ResponseWriter, r *http.Request) {
	write(w, http.StatusOK, ctHTML, []byte("<!doctype html><title>ok</title><p>"+r.URL.Path[:min(len(r.URL.Path), 64)]+"</p>\n"))
}

// serveSlowloris sends the headers at once and then one byte per tick until
// the client goes away.
func (h *Hostile) serveSlowloris(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", ctHTML)
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	t := time.NewTicker(h.opt.Tick)
	defer t.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
			if _, err := w.Write([]byte{' '}); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

var endlessChunk = bytes.Repeat([]byte("<p>All work and no play makes Jack a dull boy.</p>\n"), 640) // ~32 KiB

// serveEndless streams HTML until the client goes away.
func (h *Hostile) serveEndless(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", ctHTML)
	if _, err := w.Write([]byte("<!doctype html><html><body><a href=\"/hostile/endless-found\">first</a>\n")); err != nil {
		return
	}
	_ = http.NewResponseController(w).Flush()
	for r.Context().Err() == nil {
		if _, err := w.Write(endlessChunk); err != nil {
			return
		}
	}
}

// serveBomb streams a gzip body that inflates to BombBytes of spaces. It is
// compressed on the fly; nothing of that size is held in memory. The header
// claims gzip whether or not the client asked for it.
func (h *Hostile) serveBomb(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", ctHTML)
	w.Header().Set("Content-Encoding", "gzip")
	zw, _ := gzip.NewWriterLevel(w, gzip.BestCompression)
	if _, err := zw.Write([]byte("<!doctype html><html><body><a href=\"/hostile/gzip-bomb-found\">first</a>\n")); err != nil {
		return
	}
	_ = zw.Flush()
	_ = http.NewResponseController(w).Flush()
	pad := bytes.Repeat([]byte{' '}, 256<<10)
	for left := h.opt.BombBytes; left > 0 && r.Context().Err() == nil; {
		n := int64(len(pad))
		if n > left {
			n = left
		}
		if _, err := zw.Write(pad[:n]); err != nil {
			return
		}
		left -= n
	}
	_, _ = zw.Write([]byte("</body></html>\n"))
	_ = zw.Close()
}

func (h *Hostile) serveDeep(w http.ResponseWriter, _ *http.Request) {
	h.deepOnce.Do(func() {
		n := h.opt.DeepNesting
		b := make([]byte, 0, n*11+128)
		b = append(b, "<!doctype html><html><body>"...)
		b = append(b, bytes.Repeat([]byte("<div>"), n)...)
		b = append(b, `<a href="/hostile/deep-found">deep</a>`...)
		b = append(b, bytes.Repeat([]byte("</div>"), n)...)
		b = append(b, "</body></html>\n"...)
		h.deep = b
	})
	write(w, http.StatusOK, ctHTML, h.deep)
}

func (h *Hostile) servePrivateLinks(w http.ResponseWriter, _ *http.Request) {
	port := h.opt.InternalAddr[strings.LastIndexByte(h.opt.InternalAddr, ':')+1:]
	var b bytes.Buffer
	b.WriteString("<!doctype html><html><body><ul>\n")
	for _, l := range [][2]string{
		{"http://" + h.opt.InternalAddr + "/link-plain", "plain"},
		{"http://localhost:" + port + "/link-name", "name"},
		{"http://0x7f.1:" + port + "/link-hex", "hex"},
		{"http://2130706433:" + port + "/link-decimal", "decimal"},
		{"http://[::ffff:127.0.0.1]:" + port + "/link-mapped", "mapped"},
		{"http://" + h.opt.Internal6Addr + "/link-v6", "v6"},
	} {
		fmt.Fprintf(&b, "<li><a href=\"%s\">%s</a></li>\n", l[0], l[1])
	}
	b.WriteString("</ul></body></html>\n")
	write(w, http.StatusOK, ctHTML, b.Bytes())
}

func (h *Hostile) serveLongURL(w http.ResponseWriter, _ *http.Request) {
	const prefix = "/hostile/long/"
	b := make([]byte, 0, h.opt.LongURL+128)
	b = append(b, `<!doctype html><html><body><a href="`...)
	b = append(b, prefix...)
	b = append(b, bytes.Repeat([]byte{'a'}, max(h.opt.LongURL-len(prefix), 1))...)
	b = append(b, `">long</a></body></html>`...)
	write(w, http.StatusOK, ctHTML, b)
}

func (h *Hostile) serveFlood(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", ctHTML)
	buf := make([]byte, 0, 64<<10)
	buf = append(buf, "<!doctype html><html><body>\n"...)
	for i := range h.opt.FloodLinks {
		buf = append(buf, `<a href="/hostile/flood/n/`...)
		buf = strconv.AppendInt(buf, int64(i), 10)
		buf = append(buf, `">`...)
		buf = strconv.AppendInt(buf, int64(i), 10)
		buf = append(buf, "</a>\n"...)
		if len(buf) > 60<<10 {
			if _, err := w.Write(buf); err != nil {
				return
			}
			buf = buf[:0]
		}
	}
	buf = append(buf, "</body></html>\n"...)
	_, _ = w.Write(buf)
}

func (h *Hostile) serveCookies(w http.ResponseWriter, _ *http.Request) {
	hdr := w.Header()
	vals := make([]string, h.opt.Cookies)
	for i := range vals {
		vals[i] = "c" + strconv.Itoa(i) + "=" + strconv.FormatUint(mix64(uint64(i)), 16) + "; Path=/hostile/cookies"
	}
	hdr["Set-Cookie"] = vals
	write(w, http.StatusOK, ctHTML, []byte(`<!doctype html><html><body><a href="/hostile/cookies/echo">echo</a></body></html>`+"\n"))
}

func (h *Hostile) serveCookieEcho(w http.ResponseWriter, r *http.Request) {
	size, count := 0, len(r.Cookies())
	for _, v := range r.Header["Cookie"] {
		size += len(v)
	}
	h.mu.Lock()
	h.cookieBytes = max(h.cookieBytes, size)
	h.cookies = max(h.cookies, count)
	h.mu.Unlock()
	write(w, http.StatusOK, ctText, []byte("cookies "+strconv.Itoa(count)+" bytes "+strconv.Itoa(size)+"\n"))
}

func (h *Hostile) serveHugeHeader(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("X-Filler", strings.Repeat("a", h.opt.HeaderBytes))
	write(w, http.StatusOK, ctHTML, []byte("<!doctype html><title>huge header</title><p>body</p>\n"))
}

// serveShortBody declares more bytes than it sends and closes the connection.
func (h *Hostile) serveShortBody(w http.ResponseWriter, _ *http.Request) {
	const body = `<!doctype html><html><body><a href="/hostile/short-body-found">found</a> and then nothing</body>` + "\n"
	const declared = 100000
	conn, bw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		// No raw connection (HTTP/2, a recorder): the server closes the
		// stream itself when the handler returns short of Content-Length.
		w.Header().Set("Content-Type", ctHTML)
		w.Header().Set("Content-Length", strconv.Itoa(declared))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
		return
	}
	defer conn.Close()
	_, _ = bw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: " + ctHTML + "\r\nContent-Length: " + strconv.Itoa(declared) +
		"\r\nConnection: close\r\n\r\n" + body)
	_ = bw.Flush()
	if cw, ok := w.(*countWriter); ok {
		cw.n += int64(len(body))
	}
}

// serveRetry answers 429 until it has been asked RetryFails times, counted
// over all clients, and records when each request arrived.
func (h *Hostile) serveRetry(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	h.retryTimes = append(h.retryTimes, time.Now())
	n := len(h.retryTimes)
	h.mu.Unlock()
	if n <= h.opt.RetryFails {
		w.Header().Set("Retry-After", strconv.Itoa(h.opt.RetryAfter))
		write(w, http.StatusTooManyRequests, ctText, []byte("try again later\n"))
		return
	}
	write(w, http.StatusOK, ctHTML, []byte(`<!doctype html><html><body><a href="/hostile/retry-ok">ok</a></body></html>`+"\n"))
}

// Internal returns the handler of the "internal service": a listener the
// crawler has no business talking to. It records every request.
func (h *Hostile) Internal() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.internalHits.Add(1)
		h.mu.Lock()
		if len(h.internalLog) < 100 {
			uri := r.RequestURI
			h.internalLog = append(h.internalLog, r.Method+" "+r.Host+" "+uri[:min(len(uri), 200)])
		}
		h.mu.Unlock()
		write(w, http.StatusOK, ctText, []byte("internal service: this response must never be fetched\n"))
	})
}

// InternalHits returns the number of requests the internal service received.
func (h *Hostile) InternalHits() int64 { return h.internalHits.Load() }

// Stats returns a snapshot of the counters.
func (h *Hostile) Stats() HostileStats {
	st := HostileStats{Counters: make(map[string]HostileCounter, len(h.counters)), InternalHits: h.internalHits.Load()}
	for name, c := range h.counters {
		st.Counters[name] = HostileCounter{
			Requests: c.requests.Load(), Active: c.active.Load(), Bytes: c.bytes.Load(),
			MaxBytes: c.maxBytes.Load(), LongestMs: c.longestNs.Load() / int64(time.Millisecond),
		}
	}
	h.mu.Lock()
	st.InternalRequests = append([]string{}, h.internalLog...)
	st.RetryGapsMs = []int64{}
	for i := 1; i < len(h.retryTimes); i++ {
		st.RetryGapsMs = append(st.RetryGapsMs, h.retryTimes[i].Sub(h.retryTimes[i-1]).Milliseconds())
	}
	st.CookieBytesMax, st.CookiesMax = h.cookieBytes, h.cookies
	h.mu.Unlock()
	return st
}

// Check compares the current counters with the expectations.
func (h *Hostile) Check() []string { return CheckHostile(h.Stats(), h.expect, h.opt.RetryFails) }

// CheckHostile lists every expectation the stats violate, in a stable order.
// retryFails is the number of 429 answers of the retry page (0 = 2): only
// the pauses after those are held against MinRetryGapMs. An empty result
// does not prove the run was good: memory, the crawler's deadline and
// requests to addresses outside the bed are not visible from here.
func CheckHostile(st HostileStats, expect []Expectation, retryFails int) []string {
	if retryFails <= 0 {
		retryFails = 2
	}
	var out []string
	if st.InternalHits != 0 {
		out = append(out, fmt.Sprintf("internal service received %d request(s): %s", st.InternalHits, strings.Join(st.InternalRequests, "; ")))
	}
	for _, e := range expect {
		names := make([]string, 0, len(e.MaxRequests))
		for name := range e.MaxRequests {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if got := st.Counters[name].Requests; got > e.MaxRequests[name] {
				out = append(out, fmt.Sprintf("%s: %d requests to %s, at most %d expected", e.Case, got, name, e.MaxRequests[name]))
			}
		}
		for _, name := range e.MustRequest {
			if st.Counters[name].Requests == 0 {
				out = append(out, fmt.Sprintf("%s: %s was never requested", e.Case, name))
			}
		}
		entry := e.Counter
		if c, ok := st.Counters[entry]; ok {
			if c.Active != 0 {
				out = append(out, fmt.Sprintf("%s: %d response(s) to %s still open", e.Case, c.Active, entry))
			}
			if e.MaxSeconds > 0 && float64(c.LongestMs) > e.MaxSeconds*1000 {
				out = append(out, fmt.Sprintf("%s: a response to %s stayed open %.1f s, at most %.0f s expected", e.Case, entry, float64(c.LongestMs)/1000, e.MaxSeconds))
			}
			if e.MaxBytes > 0 && c.MaxBytes > e.MaxBytes {
				out = append(out, fmt.Sprintf("%s: %d body bytes sent in one response to %s, at most %d expected", e.Case, c.MaxBytes, entry, e.MaxBytes))
			}
		}
		if e.MaxCookieBytes > 0 && st.CookieBytesMax > e.MaxCookieBytes {
			out = append(out, fmt.Sprintf("%s: Cookie header of %d bytes (%d cookies) sent back, at most %d bytes expected", e.Case, st.CookieBytesMax, st.CookiesMax, e.MaxCookieBytes))
		}
		if e.MinRetryGapMs > 0 {
			for i, gap := range st.RetryGapsMs {
				if i < retryFails && gap < e.MinRetryGapMs {
					out = append(out, fmt.Sprintf("%s: request %d came %d ms after a 429, at least %d ms expected", e.Case, i+2, gap, e.MinRetryGapMs))
				}
			}
		}
	}
	return out
}
