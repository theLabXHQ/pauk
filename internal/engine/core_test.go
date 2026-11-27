package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/export"
	"github.com/theLabXHQ/pauk/internal/output"
)

func htmlPage(body string) string {
	return "<html><head><title>t</title></head><body>" + body + "</body></html>"
}

// byPath indexes records by path+query, keeping the last record of each.
func byPath(recs []output.Record, base string) map[string]output.Record {
	m := map[string]output.Record{}
	for _, r := range recs {
		if r.Type == "url" {
			m[strings.TrimPrefix(r.URL, base)] = r
		}
	}
	return m
}

// A site that serves every page through one query parameter must not be cut
// off as if it were a calendar: its pages are a finite set linked from a menu.
func TestFrontControllerSiteIsCrawledCompletely(t *testing.T) {
	const pages = 60
	mux := http.NewServeMux()
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, r *http.Request) {
		var nav strings.Builder
		for i := 1; i <= pages; i++ {
			fmt.Fprintf(&nav, `<li><a href="/index.php?page=%d">p%d</a></li>`, i, i)
		}
		extra := ""
		if r.URL.Query().Get("page") == "37" {
			extra = `<a href="/admin/panel">admin</a>`
		}
		fmt.Fprint(w, htmlPage("<ul>"+nav.String()+"</ul><p>page "+r.URL.RawQuery+"</p>"+extra))
	})
	mux.HandleFunc("/admin/panel", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, htmlPage("<p>admin</p>")) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, htmlPage(`<a href="/index.php?page=1">start</a>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.ParamCap = 200 })
	got := byPath(recs, srv.URL)
	fetched := 0
	for i := 1; i <= pages; i++ {
		if r := got[fmt.Sprintf("/index.php?page=%d", i)]; r.Disposition == output.Fetched {
			fetched++
		}
	}
	if fetched != pages {
		t.Errorf("%d of %d front-controller pages fetched", fetched, pages)
	}
	if got["/admin/panel"].Status != 200 {
		t.Errorf("the page linked only from page 37 was not found: %+v", got["/admin/panel"].Disposition)
	}
}

// An endless chain of look-alike pages that only lead to more of themselves
// is still stopped early.
func TestSelfFeedingParameterChainIsStopped(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/cal", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		var n int
		fmt.Sscan(r.URL.Query().Get("m"), &n)
		fmt.Fprint(w, htmlPage(fmt.Sprintf(`<table><tr><td>%d</td></tr></table><a href="/cal?m=%d">next</a><a href="/cal?m=%d">next2</a>`, n, n+1, n+2)))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, htmlPage(`<a href="/cal?m=1">calendar</a>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.MaxDepth = 1000; c.ParamCap = 200; c.Concurrency = 2 })
	mu.Lock()
	defer mu.Unlock()
	if hits > 25 {
		t.Errorf("%d requests into an endless calendar", hits)
	}
}

// A URL first met beyond the depth limit is fetched when a shorter path to
// it turns up later.
func TestURLSeenTooDeepIsFetchedWhenFoundShallower(t *testing.T) {
	mux := http.NewServeMux()
	pages := map[string]string{
		"/":      `<a href="/a1">a</a><a href="/slow">s</a>`,
		"/a1":    `<a href="/a2">a</a>`,
		"/a2":    `<a href="/a3">a</a>`,
		"/a3":    `<a href="/x">deep link to x</a>`,
		"/slow":  `<a href="/x">shallow link to x</a>`,
		"/x":     `<a href="/child">c</a>`,
		"/child": `<p>child</p>`,
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/slow" {
			time.Sleep(700 * time.Millisecond) // the deep path is walked first
		}
		fmt.Fprint(w, htmlPage(body))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.MaxDepth = 3; c.Soft404 = false })
	got := byPath(recs, srv.URL)
	if got["/x"].Disposition != output.Fetched || got["/child"].Disposition != output.Fetched {
		t.Errorf("/x: %q, /child: %q; want both fetched through the shallow path", got["/x"].Disposition, got["/child"].Disposition)
	}
}

