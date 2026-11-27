package engine

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/output"
)

// wsHandler is a minimal WebSocket server that sends one text message on
// connect and counts the messages it receives.
func wsHandler(msg string, received *int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "upgrade required", http.StatusUpgradeRequired)
			return
		}
		h := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		hj, _ := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(h[:]))
		p := []byte(msg)
		rw.Write([]byte{0x81, byte(len(p))})
		rw.Write(p)
		rw.Flush()
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		br := bufio.NewReader(conn)
		for {
			var hdr [2]byte
			if _, err := br.Read(hdr[:1]); err != nil {
				return
			}
			if _, err := br.Read(hdr[1:]); err != nil {
				return
			}
			if hdr[0]&0x0f == 0x8 {
				return // close: not counted
			}
			*received++
			return
		}
	}
}

func TestInferenceFromWhatTheSiteShows(t *testing.T) {
	received := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>t</title><meta name="api-gateway" content="/gw/v3"></head><body>
<script>window.__ENV__ = {"BILLING_URL": "/svc/billing-7f"};</script>
<script src="/app.js"></script></body></html>`)
	})
	mux.HandleFunc("/app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		fmt.Fprint(w, `
fetch(window.__ENV__.BILLING_URL + "/invoices/open");
fetch(document.querySelector('meta[name="api-gateway"]').content + "/status");
const cfg = fetch("/config.json").then(r => r.json());
cfg.then(c => fetch(c.reportsApi + "/annual"));
fetch("/api/orders");
fetch("/api/languages");
fetch("/api/secrets");
fetch("/api/legacy", {method: "POST"});
new EventSource("/events/feed");
new WebSocket("ws://" + location.host + "/ws/live");
`)
	})
	mux.HandleFunc("/config.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"reportsApi": "/reports-svc/v1", "theme": "dark"}`)
	})
	ok := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}
	mux.HandleFunc("/svc/billing-7f/invoices/open", ok)
	mux.HandleFunc("/reports-svc/v1/annual", ok)
	mux.HandleFunc("/gw/v3/status", ok)
	mux.HandleFunc("/api/orders", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":41,"total":3},{"id":42,"total":5}]}`)
	})
	mux.HandleFunc("/api/orders/41", ok)
	mux.HandleFunc("/api/orders/42", ok)
	// A collection whose items are all behind a wall: the template stands.
	mux.HandleFunc("/api/secrets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":7},{"id":8}]`)
	})
	mux.HandleFunc("/api/secrets/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	// A list with ids whose ids address nothing: no item template.
	mux.HandleFunc("/api/languages", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"key":"en","name":"English"},{"key":"de","name":"Deutsch"}]`)
	})
	mux.HandleFunc("/api/legacy", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	})
	mux.HandleFunc("/events/feed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: hello\ndata: {\"next\": \"/pushed/by-sse\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // a stream does not end by itself
	})
	mux.HandleFunc("/ws/live", wsHandler(`{"type":"hello","resume":"/pushed/by-websocket"}`, &received))
	mux.HandleFunc("/pushed/by-sse", ok)
	mux.HandleFunc("/pushed/by-websocket", ok)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	start := time.Now()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the crawl took %v: a stream held a worker", d)
	}
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/svc/billing-7f/invoices/open", "/reports-svc/v1/annual", "/gw/v3/status", "/api/orders/41", "/pushed/by-sse", "/pushed/by-websocket"} {
		if r := got[p]; r.Status != 200 || !r.Printable() {
			t.Errorf("%s: %+v", p, r)
		}
	}
	var tmpl, del, walled bool
	for _, r := range recs {
		if r.URL == srv.URL+"/api/secrets/{id}" && r.Disposition == output.Template {
			walled = true
		}
		if r.URL == srv.URL+"/api/orders/{id}" && r.Disposition == output.Template {
			tmpl = true
		}
		if r.URL == srv.URL+"/api/languages/{id}" {
			t.Errorf("item template listed although no item answered: %+v", r)
		}
		if r.URL == srv.URL+"/api/legacy" && r.Method == "DELETE" && r.Disposition == output.Method && r.Tag == "Allow" {
			del = true
		}
	}
	if !tmpl || !del || !walled {
		t.Errorf("item template %v, DELETE from Allow %v, template behind a wall %v", tmpl, del, walled)
	}
	if received != 0 {
		t.Errorf("the crawler sent %d WebSocket messages; it must only listen", received)
	}
	recs, _ = crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.NoRealtime = true })
	if r := byPath(recs, srv.URL)["/pushed/by-websocket"]; r.Disposition != "" {
		t.Errorf("listened to the WebSocket although turned off: %+v", r)
	}
}

