package bed

import (
	"bufio"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// AccessLog records every request as one JSON line with the fields method,
// uri and status. Writes are buffered; call Flush periodically and before
// exit.
type AccessLog struct {
	mu sync.Mutex
	w  *bufio.Writer
}

// NewAccessLog returns an access log writing to w.
func NewAccessLog(w io.Writer) *AccessLog {
	return &AccessLog{w: bufio.NewWriterSize(w, 64<<10)}
}

// Wrap returns a handler that serves through next and logs each request once
// next has returned.
func (l *AccessLog) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)

		var arr [256]byte
		b := append(arr[:0], `{"method":`...)
		b = appendJSONString(b, r.Method)
		b = append(b, `,"uri":`...)
		b = appendJSONString(b, r.RequestURI)
		b = append(b, `,"status":`...)
		b = strconv.AppendInt(b, int64(sw.status), 10)
		b = append(b, "}\n"...)

		l.mu.Lock()
		_, _ = l.w.Write(b)
		l.mu.Unlock()
	})
}

// Flush writes buffered records to the underlying writer.
func (l *AccessLog) Flush() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Flush()
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.status = status
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(p)
}

// Unwrap supports http.ResponseController.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// appendJSONString appends s as a JSON string literal.
func appendJSONString(b []byte, s string) []byte {
	const hex = "0123456789abcdef"
	b = append(b, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			b = append(b, '\\', c)
		case c < 0x20:
			b = append(b, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		default:
			b = append(b, c)
		}
	}
	return append(b, '"')
}

// Latency returns a handler that delays every response by d, plus a
// random extra of up to jitter (a real server's spread of response times).
func Latency(next http.Handler, d time.Duration, jitter ...time.Duration) http.Handler {
	var j time.Duration
	if len(jitter) > 0 {
		j = jitter[0]
	}
	if d <= 0 && j <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wait := d
		if j > 0 {
			wait += time.Duration(rand.Int64N(int64(j)))
		}
		select {
		case <-time.After(wait):
		case <-r.Context().Done():
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RateLimit returns a handler that answers 429 with "Retry-After: 1" once a
// client (identified by its IP address) has made more than perSecond requests
// within the current one-second window.
func RateLimit(next http.Handler, perSecond int) http.Handler {
	if perSecond <= 0 {
		return next
	}
	return &rateLimiter{next: next, limit: perSecond, now: time.Now, clients: make(map[string]*rateWindow)}
}

type rateWindow struct {
	second int64
	count  int
}

type rateLimiter struct {
	next  http.Handler
	limit int
	now   func() time.Time

	mu      sync.Mutex
	clients map[string]*rateWindow
}

func (l *rateLimiter) allow(client string) bool {
	sec := l.now().Unix()
	l.mu.Lock()
	defer l.mu.Unlock()
	win := l.clients[client]
	if win == nil {
		win = &rateWindow{}
		l.clients[client] = win
	}
	if win.second != sec {
		win.second, win.count = sec, 0
	}
	win.count++
	return win.count <= l.limit
}

func (l *rateLimiter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	client, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		client = r.RemoteAddr
	}
	if !l.allow(client) {
		w.Header().Set("Retry-After", "1")
		write(w, http.StatusTooManyRequests, ctText, []byte("rate limit exceeded\n"))
		return
	}
	l.next.ServeHTTP(w, r)
}

// WAF returns a handler that behaves like a web application firewall's rate
// rule: a client (by IP address) that makes more than perSecond requests
// within one second is blocked for ban, during which every request it makes
// gets the same 403 page, with no Retry-After, as most firewalls send. A
// request made while blocked does not extend the block. Blocked is the
// number of requests answered with the block page so far.
func WAF(next http.Handler, perSecond int, ban time.Duration) *WAFHandler {
	return &WAFHandler{next: next, rate: rateLimiter{limit: perSecond, now: time.Now, clients: make(map[string]*rateWindow)},
		ban: ban, until: make(map[string]time.Time)}
}

// WAFHandler is the handler WAF returns.
type WAFHandler struct {
	next    http.Handler
	rate    rateLimiter
	ban     time.Duration
	mu      sync.Mutex
	until   map[string]time.Time
	Blocked atomic.Int64
	Bans    atomic.Int64
}

// wafPage is the block page: the same bytes for every URL.
var wafPage = []byte("<!doctype html><html><head><title>Access denied</title></head><body><h1>Access denied</h1>" +
	"<p>Your request was blocked by the security policy. Reference: 0x2f7a</p></body></html>\n")

func (f *WAFHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.rate.limit <= 0 || strings.HasPrefix(r.URL.Path, "/__bed/") {
		f.next.ServeHTTP(w, r)
		return
	}
	client, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		client = r.RemoteAddr
	}
	now := f.rate.now()
	f.mu.Lock()
	blocked := now.Before(f.until[client])
	f.mu.Unlock()
	if !blocked && !f.rate.allow(client) {
		f.mu.Lock()
		f.until[client] = now.Add(f.ban)
		f.mu.Unlock()
		f.Bans.Add(1)
		blocked = true
	}
	if blocked {
		f.Blocked.Add(1)
		write(w, http.StatusForbidden, "text/html; charset=utf-8", wafPage)
		return
	}
	f.next.ServeHTTP(w, r)
}

