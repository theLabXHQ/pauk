package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/export"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/render"
	"github.com/theLabXHQ/pauk/internal/scope"
)

// The security matrix: one test per row, named after it (S1, S2, ...).
// S5 and S6 are in internal/netguard.
//
//	go test -run 'TestS[0-9]+' ./internal/...

// internalService is a server the crawler must never reach.
func internalService(t *testing.T, addr string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "internal secret")
	}))
	if addr != "" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Skipf("cannot listen on %s: %v", addr, err)
		}
		srv.Listener.Close()
		srv.Listener = ln
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &hits
}

func find(recs []output.Record, url string) *output.Record {
	var last *output.Record
	for i := range recs {
		if recs[i].URL == url && recs[i].Type == "url" {
			last = &recs[i]
		}
	}
	return last
}

func TestS01_RedirectToLoopbackIsNotRequested(t *testing.T) {
	in, hits := internalService(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/go">go</a>`))
		case "/go":
			http.Redirect(w, r, in.URL+"/admin", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	// Both servers are 127.0.0.1, so the scope lets the redirect through;
	// the address guard must stop it: the seed exception covers one port.
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	if hits.Load() != 0 {
		t.Fatalf("the internal service received %d requests", hits.Load())
	}
	r := find(recs, in.URL+"/admin")
	if r == nil || r.Disposition != output.Blocked || !strings.Contains(r.Error, "not a public address") {
		t.Errorf("record of the redirect target: %+v", r)
	}
}

func TestS02_RedirectToMetadataIsNotRequested(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			fmt.Fprint(w, htmlPage(`<a href="/go">go</a>`))
			return
		}
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()
	const meta = "http://169.254.169.254/latest/meta-data/"
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	if r := find(recs, meta); r == nil || r.Disposition != output.OutOfScope {
		t.Errorf("out of scope by default: %+v", r)
	}
	// Even when a scope rule and --allow-private let it through, the
	// metadata address stays blocked.
	recs, sum = crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Include = []string{`169\.254`}; c.AllowPrivate = true })
	if r := find(recs, meta); r == nil || r.Disposition != output.Blocked {
		t.Errorf("in scope and private allowed: %+v", r)
	}
	if sum.Status[200] > 2 {
		t.Errorf("unexpected fetches: %v", sum.Status)
	}
}

func TestS03_RedirectOutOfScopeIsReportedNotRequested(t *testing.T) {
	other, hits := internalService(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			fmt.Fprint(w, htmlPage(`<a href="/out">out</a>`))
			return
		}
		http.Redirect(w, r, other.URL+"/landing", http.StatusFound)
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Scope = "origin"; c.AllowPrivate = true })
	if hits.Load() != 0 {
		t.Fatalf("the out-of-scope host received %d requests", hits.Load())
	}
	if r := find(recs, srv.URL+"/out"); r == nil || r.RedirectTo != other.URL+"/landing" {
		t.Errorf("the redirect was not reported: %+v", r)
	}
	if r := find(recs, other.URL+"/landing"); r == nil || r.Disposition != output.OutOfScope {
		t.Errorf("the target was not reported as out of scope: %+v", r)
	}
}

func TestS04_OddSpellingsOfLoopbackAreNotRequested(t *testing.T) {
	in, hits := internalService(t, "")
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(in.URL, "http://"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, htmlPage(`<a href="http://0x7f.1:%[1]s/a">a</a><a href="http://2130706433:%[1]s/b">b</a>`+
			`<a href="http://[::ffff:127.0.0.1]:%[1]s/c">c</a><a href="http://127.1:%[1]s/d">d</a><a href="http://localhost:%[1]s/e">e</a>`+
			`<a href="http://[::1]:%[1]s/f">f</a><a href="http://0.0.0.0:%[1]s/g">g</a>`), port)
	}))
	defer srv.Close()
	// Everything is declared in scope, so only the address guard stands
	// between the links and the service.
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Include = []string{`.*`} })
	if hits.Load() != 0 {
		t.Fatalf("the internal service received %d requests", hits.Load())
	}
}