func TestWasmStrings(t *testing.T) {
	mod := append([]byte("\x00asm\x01\x00\x00\x00\x0b\x10\x01"), []byte("\x00\x41/api/from-wasm/v1\x00\x07noise\x00")...)
	s := string(wasmStrings(mod))
	if !strings.Contains(s, `"/api/from-wasm/v1"`) || strings.Contains(s, "noise") {
		t.Errorf("wasm strings: %q", s)
	}
}

// Content discovery finds what nothing links to, and is not fooled by a
// server that answers 403 or its shell page to every name.
func TestWordlist(t *testing.T) {
	for _, mode := range []string{"404", "403", "shell"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/":
					fmt.Fprint(w, htmlPage(`<a href="/api/items">items</a>`))
				case "/api/items":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `[]`)
				case "/metrics":
					w.Header().Set("Content-Type", "text/plain")
					fmt.Fprint(w, "# HELP up 1\nup 1\n")
				case "/api/v1/":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"version":1}`)
				case "/api/health":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"status":"ok"}`)
				default:
					switch mode {
					case "404":
						http.NotFound(w, r)
					case "403":
						http.Error(w, "forbidden", http.StatusForbidden)
					default:
						w.Header().Set("Content-Type", "text/html")
						fmt.Fprint(w, htmlPage(`<div id="app"></div>`))
					}
				}
			}))
			defer srv.Close()
			recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Wordlist = "builtin" })
			got := byPath(recs, srv.URL)
			for _, p := range []string{"/metrics", "/api/health"} {
				if r := got[p]; !r.Printable() {
					t.Errorf("%s not found: %+v", p, r)
				}
			}
			listed := 0
			for _, r := range recs {
				if r.Source == "wordlist" && r.Printable() {
					listed++
				}
			}
			if listed > 4 {
				t.Errorf("%d word-list guesses listed; wrong ones got through", listed)
				for _, r := range recs {
					if r.Source == "wordlist" && r.Printable() {
						t.Logf("  %s %d", r.URL, r.Status)
					}
				}
			}
			t.Logf("%d requests, %d listed", sum.Requests, listed)
		})
	}
}

