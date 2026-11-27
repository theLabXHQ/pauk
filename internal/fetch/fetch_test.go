package fetch

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/netguard"
)

func client(t *testing.T, cfg Config) *Client {
	t.Helper()
	cfg.Dialer = &netguard.Dialer{Policy: &netguard.Policy{AllowPrivate: true}, Timeout: 5 * time.Second}
	c := New(cfg)
	t.Cleanup(c.Close)
	return c
}

func TestBodyCapRedirectsAndHeaders(t *testing.T) {
	var gotAuth, gotAuth2 string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			w.Header().Set("Content-Type", "Text/HTML; charset=utf-8")
			fmt.Fprint(w, strings.Repeat("x", 5000))
		case "/redir":
			http.Redirect(w, r, "/big", http.StatusFound)
		case "/auth":
			gotAuth = r.Header.Get("Authorization")
		case "/noauth":
			gotAuth2 = r.Header.Get("Authorization")
		}
	}))
	defer srv.Close()
	c := client(t, Config{MaxBody: 1000, Headers: http.Header{"Authorization": {"Bearer t"}}})
	get := func(path string, creds bool) *Response {
		u, _ := url.Parse(srv.URL + path)
		r, err := c.Do(context.Background(), "GET", u, map[bool]int{false: NoHeaders, true: AllHeaders}[creds])
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return r
	}
	if r := get("/big", false); len(r.Body) != 1000 || !r.Truncated || r.ContentType != "text/html" {
		t.Errorf("cap: len=%d truncated=%v ct=%q", len(r.Body), r.Truncated, r.ContentType)
	}
	if r := get("/redir", false); r.Status != 302 || r.Header.Get("Location") != "/big" {
		t.Errorf("redirect was followed: status=%d", r.Status)
	}
	get("/auth", true)
	get("/noauth", false)
	if gotAuth != "Bearer t" || gotAuth2 != "" {
		t.Errorf("credential header: with=%q without=%q", gotAuth, gotAuth2)
	}
}

func TestHTTP2AndCertificateRecording(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	c := client(t, Config{})
	r, err := c.Do(context.Background(), "GET", u, NoHeaders)
	if err != nil {
		t.Fatal(err)
	}
	if r.Proto != "HTTP/2.0" {
		t.Errorf("proto %s: HTTP/2 must stay enabled with the custom dialer", r.Proto)
	}
	if len(c.TLSProblems()) != 1 || c.TLSVerified(u.Hostname()) {
		t.Errorf("self-signed certificate not recorded: %v", c.TLSProblems())
	}

	strict := client(t, Config{TLSStrict: true})
	if _, err := strict.Do(context.Background(), "GET", u, NoHeaders); Classify(err) != ClassTLS {
		t.Errorf("strict mode accepted a self-signed certificate: %v", err)
	}
}

func TestClassifyAndRetryAfter(t *testing.T) {
	c := client(t, Config{Timeout: 300 * time.Millisecond})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer slow.Close()
	u, _ := url.Parse(slow.URL)
	if _, err := c.Do(context.Background(), "GET", u, NoHeaders); Classify(err) != ClassTimeout {
		t.Errorf("timeout classified as %q (%v)", Classify(err), err)
	}
	dead, _ := url.Parse("http://127.0.0.1:1/")
	if _, err := c.Do(context.Background(), "GET", dead, NoHeaders); Classify(err) != ClassConnect {
		t.Errorf("refused connection classified as %q (%v)", Classify(err), err)
	}
	guarded := New(Config{Dialer: &netguard.Dialer{Policy: &netguard.Policy{}}})
	if _, err := guarded.Do(context.Background(), "GET", u, NoHeaders); Classify(err) != ClassBlocked {
		t.Errorf("guarded loopback classified as %q (%v)", Classify(err), err)
	}

	h := http.Header{}
	h.Set("Retry-After", "7")
	if d := RetryAfter(h, time.Minute); d != 7*time.Second {
		t.Errorf("Retry-After seconds: %v", d)
	}
	h.Set("Retry-After", "3600")
	if d := RetryAfter(h, time.Minute); d != time.Minute {
		t.Errorf("Retry-After cap: %v", d)
	}
	h.Set("Retry-After", time.Now().Add(30*time.Second).UTC().Format(http.TimeFormat))
	if d := RetryAfter(h, time.Minute); d < 25*time.Second || d > 31*time.Second {
		t.Errorf("Retry-After date: %v", d)
	}
}

// A site cannot make the client carry an unbounded Cookie header.
func TestCookieJarIsBounded(t *testing.T) {
	var got atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/set" {
			for i := 0; i < 1000; i++ { // the standard library itself drops a response with more than 3,000
				http.SetCookie(w, &http.Cookie{Name: fmt.Sprintf("c%04d", i), Value: "0123456789abcdef", Path: "/"})
			}
			http.SetCookie(w, &http.Cookie{Name: "huge", Value: strings.Repeat("x", 8000), Path: "/"})
			return
		}
		got.Store(int64(len(r.Header.Get("Cookie"))))
		if c, err := r.Cookie("c0000"); err != nil || c.Value != "0123456789abcdef" {
			t.Errorf("the first cookie was not kept: %v", err)
		}
	}))
	defer srv.Close()
	c := New(Config{Dialer: &netguard.Dialer{Policy: &netguard.Policy{AllowPrivate: true}}, Timeout: 5 * time.Second, MaxBody: 1 << 20})
	u, _ := url.Parse(srv.URL + "/set")
	if _, err := c.Do(context.Background(), "GET", u, PlainHeaders); err != nil {
		t.Skipf("the server's own header limit refused the flood: %v", err)
	}
	u2, _ := url.Parse(srv.URL + "/echo")
	if _, err := c.Do(context.Background(), "GET", u2, PlainHeaders); err != nil {
		t.Fatal(err)
	}
	if n := got.Load(); n == 0 || n > 8<<10 {
		t.Errorf("Cookie header of %d bytes sent back", n)
	}
}

// Through a proxy the guard never dials the target, so the target is judged
// before the request: an address literal, and a host name by what it
// resolves to here.
func TestProxiedTargetsAreJudged(t *testing.T) {
	var hits atomic.Int64
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer px.Close()
	pu, _ := url.Parse(px.URL)
	pol := &netguard.Policy{}
	pp, _ := strconv.Atoi(pu.Port())
	pol.AllowAddr(netip.MustParseAddr("127.0.0.1"), uint16(pp))
	d := &netguard.Dialer{Policy: pol, LookupFunc: func(ctx context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "inside.test":
			return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
		case "outside.test":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}}
	c := New(Config{Dialer: d, Proxy: pu, Timeout: 5 * time.Second})
	for _, tc := range []struct {
		target string
		ok     bool
	}{
		{"http://169.254.169.254/latest/meta-data/", false},
		{"http://metadata.google.internal/", false},
		{"http://inside.test/", false},
		{"http://outside.test/", true},
		{"http://only-the-proxy-knows.test/", true},
	} {
		u, _ := url.Parse(tc.target)
		before := hits.Load()
		_, err := c.Do(context.Background(), "GET", u, NoHeaders)
		if reached := hits.Load() > before; reached != tc.ok {
			t.Errorf("%s: reached the proxy %v, want %v (%v)", tc.target, reached, tc.ok, err)
		}
	}
}
