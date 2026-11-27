package bed

import (
	"encoding/json"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Technique labels of the multi-host bed.
const (
	TechHostRoot = "host-root"
	TechHostPage = "host-page"
)

// MultiHostOptions configures NewMultiHost. Zero values select the defaults.
type MultiHostOptions struct {
	Hosts int // number of virtual hosts; default 100, at most 25,000 (beyond 1,000 only the 127.1.A.B spelling names them)
	Pages int // tree pages per host, next to its root; default 50
	// SlowHost answers every request after SlowDelay. Default: the host
	// before the last. A negative value disables it.
	SlowHost  int
	SlowDelay time.Duration // default 2 s
	// LimitHost answers 429 with "Retry-After: 1" once it has received more
	// than LimitRate requests within the current second, from all clients
	// together. Default: the last host. A negative value disables it.
	LimitHost int
	LimitRate int // default 5

	now func() time.Time // test clock
}

// MultiHost serves many small sites from one listener, told apart by the
// Host header: "h007.localhost:8080", "h007.bed.test" and "127.1.0.7:8080"
// all select host 7 (see ParseHostLabel). Every host has a root ("/") and
// Pages tree pages ("/p/<i>.html"). The root of host h links to the roots of
// hosts 2h+1, 2h+2 and h+1 (mod Hosts), so a crawl seeded at host 0 reaches
// every host. Links between hosts are absolute and keep the spelling and port
// of the request's Host header.
//
// Requests whose Host names no virtual host get a page linking to host 0 in
// both spellings.
type MultiHost struct {
	opt   MultiHostOptions
	hosts []mhHost
	bufs  sync.Pool
}

type mhHost struct {
	mu        sync.Mutex
	requests  int
	ok        int
	limited   int
	notFound  int
	first     time.Time
	last      time.Time
	seen      []uint64 // bit i: resource i answered 200 (0 = root, i+1 = page i)
	distinct  int
	complete  time.Time // when distinct reached the host's resource count
	winSecond int64
	winCount  int
	maxActive int
	active    int
}

// NewMultiHost builds the bed. SlowHost and LimitHost equal to 0 select the
// defaults (the last two hosts); host 0 is the seed and is never slow or
// limited.
func NewMultiHost(opt MultiHostOptions) *MultiHost {
	if opt.Hosts <= 0 {
		opt.Hosts = 100
	}
	if opt.Hosts > 25000 {
		opt.Hosts = 25000 // 127.1.A.B with A <= 250, B < 100
	}
	if opt.Pages <= 0 {
		opt.Pages = 50
	}
	if opt.SlowDelay <= 0 {
		opt.SlowDelay = 2 * time.Second
	}
	if opt.LimitRate <= 0 {
		opt.LimitRate = 5
	}
	if opt.SlowHost == 0 {
		opt.SlowHost = opt.Hosts - 2
	}
	if opt.LimitHost == 0 {
		opt.LimitHost = opt.Hosts - 1
	}
	if opt.SlowHost <= 0 || opt.SlowHost >= opt.Hosts {
		opt.SlowHost = -1
	}
	if opt.LimitHost <= 0 || opt.LimitHost >= opt.Hosts || opt.LimitHost == opt.SlowHost {
		opt.LimitHost = -1
	}
	if opt.now == nil {
		opt.now = time.Now
	}
	m := &MultiHost{opt: opt, hosts: make([]mhHost, opt.Hosts)}
	for i := range m.hosts {
		m.hosts[i].seen = make([]uint64, (opt.Pages+1+63)/64)
	}
	m.bufs.New = func() any {
		b := make([]byte, 0, 1024)
		return &b
	}
	return m
}

// Options returns the effective options; a disabled SlowHost or LimitHost is -1.
func (m *MultiHost) Options() MultiHostOptions { return m.opt }

// HostLabel returns the label of host h: "h000", "h001", ...
func HostLabel(h int) string {
	var b [8]byte
	return string(appendHostLabel(b[:0], h))
}

func appendHostLabel(b []byte, h int) []byte {
	if h >= 1000 {
		return strconv.AppendInt(append(b, 'h'), int64(h), 10)
	}
	return append(b, 'h', byte('0'+h/100%10), byte('0'+h/10%10), byte('0'+h%10))
}

// ParseHostLabel reads the virtual host index from a Host header value or a
// URL host. Two spellings are accepted:
//
//   - a name whose first label is "h" and three digits, or four or five
//     without a leading zero for hosts from 1,000; the rest
//     (".localhost:8080", ".bed.test") is returned as suffix;
//   - a loopback address 127.1.A.B with B < 100, which is host 100*A+B; the
//     port (":8080") is returned as suffix. This spelling needs no name
//     resolution, but the listener must be bound to the wildcard address.
func ParseHostLabel(host string) (h int, suffix string, ok bool) {
	if rest, isIP := strings.CutPrefix(host, "127.1."); isIP {
		addr, port := rest, ""
		if i := strings.IndexByte(rest, ':'); i >= 0 {
			addr, port = rest[:i], rest[i:]
		}
		a, b, cut := strings.Cut(addr, ".")
		hi, ok1 := smallInt(a, 255)
		lo, ok2 := smallInt(b, 99)
		if !cut || !ok1 || !ok2 {
			return 0, "", false
		}
		return hi*100 + lo, port, true
	}
	if len(host) < 4 || host[0] != 'h' && host[0] != 'H' {
		return 0, "", false
	}
	n := 1
	for n < len(host) && n <= 5 && host[n] >= '0' && host[n] <= '9' {
		h = h*10 + int(host[n]-'0')
		n++
	}
	if digits := n - 1; digits < 3 || digits > 3 && (host[1] == '0' || h < 1000) {
		return 0, "", false
	}
	suffix = host[n:]
	if suffix != "" && suffix[0] != '.' && suffix[0] != ':' {
		return 0, "", false
	}
	return h, suffix, true
}

// smallInt parses a canonical decimal number of at most three digits.
func smallInt(s string, limit int) (int, bool) {
	if s == "" || len(s) > 3 || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, n <= limit
}

// HostAddr returns the loopback address spelling of host h: "127.1.0.42".
func HostAddr(h int) string {
	return "127.1." + strconv.Itoa(h/100) + "." + strconv.Itoa(h%100)
}

// appendHostName appends the authority of host o in the spelling the request
// used: byAddr selects the address form.
func appendHostName(b []byte, o int, byAddr bool, suffix string) []byte {
	if byAddr {
		b = append(b, HostAddr(o)...)
	} else {
		b = appendHostLabel(b, o)
	}
	return append(b, suffix...)
}

// Entries iterates over the inventory: per host, the root and the tree pages.
func (m *MultiHost) Entries() iter.Seq[Entry] {
	return func(yield func(Entry) bool) {
		for h := range m.opt.Hosts {
			label := HostLabel(h)
			if !yield(Entry{Path: "/", Technique: TechHostRoot, Kind: KindPage, Host: label}) {
				return
			}
			for i := range m.opt.Pages {
				if !yield(Entry{Path: "/p/" + strconv.Itoa(i) + ".html", Technique: TechHostPage, Kind: KindPage, Host: label}) {
					return
				}
			}
		}
	}
}

// pageIndex parses "/p/<i>.html" with the canonical spelling of i < Pages.
func (m *MultiHost) pageIndex(p string) (int, bool) {
	d, ok := strings.CutPrefix(p, "/p/")
	if !ok {
		return 0, false
	}
	d, ok = strings.CutSuffix(d, ".html")
	if !ok || d == "" || len(d) > 9 || (len(d) > 1 && d[0] == '0') {
		return 0, false
	}
	n := 0
	for i := 0; i < len(d); i++ {
		c := d[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, n < m.opt.Pages
}

// ServeHTTP implements http.Handler.
func (m *MultiHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/__bed/stats":
		m.serveStats(w)
		return
	case "/__bed/inventory":
		w.Header().Set("Content-Type", ctJSON)
		_ = WriteEntries(w, m.Entries())
		return
	}
	h, suffix, ok := ParseHostLabel(r.Host)
	if !ok {
		m.serveLanding(w, r)
		return
	}
	if h >= m.opt.Hosts {
		write(w, http.StatusNotFound, ctText, []byte("unknown virtual host\n"))
		return
	}

	// Resource index: 0 is the root, i+1 is tree page i, -1 is a miss.
	res := -1
	if r.URL.Path == "/" {
		res = 0
	} else if i, ok := m.pageIndex(r.URL.Path); ok {
		res = i + 1
	}

	host := &m.hosts[h]
	now := m.opt.now()
	host.mu.Lock()
	host.requests++
	if host.first.IsZero() {
		host.first = now
	}
	host.last = now
	limited := false
	if h == m.opt.LimitHost {
		if sec := now.Unix(); sec != host.winSecond {
			host.winSecond, host.winCount = sec, 0
		}
		host.winCount++
		limited = host.winCount > m.opt.LimitRate
	}
	switch {
	case limited:
		host.limited++
	case res < 0:
		host.notFound++
	}
	host.active++
	host.maxActive = max(host.maxActive, host.active)
	host.mu.Unlock()
	defer func() {
		host.mu.Lock()
		host.active--
		host.mu.Unlock()
	}()

	if limited {
		w.Header().Set("Retry-After", "1")
		write(w, http.StatusTooManyRequests, ctText, []byte("rate limit exceeded\n"))
		return
	}
	if h == m.opt.SlowHost {
		select {
		case <-time.After(m.opt.SlowDelay):
		case <-r.Context().Done():
			return
		}
	}
	if res < 0 {
		write(w, http.StatusNotFound, ctHTML, []byte("<!doctype html><title>404 Not Found</title><h1>Not Found</h1>\n"))
		return
	}

	bp := m.bufs.Get().(*[]byte)
	var buf []byte
	if res == 0 {
		buf = m.appendRoot((*bp)[:0], h, strings.HasPrefix(r.Host, "127."), suffix)
	} else {
		buf = m.appendPage((*bp)[:0], h, res-1)
	}
	write(w, http.StatusOK, ctHTML, buf)
	*bp = buf
	m.bufs.Put(bp)

	// Counted once the response is written, so that the completion time of
	// the slow host includes its delay.
	done := m.opt.now()
	host.mu.Lock()
	host.ok++
	host.last = done
	if word, bit := res/64, uint64(1)<<(res%64); host.seen[word]&bit == 0 {
		host.seen[word] |= bit
		host.distinct++
		if host.distinct == m.opt.Pages+1 {
			host.complete = done
		}
	}
	host.mu.Unlock()
}

func (m *MultiHost) serveLanding(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		write(w, http.StatusNotFound, ctText, []byte("unknown virtual host\n"))
		return
	}
	port := ""
	if i := strings.LastIndexByte(r.Host, ':'); i >= 0 && !strings.HasSuffix(r.Host, "]") {
		port = r.Host[i:]
	}
	write(w, http.StatusOK, ctHTML, []byte(`<!doctype html><title>multi-host bed</title><p><a href="http://h000.localhost`+
		port+`/">h000 by name</a> <a href="http://`+HostAddr(0)+port+`/">h000 by address</a></p>`+"\n"))
}

// hostLinks returns the hosts the root of host h links to; -1 is no link.
func (m *MultiHost) hostLinks(h int) [3]int {
	n := m.opt.Hosts
	out := [3]int{-1, -1, (h + 1) % n}
	if c := 2*h + 1; c < n {
		out[0] = c
	}
	if c := 2*h + 2; c < n {
		out[1] = c
	}
	if out[2] == out[0] || out[2] == out[1] {
		out[2] = -1
	}
	return out
}

func (m *MultiHost) appendRoot(b []byte, h int, byAddr bool, suffix string) []byte {
	b = append(b, `<!doctype html><html><head><meta charset="utf-8"><title>Host `...)
	b = appendHostLabel(b, h)
	b = append(b, `</title></head><body><h1>Host `...)
	b = appendHostLabel(b, h)
	b = append(b, `</h1><p><a href="/p/0.html">pages</a></p><ul>`...)
	for _, o := range m.hostLinks(h) {
		if o < 0 || o == h {
			continue
		}
		b = append(b, `<li><a href="http://`...)
		b = appendHostName(b, o, byAddr, suffix)
		b = append(b, `/">host `...)
		b = appendHostLabel(b, o)
		b = append(b, `</a></li>`...)
	}
	return append(b, `</ul></body></html>`...)
}

// appendPage renders tree page i of host h: links to its children and one
// link back into the tree, all on the same host.
func (m *MultiHost) appendPage(b []byte, h, i int) []byte {
	b = append(b, `<!doctype html><html><head><meta charset="utf-8"><title>`...)
	b = appendHostLabel(b, h)
	b = append(b, ` page `...)
	b = strconv.AppendInt(b, int64(i), 10)
	b = append(b, `</title></head><body><h1>`...)
	b = appendHostLabel(b, h)
	b = append(b, ` page `...)
	b = strconv.AppendInt(b, int64(i), 10)
	b = append(b, `</h1><ul>`...)
	for c := treeFanout*i + 1; c <= treeFanout*i+treeFanout && c < m.opt.Pages; c++ {
		b = append(b, `<li><a href="/p/`...)
		b = strconv.AppendInt(b, int64(c), 10)
		b = append(b, `.html">child `...)
		b = strconv.AppendInt(b, int64(c), 10)
		b = append(b, `</a></li>`...)
	}
	x := int(mix64(uint64(h)<<32|uint64(i)) % uint64(m.opt.Pages))
	b = append(b, `</ul><p>See also <a href="`...)
	b = strconv.AppendInt(b, int64(x), 10)
	b = append(b, `.html">page `...)
	b = strconv.AppendInt(b, int64(x), 10)
	return append(b, `</a> and <a href="/">the host root</a>.</p></body></html>`...)
}

// MultiHostStat is the server-side record of one virtual host.
type MultiHostStat struct {
	Host      string `json:"host"`
	Role      string `json:"role"` // "normal", "slow" or "limited"
	Resources int    `json:"resources"`
	Requests  int    `json:"requests"`
	OK        int    `json:"ok"`
	Limited   int    `json:"limited"`   // answered 429
	NotFound  int    `json:"not_found"` // answered 404
	Distinct  int    `json:"distinct"`  // distinct resources answered 200
	MaxActive int    `json:"max_active"`
	// Times are Unix milliseconds; 0 means "never".
	FirstMs    int64 `json:"first_ms"`
	LastMs     int64 `json:"last_ms"`
	CompleteMs int64 `json:"complete_ms"` // when Distinct reached Resources
}

// MultiHostStats is the body of /__bed/stats.
type MultiHostStats struct {
	Hosts       int             `json:"hosts"`
	Pages       int             `json:"pages"`
	SlowHost    string          `json:"slow_host"`
	SlowDelayMs int64           `json:"slow_delay_ms"`
	LimitHost   string          `json:"limit_host"`
	LimitRate   int             `json:"limit_rate"`
	Requests    int             `json:"requests"`
	Complete    int             `json:"complete"` // hosts with every resource answered 200
	PerHost     []MultiHostStat `json:"per_host"`
}

func unixMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// Stats returns a snapshot of the per-host counters.
func (m *MultiHost) Stats() MultiHostStats {
	st := MultiHostStats{
		Hosts: m.opt.Hosts, Pages: m.opt.Pages,
		SlowDelayMs: m.opt.SlowDelay.Milliseconds(), LimitRate: m.opt.LimitRate,
		PerHost: make([]MultiHostStat, m.opt.Hosts),
	}
	if m.opt.SlowHost >= 0 {
		st.SlowHost = HostLabel(m.opt.SlowHost)
	}
	if m.opt.LimitHost >= 0 {
		st.LimitHost = HostLabel(m.opt.LimitHost)
	}
	for h := range m.hosts {
		host := &m.hosts[h]
		role := "normal"
		switch h {
		case m.opt.SlowHost:
			role = "slow"
		case m.opt.LimitHost:
			role = "limited"
		}
		host.mu.Lock()
		st.PerHost[h] = MultiHostStat{
			Host: HostLabel(h), Role: role, Resources: m.opt.Pages + 1,
			Requests: host.requests, OK: host.ok, Limited: host.limited, NotFound: host.notFound,
			Distinct: host.distinct, MaxActive: host.maxActive,
			FirstMs: unixMs(host.first), LastMs: unixMs(host.last), CompleteMs: unixMs(host.complete),
		}
		host.mu.Unlock()
		st.Requests += st.PerHost[h].Requests
		if st.PerHost[h].CompleteMs != 0 {
			st.Complete++
		}
	}
	return st
}

func (m *MultiHost) serveStats(w http.ResponseWriter) {
	body, _ := json.MarshalIndent(m.Stats(), "", " ")
	write(w, http.StatusOK, ctJSON, append(body, '\n'))
}