// "Set a cookie and redirect to the same URL" must not end the crawl.
func TestCookieCheckRedirectIsFollowed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("sid"); err != nil {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "1", Path: "/"})
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/secret">s</a>`))
		case "/secret":
			fmt.Fprint(w, htmlPage(`<p>secret</p>`))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	if got := byPath(recs, srv.URL)["/secret"]; got.Status != 200 {
		t.Errorf("/secret: %+v after %d requests", got.Disposition, sum.Requests)
	}
	if sum.Requests > 6 {
		t.Errorf("%d requests; the cookie redirect must be retried once, not looped", sum.Requests)
	}
}

// Records must not be lost when the crawl is cut short, nor when a URL with
// a query string comes from a seed file.
func TestNoRecordIsLostOnDeadlineOrFromSeedFile(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/" && r.URL.RawQuery == "":
			fmt.Fprint(w, htmlPage(`<a href="/q?a=1">1</a><a href="/q?a=2">2</a><a href="/q?a=3">3</a>`))
		case r.URL.RawQuery == "a=3":
			select {
			case <-r.Context().Done():
			case <-time.After(8 * time.Second):
			}
			fmt.Fprint(w, htmlPage("<p>three</p>"))
		default:
			fmt.Fprint(w, htmlPage("<p>item "+r.URL.RawQuery+"</p><i>"+r.URL.RawQuery+"</i>"))
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	recs, sum := crawl(t, srv.URL, func(c *Config) {
		c.KnownFiles = false
		c.MaxTime = 2 * time.Second
		c.Timeout = 20 * time.Second
	})
	if sum.Stopped != "deadline" {
		t.Fatalf("stopped = %q, want deadline", sum.Stopped)
	}
	got := byPath(recs, srv.URL)
	for _, u := range []string{"/q?a=1", "/q?a=2"} {
		if got[u].Disposition != output.Fetched {
			t.Errorf("%s was fetched before the deadline but has no record (%q)", u, got[u].Disposition)
		}
	}

	recs, _ = crawl(t, srv.URL+"/other", func(c *Config) {
		c.KnownFiles = false
		c.Extra = []export.Seed{{URL: srv.URL + "/search?q=1"}, {URL: srv.URL + "/search?q=2"}}
	})
	got = byPath(recs, srv.URL)
	if got["/search?q=1"].Disposition != output.Fetched {
		t.Errorf("seed-file URL with a query string has no fetched record: %+v", got["/search?q=1"])
	}
}

