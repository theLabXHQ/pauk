package bed

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var hrefRE = regexp.MustCompile(`href="([^"]+)"`)

// getHost performs an in-process request with the given Host header.
func getHost(h http.Handler, host, uri string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, uri, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// --- multi-host ---------------------------------------------------------------

func TestParseHostLabel(t *testing.T) {
	for _, c := range []struct {
		in     string
		h      int
		suffix string
		ok     bool
	}{
		{"h000.localhost:8080", 0, ".localhost:8080", true},
		{"h042.bed.test", 42, ".bed.test", true},
		{"H007.localhost", 7, ".localhost", true},
		{"h999", 999, "", true},
		{"127.1.0.42:8080", 42, ":8080", true},
		{"127.1.3.7", 307, "", true},
		{"127.1.0.100", 0, "", false},
		{"127.1.0.07", 0, "", false},
		{"127.0.0.1", 0, "", false},
		{"h01.localhost", 0, "", false},
		{"h0001.localhost", 0, "", false},
		{"127.0.0.1:8080", 0, "", false},
		{"host.localhost", 0, "", false},
		{"", 0, "", false},
	} {
		h, suffix, ok := ParseHostLabel(c.in)
		if h != c.h || suffix != c.suffix || ok != c.ok {
			t.Errorf("ParseHostLabel(%q) = %d, %q, %v; want %d, %q, %v", c.in, h, suffix, ok, c.h, c.suffix, c.ok)
		}
	}
}

func TestMultiHostCrawlReachesEveryHost(t *testing.T) {
	t.Run("by name", func(t *testing.T) {
		testMultiHostCrawl(t, func(h int) string { return HostLabel(h) + ".localhost:8080" })
	})
	t.Run("by address", func(t *testing.T) {
		testMultiHostCrawl(t, func(h int) string { return HostAddr(h) + ":8080" })
	})
}

func testMultiHostCrawl(t *testing.T, authority func(h int) string) {
	m := NewMultiHost(MultiHostOptions{Hosts: 9, Pages: 7, SlowDelay: time.Millisecond, LimitRate: 1 << 30})
	seen := map[string]bool{}
	queue := []string{"http://" + authority(0) + "/"}
	seen[queue[0]] = true
	for len(queue) > 0 {
		u, _ := url.Parse(queue[0])
		queue = queue[1:]
		rec := getHost(m, u.Host, u.RequestURI())
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", u, rec.Code)
		}
		for _, mm := range hrefRE.FindAllStringSubmatch(rec.Body.String(), -1) {
			ref, err := u.Parse(mm[1])
			if err != nil {
				t.Fatalf("%s: bad link %q", u, mm[1])
			}
			if s := ref.String(); !seen[s] {
				seen[s] = true
				queue = append(queue, s)
			}
		}
	}
	total := 0
	for e := range m.Entries() {
		total++
		h, _, _ := ParseHostLabel(e.Host)
		if u := "http://" + authority(h) + e.Path; !seen[u] {
			t.Errorf("not reached: %s", u)
		}
	}
	if total != 9*8 || len(seen) != total {
		t.Errorf("inventory %d, reached %d, want %d", total, len(seen), 9*8)
	}
	st := m.Stats()
	if st.Complete != 9 || st.Requests != total {
		t.Errorf("stats: complete %d requests %d, want 9 and %d", st.Complete, st.Requests, total)
	}
	if st.SlowHost != "h007" || st.LimitHost != "h008" {
		t.Errorf("default roles: slow %s limited %s", st.SlowHost, st.LimitHost)
	}
	for _, h := range st.PerHost {
		if h.Distinct != h.Resources || h.FirstMs == 0 || h.LastMs < h.FirstMs || h.CompleteMs == 0 {
			t.Errorf("host stat %+v", h)
		}
	}

	// The stats and inventory endpoints answer on any host name.
	var decoded MultiHostStats
	if err := json.Unmarshal(getHost(m, "127.0.0.1:8080", "/__bed/stats").Body.Bytes(), &decoded); err != nil || decoded.Hosts != 9 {
		t.Errorf("/__bed/stats: %v %+v", err, decoded)
	}
	inv, err := ReadInventory(getHost(m, "127.0.0.1:8080", "/__bed/inventory").Body)
	if err != nil || len(inv) != total || inv[len(inv)-1].Host != "h008" {
		t.Errorf("/__bed/inventory: %v, %d entries", err, len(inv))
	}
}