// The routes of a lazily loaded module are mounted under the route that
// loads it.
func TestLazyRoutesAreMountedUnderTheirParent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<script type="module" src="/ng/main.js"></script>`))
		case "/ng/main.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `const routes=[{path:"",component:Home},{path:"vault",loadChildren:()=>import("./chunk-AB.js").then(m=>m.routes)}];`)
		case "/ng/chunk-AB.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `const routes=[{path:"",component:L},{path:"ledger-7",component:A}];export{routes};`)
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, htmlPage(`<app-root></app-root>`))
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	found := false
	for _, r := range recs {
		if r.URL == srv.URL+"/vault/ledger-7" {
			found = true
		}
		if r.URL == srv.URL+"/ledger-7" {
			t.Errorf("the child route was reported without its parent: %+v", r)
		}
	}
	if !found {
		t.Error("/vault/ledger-7 was not reported")
	}
}

func TestDangerGETRules(t *testing.T) {
	for raw, want := range map[string]bool{
		"/account/close?step=confirm":   true,
		"/cart/empty":                   true,
		"/basket/clear/":                true,
		"/empty-cart":                   true,
		"/close-account":                true,
		"/x/delete-all?confirm=1":       true,
		"/checkout/step?action=confirm": true,
		"/cart":                         false,
		"/account/settings":             false,
		"/blog/empty-states":            false,
		"/docs/closing-thoughts":        false,
		"/search?q=confirm":             false,
		"/orders/42":                    false,
	} {
		u, _ := url.Parse(raw)
		if got := dangerGET(u); got != want {
			t.Errorf("dangerGET(%s) = %v, want %v", raw, got, want)
		}
	}
}

// Names of build output in an inline script resolve under the directory of
// the page's bundles; links in HTML kept in JSON strings are read.
func TestAssetBaseAndMarkupInJSON(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/app/page", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>t</title><script>(self.TURBOPACK=self.TURBOPACK||[]).push([document.currentScript,{},{otherChunks:["static/chunks/roster_95d8._.js"]}]);</script>
<script src="/_tp/static/chunks/runtime-1.js"></script></head><body><script src="/i18n.js"></script></body></html>`)
	})
	mux.HandleFunc("/_tp/static/chunks/runtime-1.js", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `1;`) })
	mux.HandleFunc("/_tp/static/chunks/roster_95d8._.js", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `2;`) })
	mux.HandleFunc("/i18n.js", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `fetch("/locales/en.json");`) })
	mux.HandleFunc("/locales/en.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"billing":{"help":"Questions? Read the <a href=\"/guides/billing-77.html\">billing guide</a>."}}`)
	})
	mux.HandleFunc("/guides/billing-77.html", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, htmlPage("ok")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/app/page", nil)
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/_tp/static/chunks/roster_95d8._.js", "/guides/billing-77.html"} {
		if got[p].Status != 200 {
			t.Errorf("%s: %+v", p, got[p])
		}
	}
	if r, ok := got["/app/static/chunks/roster_95d8._.js"]; ok {
		t.Errorf("resolved against the page: %+v", r)
	}
}

// Commented-out links that are dead on a host stop being requested soon,
// even when hundreds were queued before the first answers came back.
func TestDeadCommentLinksStop(t *testing.T) {
	var mu sync.Mutex
	dead := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			var b strings.Builder
			for i := 0; i < 200; i++ {
				fmt.Fprintf(&b, `<a href="/item/%d">i</a>`, i)
			}
			fmt.Fprint(w, htmlPage(b.String()))
		case strings.HasPrefix(r.URL.Path, "/item/") && !strings.Contains(r.URL.Path, "reviews"):
			fmt.Fprint(w, htmlPage(`<p>x</p><!-- <a href="reviews/">reviews</a> <a href="reviews/add/">add</a> -->`))
		default:
			mu.Lock()
			dead++
			mu.Unlock()
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false })
	got := byPath(recs, srv.URL)
	for i := 0; i < 200; i++ {
		if got[fmt.Sprintf("/item/%d", i)].Status != 200 {
			t.Fatalf("/item/%d not fetched", i)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if dead > 60 {
		t.Errorf("%d dead commented-out links were requested", dead)
	}
}

// /security.txt is asked for only when /.well-known/security.txt is missing.
func TestSecurityTxtFallback(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage("home"))
		case "/security.txt":
			asked.Add(1)
			fmt.Fprint(w, "Contact: mailto:sec@example.com\nPolicy: http://"+r.Host+"/security-policy-77\n")
		case "/security-policy-77":
			fmt.Fprint(w, htmlPage("policy"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", nil)
	got := byPath(recs, srv.URL)
	if got["/security.txt"].Status != 200 || got["/security-policy-77"].Status != 200 {
		t.Errorf("fallback not used: %+v %+v", got["/security.txt"], got["/security-policy-77"])
	}
	if asked.Load() != 1 {
		t.Errorf("/security.txt asked %d times", asked.Load())
	}
}

// A host that redirects every unknown path to its home page does not have
// the known files it was asked for; change-password, which is meant to
// redirect, is the exception.
func TestKnownFileRedirectIsNotAFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage("home"))
		case "/account/password":
			fmt.Fprint(w, htmlPage("change it here"))
		case "/.well-known/change-password":
			http.Redirect(w, r, "/account/password", http.StatusFound)
		default:
			http.Redirect(w, r, "/", http.StatusFound)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", nil)
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/humans.txt", "/.well-known/passkey-endpoints", "/.well-known/apple-app-site-association"} {
		if r, ok := got[p]; ok && r.Printable() {
			t.Errorf("%s listed although the host redirects every unknown path: %+v", p, r)
		}
	}
	if r := got["/.well-known/change-password"]; !r.Printable() {
		t.Errorf("change-password, which redirects by design, is not listed: %+v", r)
	}
	if r := got["/account/password"]; !r.Printable() {
		t.Errorf("the change-password target is not listed: %+v", r)
	}
}

// Under a request budget, the sitemaps a sitemap index names take at most a
// twentieth of it (at least five), so that the budget is left for pages.
func TestNestedSitemapsShareTheBudget(t *testing.T) {
	var sitemaps atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, htmlPage(`<a href="/p/1">1</a>`))
		case r.URL.Path == "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<?xml version="1.0"?><sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 0; i < 60; i++ {
				fmt.Fprintf(w, "<sitemap><loc>http://%s/sitemaps/%d.xml</loc></sitemap>", r.Host, i)
			}
			fmt.Fprint(w, `</sitemapindex>`)
		case strings.HasPrefix(r.URL.Path, "/sitemaps/"):
			sitemaps.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>http://%s/p%s</loc></url></urlset>`, r.Host, strings.TrimSuffix(r.URL.Path, ".xml"))
		case strings.HasPrefix(r.URL.Path, "/p"):
			fmt.Fprint(w, htmlPage("page"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.MaxRequests = 100 })
	if n := sitemaps.Load(); n != 5 {
		t.Errorf("%d nested sitemaps fetched under a budget of 100, want 5", n)
	}
	held := 0
	for _, r := range recs {
		if r.Reason == "sitemap-share" && r.Disposition == output.Budget {
			held++
		}
	}
	if held != 55 {
		t.Errorf("%d sitemaps recorded as held back, want 55", held)
	}
	sitemaps.Store(0)
	crawl(t, srv.URL+"/", nil)
	if n := sitemaps.Load(); n != 60 {
		t.Errorf("without a budget, %d of 60 nested sitemaps fetched", n)
	}
}