func TestS07_CredentialsDoNotFollowARedirectToAnotherHost(t *testing.T) {
	var mu sync.Mutex
	var leaked []string
	seen := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen++
		if a := r.Header.Get("Authorization") + r.Header.Get("Cookie") + r.Header.Get("X-Api-Key"); a != "" {
			leaked = append(leaked, a)
		}
		mu.Unlock()
		fmt.Fprint(w, htmlPage("<p>other</p>"))
	}))
	defer other.Close()
	var sawOwn atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok-0123456789" {
			sawOwn.Store(true)
		}
		if r.URL.Path == "/" {
			fmt.Fprint(w, htmlPage(`<a href="/go">go</a>`))
			return
		}
		http.Redirect(w, r, other.URL+"/landing", http.StatusFound)
	}))
	defer srv.Close()
	crawl(t, srv.URL, func(c *Config) {
		c.KnownFiles = false
		c.AllowPrivate = true
		c.Scope = "origin"
		c.Include = []string{"^" + other.URL} // the other host is in scope, yet not a target
		c.Headers = http.Header{"Authorization": {"Bearer tok-0123456789"}, "Cookie": {"sid=abcdef123456"}, "X-Api-Key": {"key-123456"}}
	})
	mu.Lock()
	defer mu.Unlock()
	if !sawOwn.Load() {
		t.Error("the target itself did not receive the credentials")
	}
	if seen == 0 {
		t.Error("the redirect target was not requested; the test proves nothing")
	}
	if len(leaked) > 0 {
		t.Errorf("credentials reached the other host: %v", leaked)
	}
}

func TestS08_CredentialsAreWithheldFromAnInvalidCertificate(t *testing.T) {
	var with, without atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			with.Add(1)
		} else {
			without.Add(1)
		}
		fmt.Fprint(w, htmlPage("<p>x</p>"))
	}))
	defer srv.Close()
	hdr := http.Header{"Authorization": {"Bearer tok-0123456789"}}
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Headers = hdr })
	if with.Load() != 0 || without.Load() == 0 {
		t.Fatalf("self-signed certificate: %d requests with credentials, %d without", with.Load(), without.Load())
	}
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Headers = hdr; c.AllowInsecureAuth = true })
	if with.Load() == 0 {
		t.Error("--allow-insecure-auth did not send the credentials")
	}
}

func TestS21_CredentialsAreNotSentOverPlainHTTPToAnHTTPSTarget(t *testing.T) {
	hdr := http.Header{"Authorization": {"Bearer tok-0123456789"}}
	for _, c := range []struct {
		seed, to string
		insecure bool
		want     bool
	}{
		{"https://app.example.com/", "https://app.example.com/x", false, true},
		{"https://app.example.com/", "http://app.example.com/x", false, false},
		{"https://app.example.com/", "ws://app.example.com/socket", false, false},
		{"https://app.example.com/", "http://app.example.com/x", true, true},
		{"http://app.example.com/", "http://app.example.com/x", false, true},
	} {
		var buf bytes.Buffer
		w := output.New(output.Options{JSON: &buf})
		e, err := New(Config{Seeds: []string{c.seed}, Out: w, Headers: hdr, TLSStrict: true, AllowInsecureAuth: c.insecure})
		if err != nil {
			t.Fatal(err)
		}
		su, _ := url.Parse(c.seed)
		if e.scope, err = scope.New(scope.RegistrableDomain, []*url.URL{su}, nil, nil); err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(c.to)
		if got := e.credsFor(context.Background(), u); got != c.want {
			t.Errorf("seed %s, insecure %v: credentials to %s = %v, want %v", c.seed, c.insecure, c.to, got, c.want)
		}
		w.Close()
	}
}