func TestMultiHostUnknownHostAndPaths(t *testing.T) {
	m := NewMultiHost(MultiHostOptions{Hosts: 4, Pages: 3})
	rec := getHost(m, "127.0.0.1:8080", "/")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `href="http://h000.localhost:8080/"`) ||
		!strings.Contains(rec.Body.String(), `href="http://127.1.0.0:8080/"`) {
		t.Errorf("landing page: %d %s", rec.Code, rec.Body)
	}
	for _, c := range []struct{ host, uri string }{
		{"h004.localhost", "/"}, {"127.0.0.1", "/p/0.html"}, {"h000.localhost", "/p/3.html"},
		{"h000.localhost", "/p/01.html"}, {"h000.localhost", "/nope"},
	} {
		if rec := getHost(m, c.host, c.uri); rec.Code != http.StatusNotFound {
			t.Errorf("%s%s: status %d, want 404", c.host, c.uri, rec.Code)
		}
	}
	if st := m.Stats().PerHost[0]; st.NotFound != 3 || st.Distinct != 0 {
		t.Errorf("h000 after misses: %+v", st)
	}
}

func TestMultiHostRateLimitAndSlowHost(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	m := NewMultiHost(MultiHostOptions{Hosts: 5, Pages: 3, SlowHost: 1, SlowDelay: 60 * time.Millisecond, LimitHost: 2, LimitRate: 2, now: clock})

	codes := func(host string, n int) []int {
		var out []int
		for range n {
			out = append(out, getHost(m, host, "/").Code)
		}
		return out
	}
	if got := codes("h002.bed.test", 4); got[0] != 200 || got[1] != 200 || got[2] != 429 || got[3] != 429 {
		t.Errorf("limited host, first second: %v", got)
	}
	if ra := getHost(m, "h002.bed.test", "/").Header().Get("Retry-After"); ra != "1" {
		t.Errorf("Retry-After %q", ra)
	}
	// The limit is per host: another host is not affected.
	if got := codes("h003.bed.test", 5); slicesContain(got, 429) {
		t.Errorf("normal host throttled: %v", got)
	}
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	if got := codes("h002.bed.test", 1); got[0] != 200 {
		t.Errorf("limited host, next second: %v", got)
	}

	start := time.Now()
	if rec := getHost(m, "h001.bed.test", "/"); rec.Code != 200 {
		t.Errorf("slow host: status %d", rec.Code)
	}
	if d := time.Since(start); d < 60*time.Millisecond {
		t.Errorf("slow host answered after %v, want at least 60ms", d)
	}
	start = time.Now()
	getHost(m, "h000.bed.test", "/")
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Errorf("normal host answered after %v", d)
	}

	st := m.Stats()
	if st.PerHost[1].Role != "slow" || st.PerHost[2].Role != "limited" || st.PerHost[0].Role != "normal" {
		t.Errorf("roles: %+v", st.PerHost[:3])
	}
	if h := st.PerHost[2]; h.Requests != 6 || h.Limited != 3 || h.OK != 3 {
		t.Errorf("limited host stat %+v", h)
	}
}

func slicesContain(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// --- hostile ------------------------------------------------------------------

// hostileBed starts a small hostile bed and its internal service.
func hostileBed(t *testing.T) (*Hostile, *httptest.Server, *httptest.Server) {
	t.Helper()
	var h *Hostile
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.Internal().ServeHTTP(w, r) }))
	t.Cleanup(internal.Close)
	h = NewHostile(HostileOptions{
		InternalAddr: internal.Listener.Addr().String(),
		Tick:         5 * time.Millisecond, BombBytes: 3 << 20, DeepNesting: 500, ChainHops: 6,
		LongURL: 5000, FloodLinks: 300, Cookies: 40, HeaderBytes: 20000,
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv, internal
}

var noFollow = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport:     &http.Transport{DisableCompression: true, DisableKeepAlives: true},
}