// Cancelling while seeds are still being queued must not panic.
func TestCancelDuringSeedingIsClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, htmlPage("x")) }))
	defer srv.Close()
	extra := make([]export.Seed, 200000)
	for i := range extra {
		extra[i] = export.Seed{URL: fmt.Sprintf("%s/p/%d", srv.URL, i)}
	}
	for i := 0; i < 3; i++ {
		w := output.New(output.Options{})
		e, err := New(Config{Seeds: []string{srv.URL}, Extra: extra, MaxDepth: 3, Out: w})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err = e.Run(ctx)
		cancel()
		w.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Pages that are each their own directory must reach the output while the
// crawl is still running.
func TestRecordsAreNotHeldUntilTheEnd(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			var b strings.Builder
			for i := 0; i < 30; i++ {
				fmt.Fprintf(&b, `<a href="/d%d/">x</a>`, i)
			}
			fmt.Fprint(w, htmlPage(b.String()+`<a href="/slow">s</a>`))
		case r.URL.Path == "/slow":
			time.Sleep(7 * time.Second)
			fmt.Fprint(w, htmlPage("<p>slow</p>"))
		default:
			fmt.Fprint(w, htmlPage(strings.Repeat("<div><span>a</span></div>", len(r.URL.Path))+"<p>"+r.URL.Path+"</p>"))
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var mu sync.Mutex
	start := time.Now()
	early := 0
	w := output.New(output.Options{Tap: func(r *output.Record) {
		if strings.HasSuffix(r.URL, "/") && strings.Contains(r.URL, "/d") && time.Since(start) < 6*time.Second {
			mu.Lock()
			early++
			mu.Unlock()
		}
	}})
	e, err := New(Config{Seeds: []string{srv.URL}, MaxDepth: 5, Soft404: true, FetchInferred: true, Out: w, Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.Close()
	mu.Lock()
	defer mu.Unlock()
	if early < 30 {
		t.Errorf("%d of 30 directory pages were written while the crawl was still running", early)
	}
}

// A guessed URL answered with the status that the server gives every unknown
// name is not listed; a guess that gets a different answer is.
func TestGuessedURLsAreCalibratedAgainstTheServersNotFoundAnswer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, htmlPage(`<script src="/app.js"></script><a href="/api/linked-but-forbidden">stated link</a>`))
		case r.URL.Path == "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `var a="/api/nothing-here", b="/api/real-but-forbidden", c="/files/gone", d="/files/moved", e="/api/works";`)
		case r.URL.Path == "/api/works":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{}`)
		case r.URL.Path == "/api/real-but-forbidden" || r.URL.Path == "/api/linked-but-forbidden":
			http.Error(w, "forbidden", http.StatusForbidden)
		case strings.HasPrefix(r.URL.Path, "/api/"):
			// This API answers every unknown path with 500.
			http.Error(w, "Unexpected path: "+r.URL.Path, http.StatusInternalServerError)
		case r.URL.Path == "/files/moved":
			http.Redirect(w, r, "/files/new-place", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/files/"):
			// Unknown files are sent to the login page.
			http.Redirect(w, r, "/login?next="+r.URL.Path, http.StatusFound)
		case r.URL.Path == "/login":
			fmt.Fprint(w, htmlPage("login"))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	listed := map[string]bool{}
	for _, r := range recs {
		if r.Printable() {
			listed[strings.TrimPrefix(r.URL, srv.URL)] = true
		}
	}
	for u, want := range map[string]bool{
		"/api/works":                true,
		"/api/real-but-forbidden":   true,  // 403 where unknown names get 500: it exists
		"/api/linked-but-forbidden": true,  // the site links to it; never judged
		"/api/nothing-here":         false, // 500, like any unknown name there
		"/files/gone":               false, // redirect to login, like any unknown name there
		"/files/moved":              true,  // redirects elsewhere: a real answer
	} {
		if listed[u] != want {
			t.Errorf("%s: listed=%v, want %v", u, listed[u], want)
		}
	}
}

// 503 on one page is retried and then recorded; it does not slow the host
// down or lose the page. A host that only ever refuses is given up on.
func TestGatewayErrorsAndHopelessThrottling(t *testing.T) {
	var mu sync.Mutex
	flaky := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/flaky">f</a><a href="/broken">b</a><a href="/fine">ok</a>`))
		case "/flaky":
			mu.Lock()
			flaky++
			n := flaky
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			fmt.Fprint(w, htmlPage(`<a href="/behind-flaky">x</a>`))
		case "/broken":
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, htmlPage("down"))
		case "/fine", "/behind-flaky":
			fmt.Fprint(w, htmlPage("ok"))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	start := time.Now()
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Retries = 1 })
	got := byPath(recs, srv.URL)
	if got["/behind-flaky"].Status != 200 {
		t.Errorf("the page behind a transient 502 was lost: %+v", got["/flaky"])
	}
	if got["/broken"].Disposition != output.Fetched || got["/broken"].Status != 503 {
		t.Errorf("/broken: %+v, want recorded with status 503", got["/broken"])
	}
	if time.Since(start) > 8*time.Second || sum.Sched.Throttles != 0 {
		t.Errorf("a single 503 page was treated as host throttling: %s, %d throttle events", time.Since(start).Round(time.Millisecond), sum.Sched.Throttles)
	}
}