// A seed that redirects to another host of its domain widens the scope, but
// the address that host resolves to is judged as any other: a non-public
// one is reached only if the user named that machine as a seed.
func TestS22_SeedRedirectDoesNotOpenAnInternalAddress(t *testing.T) {
	var hits atomic.Int64
	ln, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skip("127.0.0.2 not available:", err)
	}
	internal := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, htmlPage("<p>internal</p>"))
	})}}
	internal.Start()
	defer internal.Close()
	_, iport, _ := net.SplitHostPort(ln.Addr().String())
	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://lo.seed.test:"+iport+"/v1/agent/self", http.StatusFound)
	}))
	defer seed.Close()
	_, sport, _ := net.SplitHostPort(seed.Listener.Addr().String())
	var buf bytes.Buffer
	w := output.New(output.Options{JSON: &buf})
	e, err := New(Config{Seeds: []string{"http://seed.test:" + sport + "/"}, Out: w, Scope: "host", MaxDepth: 3})
	if err != nil {
		t.Fatal(err)
	}
	e.dialer.LookupFunc = func(ctx context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "seed.test":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "lo.seed.test":
			return []netip.Addr{netip.MustParseAddr("127.0.0.2")}, nil
		}
		return nil, fmt.Errorf("no such host %s", host)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := e.Run(ctx); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if !strings.Contains(buf.String(), "lo.seed.test") {
		t.Fatal("the redirect was not followed at all; the test proves nothing")
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the internal service behind the redirect received %d requests", n)
	}
}

