package render

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// launch starts a browser for tests, or skips when none is installed.
func launch(t *testing.T, opt Options) *Browser {
	t.Helper()
	if _, err := FindBrowser(); err != nil {
		t.Skip(err)
	}
	b, err := Launch(context.Background(), opt)
	if err != nil && strings.Contains(err.Error(), "--no-sandbox") {
		t.Logf("sandbox unavailable here, retrying without: %v", err)
		opt.NoSandbox = true
		b, err = Launch(context.Background(), opt)
	}
	if err != nil {
		t.Skipf("browser unavailable: %v", err)
	}
	t.Cleanup(b.Close)
	return b
}

const spaPage = `<!doctype html><html><body><div id="root"></div><script>
fetch('/api/' + atob('aXRlbXM=')).then(r => r.json()).then(d => {
  for (const i of d) { const a = document.createElement('a'); a.href = '/item/' + i; a.textContent = i; document.getElementById('root').appendChild(a); }
  history.pushState({}, '', '/route/one');
});
fetch('/api/save', {method: 'POST', headers: {'X-Token': '1', 'Content-Type': 'application/json'}, body: JSON.stringify({name: 'x', role: 'y'})});
new Image().src = '/pixel.png';
const host = document.createElement('div'); document.body.appendChild(host);
host.attachShadow({mode: 'open'}).innerHTML = '<a href="/shadow/link">s</a>';
confirm('delete everything?');
</script></body></html>`

func TestRenderCapturesRequestsDOMAndRoutes(t *testing.T) {
	var saves, pixels, items atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, spaPage) })
	mux.HandleFunc("/api/items", func(w http.ResponseWriter, r *http.Request) {
		items.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[1,2,3]`)
	})
	mux.HandleFunc("/api/save", func(w http.ResponseWriter, r *http.Request) { saves.Add(1) })
	mux.HandleFunc("/pixel.png", func(w http.ResponseWriter, r *http.Request) { pixels.Add(1) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// The proxy is the browser's only egress; here it dials directly.
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()

	b := launch(t, Options{
		Proxy:     px.Addr(),
		ProxyAuth: px.Auth(),
		PageTime:  15 * time.Second,
		Decide: func(u *url.URL, method, rtype string, isNav bool) Verdict {
			if method != "GET" || rtype == "Image" {
				return Block
			}
			return Allow
		},
	})
	u, _ := url.Parse(srv.URL + "/")
	p, err := b.Render(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	if p.TimedOut {
		t.Error("page did not settle before the deadline")
	}
	for _, want := range []string{`href="/item/1"`, `href="/item/3"`, `href="/shadow/link"`} {
		if !strings.Contains(p.HTML, want) {
			t.Errorf("rendered DOM lacks %s", want)
		}
	}
	var sawItems, sawSave bool
	for _, r := range p.Requests {
		switch {
		case strings.HasSuffix(r.URL, "/api/items"):
			sawItems = !r.Blocked
		case strings.HasSuffix(r.URL, "/api/save"):
			sawSave = r.Blocked && r.Method == "POST" && len(r.BodyKeys) == 2
			hasToken := false
			for _, h := range r.HeaderNames {
				hasToken = hasToken || strings.EqualFold(h, "X-Token")
			}
			if !hasToken {
				t.Errorf("POST header names not captured: %v", r.HeaderNames)
			}
		}
	}
	if !sawItems || !sawSave {
		t.Errorf("requests not captured as expected: %+v", p.Requests)
	}
	if len(p.Routes) == 0 || !strings.HasSuffix(p.Routes[len(p.Routes)-1], "/route/one") {
		t.Errorf("pushState route not captured: %v", p.Routes)
	}
	if saves.Load() != 0 {
		t.Error("the blocked POST reached the server")
	}
	if pixels.Load() != 0 {
		t.Error("the blocked image reached the server")
	}
	if items.Load() != 1 {
		t.Errorf("GET /api/items reached the server %d times", items.Load())
	}

	dir := b.ProfileDir()
	b.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("profile directory %s was not removed", dir)
	}
	if b.Alive() {
		t.Error("browser still alive after Close")
	}
}

func TestProxyRefusesWhatTheDialerRefuses(t *testing.T) {
	var hits atomic.Int64
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer internal.Close()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<script>fetch(%q, {mode:'no-cors'}).catch(()=>{})</script><p>x</p>`, internal.URL+"/secret")
	}))
	defer page.Close()
	_, internalPort, _ := net.SplitHostPort(internal.Listener.Addr().String())

	d := &net.Dialer{Timeout: 5 * time.Second}
	px, err := StartProxy(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if _, port, _ := net.SplitHostPort(addr); port == internalPort {
			return nil, fmt.Errorf("blocked by address guard")
		}
		return d.DialContext(ctx, network, addr)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	b := launch(t, Options{Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 10 * time.Second})
	u, _ := url.Parse(page.URL + "/")
	if _, err := b.Render(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Error("the page reached an address the dialer refuses")
	}
}