func TestTrapPath(t *testing.T) {
	for p, want := range map[string]bool{
		"/a/b/c.html": false,
		"/docs/2024/01/15/release-notes/index.html":                    false,
		"/shop/cat/shoes/cat/shoes/cat/shoes/cat/shoes/cat/shoes/item": true,
		"/" + strings.Repeat("x/", 45):                                 true,
		"/api/v1/users/42/friends/43/friends/44":                       false,
	} {
		if got := trapPath(p); got != want {
			t.Errorf("trapPath(%q) = %v, want %v", p, got, want)
		}
	}
}

// A server that redirects every path without a trailing slash to the same
// path with one says nothing about a guess by doing so: the guess is not
// listed, and what the redirect leads to is judged by its own answer.
func TestAppendSlashRedirectDoesNotConfirmAGuess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, htmlPage(`<script>var a = "/reports/yearly", b = "/nothing/here";</script>`))
		case r.URL.Path == "/reports/yearly/":
			fmt.Fprint(w, htmlPage("<p>the report</p>"))
		case !strings.HasSuffix(r.URL.Path, "/"):
			http.Redirect(w, r, r.URL.Path+"/", http.StatusMovedPermanently)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/nothing/here", "/reports/yearly"} {
		if r := got[p]; r.Printable() {
			t.Errorf("%s is listed on the strength of a redirect every name gets: %+v", p, r)
		}
	}
	if r := got["/reports/yearly/"]; r.Status != 200 || !r.Printable() {
		t.Errorf("the real page behind the redirect is not listed: %+v", r)
	}
	if r := got["/nothing/here/"]; r.Printable() {
		t.Errorf("a missing page is listed: %+v", r)
	}
}

// On a server that answers every unknown path with its shell page, a file
// name read out of an API answer is not a file because a HEAD for it gets
// 200, and HTML that comes back for a sitemap or a script is not one.
func TestCatchAllDoesNotConfirmFileGuesses(t *testing.T) {
	shell := htmlPage(`<div id="app"></div><script src="/main.js"></script><script src="/missing-chunk.js"></script>`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/main.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `fetch("/api/items");`)
		case "/api/items":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"name":"a","image":"apple_juice.jpg"},{"name":"b","image":"real.png"}]`)
		case "/api/real.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("\x89PNG\r\n\x1a\n0000"))
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, shell)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, nil)
	got := byPath(recs, srv.URL)
	if r := got["/api/items"]; r.Status != 200 || !r.Printable() {
		t.Fatalf("the API was not found: %+v", r)
	}
	for _, p := range []string{"/api/apple_juice.jpg", "/sitemap.xml", "/missing-chunk.js"} {
		r, ok := got[p]
		if !ok {
			t.Errorf("%s: no record", p)
		} else if r.Printable() {
			t.Errorf("%s is listed although the server only gave its catch-all page: %+v", p, r)
		}
	}
	if r := got["/api/real.png"]; !r.Printable() || r.Verified != "head" {
		t.Errorf("the file that exists is not listed: %+v", r)
	}
	if r := got["/main.js"]; !r.Printable() {
		t.Errorf("the real script is not listed: %+v", r)
	}
}

// An API prefix that answers every unknown name with an error quoting the
// name: a file name guessed there is not confirmed by getting that error,
// although the error's length differs from name to name.
func TestErrorQuotingTheNameDoesNotConfirmAGuess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, htmlPage(`<script>fetch("/rest/list");</script>`))
		case r.URL.Path == "/rest/list":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"image":"a.jpg"},{"image":"a-much-longer-name-than-that.jpg"},{"image":"present.jpg"}]`)
		case r.URL.Path == "/rest/present.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("\xff\xd8\xff\xe0jpegdata"))
		case strings.HasPrefix(r.URL.Path, "/rest/"):
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "<html><body><h1>Error: Unexpected path: %s</h1></body></html>", r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/rest/a.jpg", "/rest/a-much-longer-name-than-that.jpg"} {
		if r, ok := got[p]; !ok || r.Printable() {
			t.Errorf("%s: listed=%v record=%+v", p, r.Printable(), r)
		}
	}
	if r := got["/rest/present.jpg"]; !r.Printable() {
		t.Errorf("the file that exists is not listed: %+v", r)
	}
}