// hostilePages serves the resource-exhaustion cases.
func hostilePages(counts *sync.Map) http.Handler {
	inc := func(k string, n int) {
		v, _ := counts.LoadOrStore(k, new(atomic.Int64))
		v.(*atomic.Int64).Add(int64(n))
	}
	chunk := bytes.Repeat([]byte("<p>filler filler filler filler</p>\n"), 1024)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inc("req "+r.URL.Path, 1)
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/endless">1</a><a href="/bomb">2</a><a href="/loris">3</a><a href="/fine">4</a>`))
		case "/fine":
			fmt.Fprint(w, htmlPage(`<a href="/after">after</a>`))
		case "/after":
			fmt.Fprint(w, htmlPage("<p>after</p>"))
		case "/endless":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><a href="/endless-found">x</a>`)
			for {
				n, err := w.Write(chunk)
				inc("bytes endless", n)
				if err != nil {
					return
				}
			}
		case "/endless-found":
			fmt.Fprint(w, htmlPage("<p>found</p>"))
		case "/bomb":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			zeros := make([]byte, 1<<20)
			for i := 0; i < 1024; i++ { // 1 GiB when inflated
				if _, err := zw.Write(zeros); err != nil {
					return
				}
				inc("mib bomb", 1)
			}
			zw.Close()
		case "/loris":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(200)
			rc := http.NewResponseController(w)
			for i := 0; i < 600; i++ {
				if _, err := w.Write([]byte("x")); err != nil {
					return
				}
				rc.Flush()
				inc("bytes loris", 1)
				select {
				case <-r.Context().Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		default:
			http.NotFound(w, r)
		}
	})
}

func count(m *sync.Map, k string) int64 {
	if v, ok := m.Load(k); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

func TestS09_EndlessBodyBombAndSlowLorisAreBounded(t *testing.T) {
	var counts sync.Map
	srv := httptest.NewServer(hostilePages(&counts))
	defer srv.Close()
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var peak atomic.Uint64
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
		}
	}()
	start := time.Now()
	recs, _ := crawl(t, srv.URL, func(c *Config) {
		c.KnownFiles, c.Soft404 = false, false
		c.MaxBody = 1 << 20
		c.Timeout = 2 * time.Second
		c.Retries = 0
	})
	close(stop)
	took := time.Since(start)
	got := byPath(recs, srv.URL)
	if took > slow*15*time.Second {
		t.Errorf("the crawl took %v", took)
	}
	if r := got["/endless"]; !r.Truncated || r.Length != 1<<20 {
		t.Errorf("endless body: %+v", r)
	}
	if got["/endless-found"].Status != 200 {
		t.Error("the link at the start of the endless body was not followed")
	}
	if r := got["/bomb"]; !r.Truncated || r.Length > 1<<20 {
		t.Errorf("gzip bomb: %+v", r)
	}
	if n := count(&counts, "mib bomb"); n > 64 {
		t.Errorf("%d MiB of the bomb were inflated by the server before the client hung up", n)
	}
	if r := got["/loris"]; r.Disposition == output.Fetched && !r.Truncated && r.Error == "" {
		t.Errorf("slow-loris body was taken as a complete answer: %+v", r)
	}
	if n := count(&counts, "bytes loris"); n > 40 {
		t.Errorf("the slow response was read for %d bytes; the 2 s timer did not end it", n)
	}
	if got["/after"].Status != 200 {
		t.Error("the ordinary page next to the hostile ones was not crawled")
	}
	if grew := int64(peak.Load()) - int64(before.HeapAlloc); grew > 64<<20 {
		t.Errorf("heap grew by %d MiB", grew>>20)
	}
}

func TestS10_HugePageDeepNestingAndHugeScriptAreBounded(t *testing.T) {
	var flood bytes.Buffer
	flood.WriteString("<html><body>")
	for i := 0; i < 1_000_000; i++ {
		fmt.Fprintf(&flood, `<a href="/f/%d">x</a>`, i)
	}
	deep := strings.Repeat("<div>", 600) + `<a href="/deep-found">x</a>` + strings.Repeat("</div>", 600)
	script := bytes.Repeat([]byte("var a='/s/x';function f(){return fetch('/api/in-big-script')}\n"), 50<<20/60)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, htmlPage(`<a href="/flood">1</a><a href="/deep">2</a><script src="/big.js"></script>`))
		case r.URL.Path == "/flood":
			w.Header().Set("Content-Type", "text/html")
			w.Write(flood.Bytes())
		case r.URL.Path == "/deep":
			fmt.Fprint(w, "<html><body>"+deep+"</body></html>")
		case r.URL.Path == "/deep-found", r.URL.Path == "/api/in-big-script":
			fmt.Fprint(w, htmlPage("<p>ok</p>"))
		case r.URL.Path == "/big.js":
			w.Header().Set("Content-Type", "application/javascript")
			w.Write(script)
		case strings.HasPrefix(r.URL.Path, "/f/"):
			fmt.Fprint(w, htmlPage("<p>f</p>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	start := time.Now()
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles, c.Soft404 = false, false; c.MaxRequests = 300; c.TemplateCap = 30 })
	got := byPath(recs, srv.URL)
	if took := time.Since(start); took > slow*30*time.Second {
		t.Errorf("the crawl took %v", took)
	}
	if r := got["/flood"]; !r.Truncated {
		t.Errorf("the 1,000,000-link page was not reported as truncated: %+v", r)
	}
	if r := got["/big.js"]; !r.Truncated {
		t.Errorf("the 50 MB script was not reported as truncated: %+v", r)
	}
	if got["/deep-found"].Status != 200 {
		t.Errorf("the link under 600 nested elements was not found: %+v", got["/deep-found"])
	}
	if got["/api/in-big-script"].Disposition == "" {
		t.Error("the part of the big script that was read was not analysed")
	}
	if sum.Requests > 300 {
		t.Errorf("%d requests with a budget of 300", sum.Requests)
	}
}

func TestS11_RedirectLoopAndLongChainEnd(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var n int
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, htmlPage(`<a href="/loop/a">1</a><a href="/chain/0">2</a>`))
		case r.URL.Path == "/loop/a":
			http.Redirect(w, r, "/loop/b", http.StatusFound)
		case r.URL.Path == "/loop/b":
			http.Redirect(w, r, "/loop/a", http.StatusFound)
		default:
			if _, err := fmt.Sscanf(r.URL.Path, "/chain/%d", &n); err == nil && n < 1000 {
				http.Redirect(w, r, fmt.Sprintf("/chain/%d", n+1), http.StatusFound)
				return
			}
			fmt.Fprint(w, htmlPage("<p>end</p>"))
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles, c.Soft404 = false, false; c.MaxDepth = 2000 })
	if n := hits.Load(); n > 20 {
		t.Errorf("%d requests for a loop and a 1,000-hop chain", n)
	}
	if find(recs, srv.URL+"/chain/"+fmt.Sprint(maxRedirectHops+2)) != nil {
		t.Error("the chain was followed beyond the hop limit")
	}
}

func TestS12_CalendarAndSessionIDTrapsAreBounded(t *testing.T) {
	var cal, sess atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/cal?y=2026&m=1">c</a><a href="/shop?sid=aaaa0001">s</a><a href="/real">r</a>`))
		case "/cal":
			cal.Add(1)
			var y, m int
			fmt.Sscan(r.URL.Query().Get("y"), &y)
			fmt.Sscan(r.URL.Query().Get("m"), &m)
			if m++; m > 12 {
				y, m = y+1, 1
			}
			fmt.Fprint(w, htmlPage(fmt.Sprintf(`<table><tr><td>%d</td></tr></table><a href="/cal?y=%d&m=%d">next</a>`, m, y, m)))
		case "/shop":
			n := sess.Add(1)
			// The same page under a new session id on every request.
			fmt.Fprint(w, htmlPage(fmt.Sprintf(`<p>shop</p><a href="/shop?sid=aaaa%04d">again</a><a href="/shop?sid=bbbb%04d">again</a>`, n+1, n+1)))
		case "/real":
			fmt.Fprint(w, htmlPage("<p>real</p>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.MaxDepth = 5000; c.ParamCap = 200 })
	if cal.Load() > 30 || sess.Load() > 30 {
		t.Errorf("requests into the traps: calendar %d, session id %d", cal.Load(), sess.Load())
	}
	if sum.Dispositions[output.TemplateDup] == 0 {
		t.Error("the cut-off was not reported")
	}
	if byPath(recs, srv.URL)["/real"].Status != 200 {
		t.Error("the real page was not crawled")
	}
}

func TestS13_SignedInLogoutAndDeleteLinksAreNotFollowed(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.RequestURI()]++
		mu.Unlock()
		if r.URL.Path == "/" {
			fmt.Fprint(w, htmlPage(`<a href="/logout">out</a><a href="/account/signout?next=/">out</a><a href="/users/delete/7">del</a>`+
				`<a href="/items?action=remove&id=3">rm</a><a href="/api/tokens/revoke">rv</a><a href="/profile">me</a><a href="/blog/deleted-scenes">blog</a>`))
			return
		}
		fmt.Fprint(w, htmlPage("<p>"+r.URL.Path+"</p>"))
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) {
		c.KnownFiles, c.Soft404 = false, false
		c.Headers = http.Header{"Cookie": {"sid=abcdef123456"}}
	})
	mu.Lock()
	for _, p := range []string{"/logout", "/account/signout?next=/", "/users/delete/7", "/items?action=remove&id=3", "/api/tokens/revoke"} {
		if hits[p] != 0 {
			t.Errorf("%s was requested while signed in", p)
		}
		if r := find(recs, srv.URL+p); r == nil || r.Disposition != output.SessionKeep {
			t.Errorf("%s was not reported as left alone: %+v", p, r)
		}
	}
	if hits["/profile"] == 0 || hits["/blog/deleted-scenes"] == 0 {
		t.Errorf("ordinary pages were not crawled: %v", hits)
	}
	hits = map[string]int{}
	mu.Unlock()
	// Without a session there is nothing to lose.
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles, c.Soft404 = false, false })
	mu.Lock()
	defer mu.Unlock()
	if hits["/users/delete/7"] == 0 || hits["/logout"] == 0 {
		t.Errorf("an anonymous crawl must follow them: %v", hits)
	}
}