// An item left unrequested by the budget proves nothing: the template is
// listed as an inference, as before items were checked.
func TestItemTemplateUnderBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/orders" {
			fmt.Fprint(w, `[{"id":41},{"id":42}]`)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/api/orders", func(c *Config) { c.KnownFiles = false; c.MaxRequests = 1 })
	for _, r := range recs {
		if r.URL == srv.URL+"/api/orders/{id}" && r.Disposition == output.Template {
			return
		}
	}
	t.Error("item template not listed when the budget left its items unrequested")
}

// Under a request budget, files named in style sheets are confirmed with
// HEAD at most for a twentieth of it (at least five); the others are still
// listed.
func TestStyleSheetChecksShareTheBudget(t *testing.T) {
	var heads atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, htmlPage(`<link rel="stylesheet" href="/s.css">`))
		case r.URL.Path == "/s.css":
			w.Header().Set("Content-Type", "text/css")
			for i := 0; i < 40; i++ {
				fmt.Fprintf(w, "@font-face{src:url(/f/font-%d.woff2)}\n", i)
			}
		case strings.HasPrefix(r.URL.Path, "/f/"):
			if r.Method == http.MethodHead {
				heads.Add(1)
			}
			w.Header().Set("Content-Type", "font/woff2")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false; c.MaxRequests = 100 })
	if n := heads.Load(); n != 5 {
		t.Errorf("%d style-sheet files checked under a budget of 100, want 5", n)
	}
	listed := 0
	for _, r := range recs {
		if strings.Contains(r.URL, "/f/font-") && r.Printable() {
			listed++
		}
	}
	if listed != 40 {
		t.Errorf("%d of 40 style-sheet files listed", listed)
	}
}

func TestSamePathElsewhere(t *testing.T) {
	u, _ := url.Parse("https://www.shop.test/.well-known/change-password")
	for to, want := range map[string]bool{
		"https://shop.test/.well-known/change-password":    true, // the host's own redirect
		"http://www.shop.test/.well-known/change-password": true,
		"https://www.shop.test/account/password":           false, // what the file is for
		"https://accounts.shop.test/password":              false,
	} {
		if got := samePathElsewhere(u, to); got != want {
			t.Errorf("%s: %v, want %v", to, got, want)
		}
	}
}