// A catch-all server gives the same shell at /null as at /. The routes read
// from the shell belong to the first document; they are not listed again
// under every path that returns it. And a URL with a query string that gets
// the shell is as little a page as one without.
func TestRoutesOfACatchAllShellAreListedOnce(t *testing.T) {
	const shell = `<html><head><title>app</title></head><body><div id="app"></div>
<a href="#/about">about</a><a href="#/contact">contact</a><a href="/null">broken link</a>
<a href="/a/x">1</a><a href="/b/y">2</a><a href="/c/z">3</a><a href="/poll/?t=1">p</a><a href="/poll/?t=2">p</a><a href="/poll/?t=3">p</a></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, shell)
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Concurrency = 1 })
	checkShellRoutes(t, srv.URL, recs)
	// The same with guessed paths in play, which are read in another order.
	recs, _ = crawl(t, srv.URL, func(c *Config) { c.APIDocs = true; c.Climb = true })
	checkShellRoutes(t, srv.URL, recs)
}

func checkShellRoutes(t *testing.T, base string, recs []output.Record) {
	t.Helper()
	srv := struct{ URL string }{base}
	routes := map[string]bool{}
	for _, r := range recs {
		if r.Kind == "route" {
			routes[strings.TrimPrefix(r.URL, srv.URL)] = true
		}
		p := strings.TrimPrefix(r.URL, srv.URL)
		if r.Type == "url" && r.Printable() && p != "/" && r.Kind != "route" {
			t.Errorf("%s is listed although it is the catch-all shell: %+v", p, r)
		}
	}
	if !routes["/#/about"] || !routes["/#/contact"] {
		t.Errorf("the routes of the root document are missing: %v", routes)
	}
	for k := range routes {
		if !strings.HasPrefix(k, "/#/") {
			t.Errorf("route listed under another path: %s", k)
		}
	}
}

// HTML at a script URL is suspect, not proof: when the server answers a
// made-up name next to it with a proper 404, the URL is real and is listed.
func TestHTMLAtAScriptURLIsRealWhenTheServerHasReal404s(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<script src="/case/script/src.found"></script><a href="/sitemap.xml">s</a>`))
		case "/case/script/src.found", "/sitemap.xml":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, htmlPage("<p>found</p>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, nil)
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/case/script/src.found", "/sitemap.xml"} {
		if r := got[p]; !r.Printable() || r.Soft404 {
			t.Errorf("%s is real and must be listed: %+v", p, r)
		}
	}
}

// A page in another encoding is still decoded (only UTF-8 and plain ASCII
// skip it): a windows-1251 link to /каталог is asked for as the UTF-8 path.
func TestPageInAnotherEncoding(t *testing.T) {
	var got atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=windows-1251")
			// "каталог" in windows-1251.
			w.Write([]byte("<html><body><a href=\"/\xea\xe0\xf2\xe0\xeb\xee\xe3\">x</a></body></html>"))
		case "/каталог":
			got.Store(true)
			fmt.Fprint(w, htmlPage("catalogue"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false })
	if !got.Load() {
		t.Error("the windows-1251 link was not decoded to /каталог")
	}
}

func TestDeclaresUTF8AndPlainASCII(t *testing.T) {
	for ct, want := range map[string]bool{"text/html; charset=utf-8": true, "text/html;charset=UTF-8": true,
		`text/html; charset="utf-8"`: true, "text/html": false, "text/html; charset=windows-1251": false} {
		if declaresUTF8(ct) != want {
			t.Errorf("declaresUTF8(%q) = %v", ct, !want)
		}
	}
	if !plainASCII([]byte("<a href=/x>")) || plainASCII([]byte("<a>\xea</a>")) || plainASCII([]byte{'<', 0, 'a', 0}) {
		t.Error("plainASCII")
	}
}