// Challenge returns a handler that stands for a bot-challenge service: a
// client without the clearance cookie gets a small page whose script sets
// the cookie and reloads, with the given status and, like Cloudflare, the
// header "cf-mitigated: challenge". With after > 0 the challenge starts
// only once a client exceeds after requests in one second, and lasts for
// that client for the given time (a rate rule's mitigation timeout); until
// then, and for clients holding the cookie, the site answers as usual.
// Challenged is the number of challenge pages served.
func Challenge(next http.Handler, status, after int, lasts time.Duration) *ChallengeHandler {
	return &ChallengeHandler{next: next, status: status, after: after, lasts: lasts,
		rate: rateLimiter{limit: after, now: time.Now, clients: make(map[string]*rateWindow)}, tripped: make(map[string]time.Time)}
}

// ChallengeHandler is the handler Challenge returns.
type ChallengeHandler struct {
	next       http.Handler
	status     int
	after      int
	lasts      time.Duration
	rate       rateLimiter
	mu         sync.Mutex
	tripped    map[string]time.Time
	Challenged atomic.Int64
}

var challengePage = []byte(`<!doctype html><html><head><title>Just a moment...</title>
<script>document.cookie = "bed_clearance=1; path=/"; setTimeout(function () { location.reload(); }, 50);</script>
</head><body><h1>Checking your browser before accessing the site.</h1>
<noscript>Enable JavaScript and cookies to continue.</noscript></body></html>
`)

func (c *ChallengeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/__bed/") {
		c.next.ServeHTTP(w, r)
		return
	}
	if ck, err := r.Cookie("bed_clearance"); err == nil && ck.Value == "1" {
		c.next.ServeHTTP(w, r)
		return
	}
	client, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		client = r.RemoteAddr
	}
	challenge := c.after <= 0
	if !challenge {
		now := c.rate.now()
		c.mu.Lock()
		challenge = now.Before(c.tripped[client])
		c.mu.Unlock()
		if !challenge && !c.rate.allow(client) {
			c.mu.Lock()
			c.tripped[client] = now.Add(c.lasts)
			c.mu.Unlock()
			challenge = true
		}
	}
	if !challenge {
		c.next.ServeHTTP(w, r)
		return
	}
	c.Challenged.Add(1)
	w.Header().Set("Cf-Mitigated", "challenge")
	write(w, c.status, "text/html; charset=utf-8", challengePage)
}

// Lossy returns a handler that breaks a share of the connections, as a lossy
// link or an overloaded proxy does: with probability drop the connection is
// closed before any answer, and with probability cut the answer's headers
// and the first half of its body are sent and the connection is then
// closed. The choice is made per request with a fixed seed. Broken counts
// the requests so treated.
func Lossy(next http.Handler, drop, cut float64, seed int64) *LossyHandler {
	return &LossyHandler{next: next, drop: drop, cut: cut, rnd: rand.New(rand.NewPCG(uint64(seed), 7))}
}

// LossyHandler is the handler Lossy returns.
type LossyHandler struct {
	next      http.Handler
	drop, cut float64
	mu        sync.Mutex
	rnd       *rand.Rand
	Broken    atomic.Int64
}

func (l *LossyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/__bed/") {
		l.next.ServeHTTP(w, r)
		return
	}
	l.mu.Lock()
	x := l.rnd.Float64()
	l.mu.Unlock()
	switch {
	case x < l.drop:
		l.Broken.Add(1)
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				c.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	case x < l.drop+l.cut:
		l.Broken.Add(1)
		rec := &bufferWriter{header: http.Header{}}
		l.next.ServeHTTP(rec, r)
		for k, v := range rec.header {
			w.Header()[k] = v
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(rec.body)))
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		w.WriteHeader(rec.status)
		w.Write(rec.body[:len(rec.body)/2])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic(http.ErrAbortHandler)
	}
	l.next.ServeHTTP(w, r)
}

// bufferWriter collects an answer in memory.
type bufferWriter struct {
	header http.Header
	status int
	body   []byte
}

func (b *bufferWriter) Header() http.Header  { return b.header }
func (b *bufferWriter) WriteHeader(code int) { b.status = code }
func (b *bufferWriter) Write(p []byte) (int, error) {
	b.body = append(b.body, p...)
	return len(p), nil
}