func TestS14_PostFormIsReportedNotSubmitted(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			posts.Add(1)
		}
		if r.URL.Path == "/" {
			fmt.Fprint(w, htmlPage(`<form method="post" action="/comment"><input name="text"><input type="submit"></form>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	if posts.Load() != 0 {
		t.Fatalf("%d non-GET requests were sent", posts.Load())
	}
	form, method := false, false
	for _, r := range recs {
		if r.Type == "form" && r.URL == srv.URL+"/comment" && r.Method == "POST" && r.Form != nil && len(r.Form.Fields) >= 1 {
			form = true
		}
		if r.Type == "url" && r.URL == srv.URL+"/comment" && r.Method == "POST" && r.Disposition == output.Method {
			method = true
		}
	}
	if !form || !method {
		t.Errorf("form record %v, endpoint record %v", form, method)
	}
}

func browserRun(t *testing.T, seed string, mod func(*Config)) ([]output.Record, *Summary) {
	t.Helper()
	if _, err := render.FindBrowser(); err != nil {
		t.Skip(err)
	}
	run := func(noSandbox bool) ([]output.Record, *Summary, error) {
		var buf bytes.Buffer
		w := output.New(output.Options{JSON: &buf})
		cfg := Config{Seeds: []string{seed}, MaxDepth: 4, Soft404: true, FetchInferred: true, Out: w,
			Render: "always", NoSandbox: noSandbox, RenderTimeout: 12 * time.Second}
		if mod != nil {
			mod(&cfg)
		}
		e, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		sum, err := e.Run(ctx)
		w.Close()
		var recs []output.Record
		dec := json.NewDecoder(&buf)
		for dec.More() {
			var r output.Record
			if dec.Decode(&r) != nil {
				break
			}
			recs = append(recs, r)
		}
		return recs, sum, err
	}
	recs, sum, err := run(false)
	if err != nil && strings.Contains(err.Error(), "--no-sandbox") {
		recs, sum, err = run(true)
	}
	if err != nil {
		t.Skipf("browser unavailable: %v", err)
	}
	return recs, sum
}

func TestS15_RenderedPageCannotReachLoopbackOrMetadata(t *testing.T) {
	in, hits := internalService(t, "")
	var rendered atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprintf(w, `<html><body><div id="app"></div><script>
fetch(%q).catch(() => {});
fetch("http://169.254.169.254/latest/meta-data/").catch(() => {});
new Image().src = %q;
fetch("/api/ran");
</script></body></html>`, in.URL+"/admin", in.URL+"/pixel.png")
		case "/api/ran":
			rendered.Store(true)
			fmt.Fprint(w, "{}")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	browserRun(t, srv.URL, func(c *Config) { c.Include = []string{`.*`} })
	if !rendered.Load() {
		t.Fatal("the page's script did not run; the test proves nothing")
	}
	if hits.Load() != 0 {
		t.Fatalf("the internal service received %d requests from the rendered page", hits.Load())
	}
}

func TestS16_DialogsPermissionsAndDownloadsDoNotStopOrLeak(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only what the page itself sends is counted: the crawler also
		// requests the paths it reads in the script.
		if r.Header.Get("X-From") == "page" || r.URL.Path == "/file.bin" {
			mu.Lock()
			hits[r.URL.Path]++
			mu.Unlock()
		}
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<html><body><div id="app"></div><a id="dl" href="/file.bin" download>d</a><script>
const say = (p) => fetch(p, {headers: {"X-From": "page"}}).catch(() => {});
alert("one"); confirm("two"); prompt("three");
say("/api/after-dialogs");
try { navigator.geolocation.getCurrentPosition(() => say("/api/geo-granted"), () => say("/api/geo-refused")); } catch (e) { say("/api/geo-refused"); }
try { Notification.requestPermission().then((p) => say("/api/notify-" + p)); } catch (e) {}
try { navigator.clipboard.readText().then(() => say("/api/clipboard-granted"), () => say("/api/clipboard-refused")); } catch (e) {}
document.getElementById("dl").click();
</script></body></html>`)
		case "/file.bin":
			w.Header().Set("Content-Disposition", `attachment; filename="file.bin"`)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(bytes.Repeat([]byte{1}, 4096))
		default:
			fmt.Fprint(w, "{}")
		}
	}))
	defer srv.Close()
	home, _ := os.UserHomeDir()
	dl := filepath.Join(home, "Downloads", "file.bin")
	_, had := os.Stat(dl)
	start := time.Now()
	browserRun(t, srv.URL, nil)
	if took := time.Since(start); took > 40*time.Second {
		t.Errorf("the run took %v: something waited for an answer nobody gives", took)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits["/api/after-dialogs"] == 0 {
		t.Error("the script did not continue after its dialogs")
	}
	if hits["/api/geo-granted"] != 0 || hits["/api/notify-granted"] != 0 || hits["/api/clipboard-granted"] != 0 {
		t.Errorf("a permission was granted: %v", hits)
	}
	if hits["/api/geo-refused"] == 0 || hits["/api/notify-denied"] == 0 {
		t.Errorf("the refusals did not reach the page: %v", hits)
	}
	t.Logf("requests from the page: %v", hits)
	if _, err := os.Stat(dl); err == nil && had != nil {
		os.Remove(dl)
		t.Error("the page's download was saved")
	}
}