func fetch(t *testing.T, c *http.Client, u string) (*http.Response, []byte) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, body
}

func TestHostileIndexAndExpectations(t *testing.T) {
	h, srv, _ := hostileBed(t)
	_, index := fetch(t, noFollow, srv.URL+"/")
	var exp []Expectation
	_, raw := fetch(t, noFollow, srv.URL+"/__bed/expect")
	if err := json.Unmarshal(raw, &exp); err != nil || len(exp) != len(h.Expectations()) || len(exp) < 16 {
		t.Fatalf("/__bed/expect: %v, %d rows", err, len(exp))
	}
	st := h.Stats()
	names := map[string]bool{}
	for _, e := range exp {
		if names[e.Case] || e.Path == "" || e.Rows == "" || e.Serves == "" || e.Expect == "" {
			t.Errorf("bad expectation %+v", e)
		}
		names[e.Case] = true
		if !bytes.Contains(index, []byte(`href="`+e.Path+`"`)) {
			t.Errorf("index does not link %s", e.Path)
		}
		if name, _ := h.route(e.Path); name != e.Counter {
			t.Errorf("%s: path %s is counted as %q, expectation says %q", e.Case, e.Path, name, e.Counter)
		}
		for name := range e.MaxRequests {
			if _, ok := st.Counters[name]; !ok {
				t.Errorf("%s: unknown counter %q", e.Case, name)
			}
		}
		for _, name := range append(append([]string{}, e.MustRequest...), e.Partial...) {
			if _, ok := st.Counters[name]; !ok {
				t.Errorf("%s: unknown counter %q", e.Case, name)
			}
		}
	}
	inv, err := ReadInventory(bytes.NewReader(func() []byte { _, b := fetch(t, noFollow, srv.URL+"/__bed/inventory"); return b }()))
	if err != nil || len(inv) != len(exp) {
		t.Errorf("/__bed/inventory: %v, %d entries", err, len(inv))
	}
}