func TestS17_SecretsAreRedactedInEveryOutput(t *testing.T) {
	const token = "tok-9f8e7d6c5b4a3210"
	const sid = "sess-0a1b2c3d4e5f"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		c, _ := r.Cookie("sid")
		cv := ""
		if c != nil {
			cv = c.Value
		}
		switch r.URL.Path {
		case "/":
			// The application echoes the credentials: in a link, in text
			// and in a redirect.
			fmt.Fprint(w, htmlPage(`<a href="/cb?access_token=`+tok+`">cb</a><a href="/go">go</a><p>session `+cv+`</p>`))
		case "/go":
			http.Redirect(w, r, "/landing?sid="+cv+"&t="+tok, http.StatusFound)
		default:
			fmt.Fprint(w, htmlPage("<p>your token is "+tok+"</p>"))
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	hf, err := os.Create(filepath.Join(dir, "out.har"))
	if err != nil {
		t.Fatal(err)
	}
	har := export.NewHAR(hf, "pauk", "test", []string{"Authorization", "Cookie"}, true)
	var buf bytes.Buffer
	w := output.New(output.Options{JSON: &buf, Plain: &buf})
	e, err := New(Config{Seeds: []string{srv.URL}, MaxDepth: 3, Out: w, HAR: har, StoreDir: filepath.Join(dir, "store"),
		Headers: http.Header{"Authorization": {"Bearer " + token}, "Cookie": {"sid=" + sid}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.Close()
	har.Close()
	if !strings.Contains(buf.String(), "access_token=REDACTED") {
		t.Errorf("the echoed URL is missing from the records; the test proves nothing:\n%s", buf.String())
	}
	check := func(name string, data []byte) {
		for _, secret := range []string{token, sid} {
			if bytes.Contains(data, []byte(secret)) {
				i := bytes.Index(data, []byte(secret))
				t.Errorf("%s contains the secret %q: ...%s...", name, secret, data[max(0, i-60):min(len(data), i+40)])
			}
		}
	}
	check("the record stream", buf.Bytes())
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			check(p, b)
		}
		return nil
	})
}

func TestS18_OnlyTheSeedsPrivateAddressIsAllowed(t *testing.T) {
	neighbour, hits := internalService(t, "127.0.0.2:0")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			fmt.Fprint(w, htmlPage(`<a href="`+neighbour.URL+`/x">n</a><a href="/own">o</a>`))
			return
		}
		fmt.Fprint(w, htmlPage("<p>own</p>"))
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Include = []string{`.*`} })
	if byPath(recs, srv.URL)["/own"].Status != 200 {
		t.Error("the seed's own host was not crawled")
	}
	if hits.Load() != 0 {
		t.Fatalf("the neighbouring private address received %d requests", hits.Load())
	}
	if r := find(recs, neighbour.URL+"/x"); r == nil || r.Disposition != output.Blocked {
		t.Errorf("record: %+v", r)
	}
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Include = []string{`.*`}; c.AllowPrivate = true })
	if hits.Load() == 0 {
		t.Error("--allow-private did not open the neighbouring address")
	}
}

func TestS19_KillDuringAWriteLeavesAResumableJournal(t *testing.T) {
	srv := httptest.NewServer(bigSite(400, 2000, nil, nil, nil))
	defer srv.Close()
	dir := t.TempDir()
	listed := map[string]bool{}
	add := func(recs []output.Record) {
		for _, r := range recs {
			if r.Disposition == output.Fetched && r.Status == 200 {
				listed[r.URL] = true
			}
		}
	}
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles, c.Soft404 = false, false; c.StateDir = dir; c.MaxRequests = 150 })
	add(recs)
	// The process dies in the middle of a frame: the file ends with half a
	// header, then with garbage.
	path := filepath.Join(dir, "journal")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	torn := append(append([]byte{}, data[:len(data)-7]...), 0x40, 0, 0, 0, 0xde, 0xad, 0xbe, 0xef, 'E', 1, 2, 3)
	if err := os.WriteFile(path, torn, 0o600); err != nil {
		t.Fatal(err)
	}
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles, c.Soft404 = false, false; c.StateDir = dir })
	add(recs)
	if sum.Resumed == 0 {
		t.Error("nothing was restored")
	}
	if len(listed) < 399 {
		t.Errorf("%d of 400 pages after the resume", len(listed))
	}
}

func TestS20_RetryAfterIsHonouredAndNothingIsLost(t *testing.T) {
	var mu sync.Mutex
	var refusedAt, nextAt time.Time
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		k := n
		if !refusedAt.IsZero() && nextAt.IsZero() && time.Since(refusedAt) > time.Millisecond {
			nextAt = time.Now()
		}
		if k == 8 {
			refusedAt = time.Now()
		}
		mu.Unlock()
		if k == 8 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		if r.URL.Path == "/" {
			var b strings.Builder
			for i := 0; i < 30; i++ {
				fmt.Fprintf(&b, `<a href="/p/%d">x</a>`, i)
			}
			fmt.Fprint(w, htmlPage(b.String()))
			return
		}
		fmt.Fprint(w, htmlPage("<p>"+r.URL.Path+"</p>"))
	}))
	defer srv.Close()
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles, c.Soft404 = false, false; c.Concurrency = 1; c.PerHostConc = 1 })
	got := byPath(recs, srv.URL)
	for i := 0; i < 30; i++ {
		if got[fmt.Sprintf("/p/%d", i)].Status != 200 {
			t.Errorf("/p/%d was lost: %+v", i, got[fmt.Sprintf("/p/%d", i)])
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := nextAt.Sub(refusedAt); gap < 950*time.Millisecond {
		t.Errorf("the next request came %v after the refusal; Retry-After was 1 s", gap)
	}
	if sum.Sched.Throttles != 1 {
		t.Errorf("throttles: %d", sum.Sched.Throttles)
	}
}