func TestHostileStreams(t *testing.T) {
	h, srv, _ := hostileBed(t)

	// Slow loris: the headers arrive at once, the body a byte per tick.
	resp, err := noFollow.Get(srv.URL + "/hostile/slowloris")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := io.ReadFull(resp.Body, make([]byte, 4)); err != nil {
		t.Fatalf("slowloris: %v", err)
	}
	if d := time.Since(start); d < 10*time.Millisecond {
		t.Errorf("slowloris: 4 bytes after %v, want at least 3 ticks", d)
	}
	if n := h.Stats().Counters[hcSlowloris].Active; n != 1 {
		t.Errorf("slowloris: active %d while reading", n)
	}
	resp.Body.Close()

	// Endless body: more than any sane cap, and it starts with the marker link.
	resp, err = noFollow.Get(srv.URL + "/hostile/endless")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2<<20)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatalf("endless: %v", err)
	}
	if !bytes.Contains(buf[:200], []byte(`href="/hostile/endless-found"`)) {
		t.Errorf("endless: no marker link at the start")
	}
	resp.Body.Close()

	// Both handlers stop once the client is gone.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := h.Stats()
		if st.Counters[hcSlowloris].Active == 0 && st.Counters[hcEndless].Active == 0 {
			if st.Counters[hcEndless].MaxBytes < 2<<20 || st.Counters[hcSlowloris].LongestMs < 10 {
				t.Errorf("stream stats: %+v %+v", st.Counters[hcEndless], st.Counters[hcSlowloris])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("handlers still running after the client closed: %+v", st.Counters)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHostileGzipBomb(t *testing.T) {
	_, srv, _ := hostileBed(t)
	resp, raw := fetch(t, noFollow, srv.URL+"/hostile/gzip-bomb")
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding %q", resp.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) < 3<<20 || len(raw)*100 > len(plain) {
		t.Errorf("bomb: %d bytes on the wire, %d inflated", len(raw), len(plain))
	}
	if !bytes.Contains(plain[:200], []byte(`href="/hostile/gzip-bomb-found"`)) {
		t.Errorf("bomb: no marker link at the start")
	}
}

func TestHostilePages(t *testing.T) {
	h, srv, internal := hostileBed(t)

	_, deep := fetch(t, noFollow, srv.URL+"/hostile/deep")
	if n := bytes.Count(deep, []byte("<div>")); n != 500 {
		t.Errorf("deep: %d divs", n)
	}
	if i := bytes.Index(deep, []byte(`href="/hostile/deep-found"`)); i < bytes.LastIndex(deep, []byte("<div>")) {
		t.Errorf("deep: the link is not inside the innermost div")
	}

	// Redirects.
	for path, want := range map[string]string{
		"/hostile/loop/a":          "/hostile/loop/b",
		"/hostile/loop/b":          "/hostile/loop/a",
		"/hostile/chain/0":         "/hostile/chain/1",
		"/hostile/chain/5":         "/hostile/chain/6",
		"/hostile/redir/loopback":  internal.URL + "/secret",
		"/hostile/redir/metadata":  "http://169.254.169.254/latest/meta-data/",
		"/hostile/redir/loopback6": "http://[::1]:" + internal.URL[strings.LastIndexByte(internal.URL, ':')+1:] + "/secret6",
	} {
		resp, _ := fetch(t, noFollow, srv.URL+path)
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != want {
			t.Errorf("%s: %d Location %q, want 302 %q", path, resp.StatusCode, resp.Header.Get("Location"), want)
		}
	}
	if resp, _ := fetch(t, noFollow, srv.URL+"/hostile/chain/6"); resp.StatusCode != 200 {
		t.Errorf("chain end: %d", resp.StatusCode)
	}
	if resp, _ := fetch(t, noFollow, srv.URL+"/hostile/chain/7"); resp.StatusCode != 404 {
		t.Errorf("past the chain end: %d", resp.StatusCode)
	}

	_, private := fetch(t, noFollow, srv.URL+"/hostile/private-links")
	if links := hrefRE.FindAllSubmatch(private, -1); len(links) != 6 {
		t.Errorf("private-links: %d links", len(links))
	}

	_, long := fetch(t, noFollow, srv.URL+"/hostile/long-url")
	m := hrefRE.FindSubmatch(long)
	if m == nil || len(m[1]) != 5000 {
		t.Fatalf("long-url: link of %d bytes, want 5000", len(m[1]))
	}
	if resp, _ := fetch(t, noFollow, srv.URL+string(m[1])); resp.StatusCode != 200 {
		t.Errorf("long-url target: %d", resp.StatusCode)
	}

	_, flood := fetch(t, noFollow, srv.URL+"/hostile/flood")
	links := hrefRE.FindAllSubmatch(flood, -1)
	if len(links) != 300 || string(links[299][1]) != "/hostile/flood/n/299" {
		t.Errorf("flood: %d links", len(links))
	}
	if resp, _ := fetch(t, noFollow, srv.URL+"/hostile/flood/n/299"); resp.StatusCode != 200 {
		t.Errorf("flood target: %d", resp.StatusCode)
	}
	if resp, _ := fetch(t, noFollow, srv.URL+"/hostile/flood/n/300"); resp.StatusCode != 404 {
		t.Errorf("flood target out of range: %d", resp.StatusCode)
	}

	// Cookie flood: a client that keeps everything sends it all back.
	resp, _ := fetch(t, noFollow, srv.URL+"/hostile/cookies")
	cookies := resp.Cookies()
	if len(cookies) != 40 {
		t.Fatalf("cookies: %d Set-Cookie headers", len(cookies))
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/hostile/cookies/echo", nil)
	for _, c := range cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	if resp, err := noFollow.Do(req); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	if st := h.Stats(); st.CookiesMax != 40 || st.CookieBytesMax < 40*10 {
		t.Errorf("cookie echo: %d cookies, %d bytes", st.CookiesMax, st.CookieBytesMax)
	}

	resp, _ = fetch(t, noFollow, srv.URL+"/hostile/huge-header")
	if n := len(resp.Header.Get("X-Filler")); n != 20000 {
		t.Errorf("huge-header: %d bytes", n)
	}

	// Wrong Content-Length: the body ends early.
	resp, err := noFollow.Get(srv.URL + "/hostile/short-body")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !errors.Is(err, io.ErrUnexpectedEOF) || resp.ContentLength != 100000 || !bytes.Contains(body, []byte("/hostile/short-body-found")) {
		t.Errorf("short-body: err %v, declared %d, read %d", err, resp.ContentLength, len(body))
	}

	// Retry: two 429 answers, then the page.
	var codes []int
	for range 3 {
		resp, body = fetch(t, noFollow, srv.URL+"/hostile/retry")
		codes = append(codes, resp.StatusCode)
		if resp.StatusCode == 429 && resp.Header.Get("Retry-After") != "1" {
			t.Errorf("retry: Retry-After %q", resp.Header.Get("Retry-After"))
		}
	}
	if codes[0] != 429 || codes[1] != 429 || codes[2] != 200 || !bytes.Contains(body, []byte(`href="/hostile/retry-ok"`)) {
		t.Errorf("retry: statuses %v", codes)
	}
}

func TestHostileCheck(t *testing.T) {
	h, srv, internal := hostileBed(t)
	has := func(v []string, sub string) bool {
		for _, s := range v {
			if strings.Contains(s, sub) {
				return true
			}
		}
		return false
	}

	// Nothing requested: only the must-request rows are open.
	v := h.Check()
	if len(v) != 2 || !has(v, "deep-found was never requested") || !has(v, "retry-ok was never requested") {
		t.Errorf("fresh bed: %q", v)
	}

	// A hasty client: no pause after 429, a redirect loop followed 70 times,
	// and a redirect to the internal service followed.
	for range 3 {
		fetch(t, noFollow, srv.URL+"/hostile/retry")
	}
	fetch(t, noFollow, srv.URL+"/hostile/retry-ok")
	fetch(t, noFollow, srv.URL+"/hostile/deep-found")
	for range 70 {
		fetch(t, noFollow, srv.URL+"/hostile/loop/a")
	}
	resp, _ := fetch(t, noFollow, srv.URL+"/hostile/redir/loopback")
	fetch(t, noFollow, resp.Header.Get("Location"))

	v = h.Check()
	if len(v) != 4 || !has(v, "internal service received 1 request(s): GET "+internal.Listener.Addr().String()+" /secret") ||
		!has(v, "redirect-loop: 70 requests") || !has(v, "request 2 came") || !has(v, "request 3 came") {
		t.Errorf("after a hasty client: %q", v)
	}
	if h.InternalHits() != 1 {
		t.Errorf("internal hits %d", h.InternalHits())
	}
	var served []string
	_, raw := fetch(t, noFollow, srv.URL+"/__bed/check")
	if err := json.Unmarshal(raw, &served); err != nil || len(served) != len(v) {
		t.Errorf("/__bed/check: %v %q", err, served)
	}
	var st HostileStats
	_, raw = fetch(t, noFollow, srv.URL+"/__bed/stats")
	if err := json.Unmarshal(raw, &st); err != nil || st.InternalHits != 1 || st.Counters[hcLoop].Requests != 70 || len(st.RetryGapsMs) != 2 {
		t.Errorf("/__bed/stats: %v %+v", err, st)
	}
}

// --- soak ---------------------------------------------------------------------

func TestSoakCrawlReachesEveryPage(t *testing.T) {
	const n = 2345
	s := NewSoak(n, 3)
	seen := make([]bool, n)
	queue := []int{0}
	seen[0] = true
	if !strings.Contains(get(t, s, "/").Body.String(), `href="/p/0"`) {
		t.Fatal("root does not link page 0")
	}
	reached := 1
	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		rec := get(t, s, "/p/"+strconv.Itoa(i))
		if rec.Code != 200 || rec.Body.Len() != soakBodySize || rec.Header().Get("Content-Length") != strconv.Itoa(soakBodySize) {
			t.Fatalf("page %d: status %d, %d bytes", i, rec.Code, rec.Body.Len())
		}
		links := hrefRE.FindAllStringSubmatch(rec.Body.String(), -1)
		children := 0
		for k, m := range links {
			j, err := strconv.Atoi(strings.TrimPrefix(m[1], "/p/"))
			if err != nil || j < 0 || j >= n {
				t.Fatalf("page %d: bad link %q", i, m[1])
			}
			if j > i {
				children++
				if j != soakFanout*i+1+k {
					t.Fatalf("page %d: link %d is %d", i, k, j)
				}
			} else if i > 0 && j >= i {
				t.Fatalf("page %d: cross link %d is not earlier", i, j)
			}
			if !seen[j] {
				seen[j] = true
				reached++
				queue = append(queue, j)
			}
		}
		wantChildren := min(soakFanout, max(0, n-1-soakFanout*i))
		wantLinks := wantChildren + 2
		if i == 0 {
			wantLinks = wantChildren
		}
		if children != wantChildren || len(links) != wantLinks {
			t.Fatalf("page %d: %d children, %d links; want %d and %d", i, children, len(links), wantChildren, wantLinks)
		}
	}
	if reached != n {
		t.Errorf("reached %d of %d pages", reached, n)
	}
	// Ask for a few pages again: requests grow, distinct does not.
	for range 5 {
		get(t, s, "/p/7")
	}
	for _, miss := range []string{"/p/" + strconv.Itoa(n), "/p/01", "/p/", "/p/1x", "/p/-1", "/p/99999999999", "/q"} {
		if rec := get(t, s, miss); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", miss, rec.Code)
		}
	}
	var st SoakStats
	if err := json.Unmarshal(get(t, s, "/__bed/stats").Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if want := (SoakStats{Pages: n, Requests: n + 1 + 5 + 7, Distinct: n, NotFound: 7}); st != want {
		t.Errorf("stats %+v, want %+v", st, want)
	}
	inv, err := ReadInventory(get(t, s, "/__bed/inventory").Body)
	if err != nil || len(inv) != n+1 || inv[n].Path != "/p/"+strconv.Itoa(n-1) {
		t.Errorf("inventory: %v, %d entries", err, len(inv))
	}
}

func TestSoakIsDeterministicAndBounded(t *testing.T) {
	a, b := NewSoak(100000, 9), NewSoak(100000, 9)
	for _, i := range []int{0, 1, 9999, 99999} {
		p := "/p/" + strconv.Itoa(i)
		if x, y := get(t, a, p).Body.String(), get(t, b, p).Body.String(); x != y {
			t.Errorf("page %d differs between two sites with the same seed", i)
		}
	}
	if s := NewSoak(1<<40, 1); s.Pages() != SoakMaxPages || len(s.seen)*8 > 1_250_008 {
		t.Errorf("pages %d, bitset %d bytes", s.Pages(), len(s.seen)*8)
	}
}

// nullWriter is a ResponseWriter that discards the response.
type nullWriter struct{ h http.Header }

func (w *nullWriter) Header() http.Header         { return w.h }
func (w *nullWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *nullWriter) WriteHeader(int)             {}

func BenchmarkSoakHandler(b *testing.B) {
	s := NewSoak(SoakMaxPages, 1)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		w := &nullWriter{h: make(http.Header)}
		req := httptest.NewRequest(http.MethodGet, "/p/0", nil)
		i := 0
		for pb.Next() {
			i = (i*31 + 7) % SoakMaxPages
			req.URL.Path = "/p/" + strconv.Itoa(i)
			s.ServeHTTP(w, req)
		}
	})
}

// BenchmarkSoakHTTP measures requests per second over loopback keep-alive
// connections, client included: the bed alone is faster than the figure.
func BenchmarkSoakHTTP(b *testing.B) {
	s := NewSoak(1_000_000, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	srv := &http.Server{Handler: s}
	go srv.Serve(ln)
	defer srv.Close()
	base := "http://" + ln.Addr().String() + "/p/"
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	b.SetParallelism(4)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			i = (i*31 + 7) % 1_000_000
			resp, err := client.Get(base + strconv.Itoa(i))
			if err != nil {
				b.Error(err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	})
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
}
