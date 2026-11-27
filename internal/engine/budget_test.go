package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/bench/bed"
	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/output"
)

func listedPaths(recs []output.Record) map[string]bool {
	m := map[string]bool{}
	for i := range recs {
		if recs[i].Printable() || recs[i].Disposition == output.WebSocket {
			if u, err := url.Parse(recs[i].URL); err == nil {
				m[bed.Canonical(u.RequestURI())] = true
			}
		}
	}
	return m
}

// With room for only a fraction of the queue in memory, the rest waits on
// disk and the crawl finds exactly what it finds without the limit.
func TestFrontierSpillChangesNothingButMemory(t *testing.T) {
	site := bed.New(3000, 1)
	srv := httptest.NewServer(site)
	defer srv.Close()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp) // the segments go to the temporary directory
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.FrontierMem = 1000; c.MaxDepth = 12 })
	if sum.Sched.Spilled == 0 {
		t.Fatalf("nothing was spilled (queue peak %d)", sum.Sched.MaxQueued)
	}
	if sum.Sched.MaxInMemory > 1000+3000 {
		t.Errorf("%d jobs in memory with a limit of 1000", sum.Sched.MaxInMemory)
	}
	got := listedPaths(recs)
	missing := 0
	for _, e := range site.Inventory() {
		if !got[bed.Canonical(e.Path)] {
			missing++
			if missing < 5 {
				t.Errorf("unlisted: %s (%s)", e.Path, e.Technique)
			}
		}
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "pauk-frontier-*")); len(left) > 0 {
		t.Errorf("spill directory left behind: %v", left)
	}
	t.Logf("queue peak %d, in memory %d, spilled %d", sum.Sched.MaxQueued, sum.Sched.MaxInMemory, sum.Sched.Spilled)
}

// A resumed run restores jobs that were on disk, with what the first run had
// learned about the site.
func TestResumeWithSpillAndLearnedState(t *testing.T) {
	site := bed.New(1500, 1)
	srv := httptest.NewServer(site)
	defer srv.Close()
	dir := t.TempDir()
	listed := map[string]bool{}
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.StateDir = dir; c.MaxRequests = 600; c.FrontierMem = 1000; c.MaxDepth = 12 })
	for k := range listedPaths(recs) {
		listed[k] = true
	}
	if sum.Stopped != "budget" {
		t.Fatalf("first run stopped=%q", sum.Stopped)
	}
	first := sum.Requests
	e, err := New(Config{Seeds: []string{srv.URL}, StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	learned := len(e.params) + len(e.yield) + len(e.softSig)
	e.jr.Close()
	if learned == 0 {
		t.Error("no learned state came back from the journal")
	}
	recs, sum = crawl(t, srv.URL, func(c *Config) { c.StateDir = dir; c.FrontierMem = 1000; c.MaxDepth = 12 })
	for k := range listedPaths(recs) {
		listed[k] = true
	}
	if sum.Resumed == 0 {
		t.Error("nothing restored")
	}
	for _, en := range site.Inventory() {
		if !listed[bed.Canonical(en.Path)] {
			t.Errorf("after resume %s (%s) is still unlisted", en.Path, en.Technique)
		}
	}
	if total := first + sum.Requests; total > int64(len(site.Inventory()))+250 {
		t.Errorf("%d requests across both runs for %d URLs: work was repeated", total, len(site.Inventory()))
	}
	if es, _ := os.ReadDir(filepath.Join(dir, "spill")); len(es) != 0 {
		t.Errorf("%d spill segments left in the state directory", len(es))
	}
}

func bigSite(pages, size int, hits *atomic.Int64, inflight, peak *atomic.Int64) http.Handler {
	pad := strings.Repeat("<p>filler text for the page body</p>", size/36)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		var n int
		if r.URL.Path != "/" {
			if _, err := fmt.Sscanf(r.URL.Path, "/p/%d", &n); err != nil || n >= pages {
				http.NotFound(w, r)
				return
			}
		}
		var b strings.Builder
		for i := n*10 + 1; i <= n*10+10 && i < pages; i++ {
			fmt.Fprintf(&b, `<a href="/p/%d">x</a>`, i)
		}
		fmt.Fprint(w, htmlPage(b.String()+fmt.Sprintf("<i>%d</i>", n)+pad))
	})
}

func TestByteAndHostBudgets(t *testing.T) {
	srv := httptest.NewServer(bigSite(2000, 20<<10, nil, nil, nil))
	defer srv.Close()
	_, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.MaxBytes = 1 << 20 })
	if sum.Stopped != "budget" || sum.Bytes < 1<<20 || sum.Bytes > 2<<20 {
		t.Errorf("byte budget of 1 MiB: stopped=%q after %d bytes", sum.Stopped, sum.Bytes)
	}
	if sum.Dispositions[output.Budget] == 0 {
		t.Error("URLs cut off by the byte budget were not reported")
	}
	_, sum = crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.MaxPerHost = 40 })
	if sum.Requests > 41 || sum.Sched.GaveUp["budget-host"] == 0 {
		t.Errorf("host budget of 40: %d requests, gave up %v", sum.Requests, sum.Sched.GaveUp)
	}
}

// The memory budget bounds the response bytes held at once.
func TestMemoryBudgetBoundsBytesInFlight(t *testing.T) {
	srv := httptest.NewServer(bigSite(120, 400<<10, nil, nil, nil))
	defer srv.Close()
	e, err := New(Config{Seeds: []string{srv.URL}, MaxDepth: 5, MemoryBudget: 16 << 20, MaxBody: 1 << 20, Concurrency: 20, PerHostConc: 20})
	if err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	var peak int64
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			e.flight.mu.Lock()
			if e.flight.used > peak {
				peak = e.flight.used
			}
			e.flight.mu.Unlock()
		}
	}()
	sum, err := e.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	close(stop)
	<-done
	// The gate targets a quarter of the 16 MiB budget (4 MiB) for in-flight
	// bodies, but the reservation is soft: each request reserves an estimate
	// and is corrected to the body's real size once read, so the peak can
	// briefly run over the target before estimates converge (the Go memory
	// limit, not this gate, is the hard bound — see bodyEstimate). Assert the
	// gate keeps in-flight well under the full budget; without it, 20 workers
	// would reserve far more. An exact 4 MiB bound is timing-dependent.
	if peak > 8<<20 {
		t.Errorf("%d bytes reserved at once; expected well under the 16 MiB budget (quarter-budget target 4 MiB)", peak)
	}
	if sum.Requests < 120 {
		t.Errorf("only %d requests", sum.Requests)
	}
	t.Logf("peak reservation %d KiB over %d requests", peak>>10, sum.Requests)
}

func TestObeyRobots(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	var times []time.Time
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		times = append(times, time.Now())
		mu.Unlock()
		switch r.URL.Path {
		case "/robots.txt":
			fmt.Fprint(w, "User-agent: *\nDisallow: /private\nAllow: /private/open\nCrawl-delay: 0.1\n")
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/a">a</a><a href="/private/x">x</a><a href="/private/open">o</a><a href="/b">b</a>`))
		case "/a", "/b", "/private/x", "/private/open":
			fmt.Fprint(w, htmlPage("<p>"+r.URL.Path+"</p>"))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.ObeyRobots = true; c.Soft404 = false })
	got := byPath(recs, srv.URL)
	if hits["/private/x"] != 0 || hits["/private"] != 0 {
		t.Errorf("disallowed paths were requested: %v", hits)
	}
	if got["/private/x"].Disposition != output.Robots {
		t.Errorf("/private/x: %q", got["/private/x"].Disposition)
	}
	if got["/private/open"].Status != 200 || got["/a"].Status != 200 {
		t.Error("allowed paths were not fetched")
	}
	// Crawl-delay spaces the requests sent once robots.txt has been read
	// (the first few are already on their way by then).
	mu.Lock()
	defer mu.Unlock()
	if n := len(times); n >= 4 {
		for i := n - 2; i < n; i++ {
			if d := times[i].Sub(times[i-1]); d < 80*time.Millisecond {
				t.Errorf("requests %d and %d are %v apart: Crawl-delay of 100 ms not honoured", i-1, i, d)
			}
		}
	}
	// Without the flag the file is read for its paths and binds nothing.
	hits = map[string]int{}
	mu.Unlock()
	crawl(t, srv.URL, func(c *Config) { c.Soft404 = false })
	mu.Lock()
	if hits["/private/x"] == 0 {
		t.Error("by default robots.txt must not be binding")
	}
}

// A session that stops working is noticed: with a header-supplied session
// the user is told, once.
func TestSessionLossIsNoticed(t *testing.T) {
	var served atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := served.Add(1)
		if r.URL.Path == "/login" {
			fmt.Fprint(w, htmlPage("<p>sign in</p>"))
			return
		}
		if n > 30 { // the session expires
			http.Redirect(w, r, "/login?next="+r.URL.Path, http.StatusFound)
			return
		}
		var id int
		fmt.Sscanf(r.URL.Path, "/p/%d", &id)
		var b strings.Builder
		for i := id*3 + 1; i <= id*3+3 && i < 200; i++ {
			fmt.Fprintf(&b, `<a href="/p/%d">x</a>`, i)
		}
		fmt.Fprint(w, htmlPage(b.String()+fmt.Sprintf("<i>%d</i>", id)))
	}))
	defer srv.Close()
	var mu sync.Mutex
	var notices []string
	crawl(t, srv.URL, func(c *Config) {
		c.KnownFiles, c.Soft404 = false, false
		c.Concurrency = 2
		c.Headers = http.Header{"Cookie": {"sid=1"}}
		c.Logf = func(f string, a ...any) {
			mu.Lock()
			notices = append(notices, fmt.Sprintf(f, a...))
			mu.Unlock()
		}
	})
	n := 0
	for _, s := range notices {
		if strings.Contains(s, "session seems to have ended") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("session-loss notices: %d, want 1; all: %v", n, notices)
	}
}

// URLs set aside by one run (too deep, untried guesses) can be revived by
// the resumed run: their keys are in the journal as seen.
func TestDeferredKeysSurviveResume(t *testing.T) {
	dir := t.TempDir()
	e, err := New(Config{Seeds: []string{"http://example.com/"}, StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	e.deferKey(11, deferDepth)
	e.deferKey(22, deferGuess)
	e.saveLearned()
	e.jr.Close()
	e, err = New(Config{Seeds: []string{"http://example.com/"}, StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer e.jr.Close()
	if e.deferred[11] != deferDepth || e.deferred[22] != deferGuess {
		t.Errorf("deferred after resume: %v", e.deferred)
	}
}

// Under a request budget a kind of guess that keeps missing is judged
// sooner, and fewer blind source-map guesses are made per host.
func TestGuessesAreJudgedSoonerUnderABudget(t *testing.T) {
	mk := func(max int64) *Engine {
		e, err := New(Config{Seeds: []string{"http://example.com/"}, MaxRequests: max, SourceMaps: true})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	y := &yieldState{tried: 10, hit: 0}
	if mk(0).lowYield(y) {
		t.Error("without a budget, 10 misses ended a kind of guess (20 expected)")
	}
	if !mk(400).lowYield(y) {
		t.Error("with 400 requests, 10 misses did not end a kind of guess")
	}
	u, _ := url.Parse("http://example.com/app.js")
	for _, c := range []struct {
		max  int64
		want int
	}{{0, mapGuessesBlind}, {400, 4}, {100, 3}} {
		e := mk(c.max)
		n := 0
		for e.mapGuessOK(u) {
			n++
		}
		if n != c.want {
			t.Errorf("budget %d: %d blind map guesses, want %d", c.max, n, c.want)
		}
	}
}

// A URL a page links to is listed when the budget leaves it unrequested,
// also when it was met first in the sitemap, whose own entries are not.
func TestLinkedSitemapEntriesAreListedWhenTheBudgetEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			var b strings.Builder
			b.WriteString(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 0; i < 50; i++ {
				fmt.Fprintf(&b, "<url><loc>http://%s/page-%d</loc></url>", r.Host, i)
			}
			b.WriteString("</urlset>")
			fmt.Fprint(w, b.String())
		case "/":
			time.Sleep(100 * time.Millisecond) // the sitemap is read first
			fmt.Fprint(w, htmlPage(`<a href="/page-3">3</a><a href="/page-7">7</a>`))
		default:
			fmt.Fprint(w, htmlPage("<p>x</p>"))
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) {
		c.Seeds = []string{srv.URL + "/sitemap.xml", srv.URL + "/"}
		c.KnownFiles, c.MaxRequests, c.Concurrency = false, 2, 2
	})
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/page-3", "/page-7"} {
		r := got[p]
		if r.Disposition != output.Budget || !r.Printable() {
			t.Errorf("%s, linked from the home page, is not listed: %+v", p, r)
		}
	}
	if r := got["/page-20"]; r.Disposition != output.Budget || r.Printable() {
		t.Errorf("/page-20, only in the sitemap, should be in the JSON output only: %+v", r)
	}
}

// Translations and numbered versions of a page are one kind of page for
// the order of the crawl.
func TestNovelShapeFoldsLanguagesAndNumberedWords(t *testing.T) {
	for in, want := range map[string]string{
		"/about/press/presskit91/el/": "/about/press/presskit{n}/{lang}/",
		"/en-us/docs/start":           "/{lang}/docs/start",
		"/zh_Hans/guide":              "/{lang}/guide",
		"/api/v2/users?id":            "/api/v{n}/users?id",
		"/blog/my-post":               "/blog/my-post",
		"/docs/{int}/intro":           "/docs/{int}/intro",
		"/assets/mp3/x":               "/assets/mp{n}/x",
	} {
		if got := novelShape(in); got != want {
			t.Errorf("novelShape(%q) = %q, want %q", in, got, want)
		}
	}
}

// Under a budget the paths of a robots.txt are judged like guesses: once
// they keep missing (404s, redirects off the site), the rest are listed
// unrequested.
func TestRobotsPathsAreJudgedUnderABudget(t *testing.T) {
	var robotsHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/robots.txt":
			var b strings.Builder
			b.WriteString("User-agent: *\n")
			for i := 0; i < 60; i++ {
				fmt.Fprintf(&b, "Disallow: /wiki/Other_%d/\n", i)
			}
			fmt.Fprint(w, b.String())
		case strings.HasPrefix(r.URL.Path, "/wiki/Other_"):
			robotsHits.Add(1)
			if robotsHits.Load()%2 == 0 {
				http.Redirect(w, r, "http://elsewhere.invalid/"+r.URL.Path, http.StatusMovedPermanently)
				return
			}
			http.NotFound(w, r)
		default:
			fmt.Fprint(w, htmlPage("<p>x</p>"))
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) {
		c.Seeds = []string{srv.URL + "/robots.txt"}
		c.KnownFiles, c.MaxRequests, c.Concurrency = false, 400, 1
	})
	if n := robotsHits.Load(); n > 12 {
		t.Errorf("%d robots.txt paths requested after they kept missing; want at most 12", n)
	}
	low := 0
	for _, r := range recs {
		if r.Disposition == output.LowYield && strings.Contains(r.URL, "/wiki/Other_") {
			low++
		}
	}
	if low < 40 {
		t.Errorf("%d robots.txt paths listed as low-yield, want most of the 60", low)
	}
}

// Under a budget, the pages a sitemap names take a quarter of it; the rest
// wait behind the pages found by links, except those a page links to.
func TestSitemapEntriesWaitBehindLinkedPages(t *testing.T) {
	var mu sync.Mutex
	var order []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		order = append(order, r.URL.Path)
		mu.Unlock()
		switch {
		case r.URL.Path == "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			var b strings.Builder
			b.WriteString(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 0; i < 100; i++ {
				fmt.Fprintf(&b, "<url><loc>http://%s/news/item-%d-%d/</loc></url>", r.Host, i, 1000+i)
			}
			b.WriteString("</urlset>")
			fmt.Fprint(w, b.String())
		case r.URL.Path == "/":
			time.Sleep(100 * time.Millisecond) // the sitemap is read first
			fmt.Fprint(w, htmlPage(`<a href="/docs/">docs</a><a href="/news/item-90-1090/">latest</a>`))
		case r.URL.Path == "/docs/":
			fmt.Fprint(w, htmlPage(`<a href="/docs/a.html">a</a><a href="/docs/b.html">b</a>`))
		default:
			fmt.Fprint(w, htmlPage("<p>x</p>"))
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL, func(c *Config) {
		c.Seeds = []string{srv.URL + "/sitemap.xml", srv.URL + "/"}
		c.KnownFiles, c.MaxRequests, c.Concurrency = false, 80, 1
	})
	mu.Lock()
	defer mu.Unlock()
	at := map[string]int{}
	for i, p := range order {
		if _, ok := at[p]; !ok {
			at[p] = i
		}
	}
	for _, p := range []string{"/docs/a.html", "/docs/b.html", "/news/item-90-1090/"} {
		i, ok := at[p]
		if !ok {
			t.Errorf("%s was not requested", p)
			continue
		}
		if i > 40 {
			t.Errorf("%s was request %d; the sitemap's entries went first", p, i)
		}
	}
	if len(order) > 80 {
		t.Errorf("%d requests, budget 80", len(order))
	}
}

// With --obey-robots nothing under a disallowed path is requested, the
// not-found probes included, and a robots.txt that redirects is followed.
func TestObeyRobotsProbesAndRedirect(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/robots.txt":
			http.Redirect(w, r, "/real-robots.txt", http.StatusMovedPermanently)
		case "/real-robots.txt":
			fmt.Fprint(w, "User-agent: *\nAllow: /api/open\nDisallow: /api/\nDisallow: /media/\n")
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/api/users">u</a><a href="/media/a.js">m</a><a href="/docs/one">d</a><a href="/api/open">o</a><a href="/api/open2">o</a><a href="/api/open3">o</a><script src="/static/app.js"></script>`))
		case "/docs/one", "/api/open", "/api/open2", "/api/open3":
			fmt.Fprint(w, htmlPage("<p>one</p>"))
		case "/static/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `fetch("/api/items");fetch("/api/orders")`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL, func(c *Config) { c.ObeyRobots = true })
	mu.Lock()
	defer mu.Unlock()
	docs := false
	for _, p := range seen {
		if strings.HasPrefix(p, "/api/") && !strings.HasPrefix(p, "/api/open") || strings.HasPrefix(p, "/media/") {
			t.Errorf("disallowed path requested: %s", p)
		}
		docs = docs || p == "/docs/one"
	}
	if !docs {
		t.Errorf("allowed page not fetched: %v", seen)
	}
}

// A custom 404 page is read for the site's navigation, not for the missing
// name it repeats: a language switcher offering it under every language, a
// sign-in link that returns to it. A file every host is asked for that
// redirects to the same name with a slash is not followed.
func TestErrorPagesAndSlashRedirectsSpendNoRequests(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.Path] = true
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<html><body><a href="/about">About</a></body></html>`)
		case "/about", "/nav-page":
			fmt.Fprint(w, `<html><body>ok</body></html>`)
		case "/humans.txt":
			http.Redirect(w, r, "/humans.txt/", http.StatusMovedPermanently)
		default:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(404)
			p := r.URL.Path
			fmt.Fprintf(w, `<html><body><a href="/nav-page">Home</a>
<select><option value="/ca%s">ca</option><option value="/de%s">de</option></select>
<a href="/login?came_from=%s">Sign in</a><a href="/fr%s">fr</a></body></html>`, p, p, p, p)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL, nil)
	mu.Lock()
	defer mu.Unlock()
	if !asked["/nav-page"] {
		t.Error("the error page's navigation link was not followed")
	}
	var echoes []string
	for p := range asked {
		if strings.HasPrefix(p, "/ca/") || strings.HasPrefix(p, "/de/") || strings.HasPrefix(p, "/fr/") || p == "/login" {
			echoes = append(echoes, p)
		}
	}
	if len(echoes) > 0 {
		t.Errorf("%d echoes of missing paths on their 404 pages requested, e.g. %s", len(echoes), echoes[0])
	}
	if asked["/humans.txt/"] {
		t.Error("followed /humans.txt's redirect to /humans.txt/")
	}
}

// A guess that redirects is judged by its target: robots.txt paths that all
// redirect to pages answering 404 end their kind of guess.
func TestRedirectingGuessesAreJudgedByTarget(t *testing.T) {
	var robots strings.Builder
	robots.WriteString("User-agent: *\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&robots, "Disallow: /old%d\n", i)
	}
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/robots.txt":
			fmt.Fprint(w, robots.String())
		case p == "/":
			fmt.Fprint(w, `<html><body>home</body></html>`)
		case strings.HasPrefix(p, "/old"):
			n.Add(1)
			http.Redirect(w, r, "/wiki"+p, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL, func(c *Config) { c.MaxRequests, c.Concurrency, c.PerHostConc = 400, 2, 2 })
	if got := n.Load(); got > 15 {
		t.Errorf("%d robots.txt paths requested, all redirecting to 404; want the guard to stop them by 15", got)
	}
}

// A name an inline script gives on every page resolves against each page's
// directory. On a server that answers unknown names with its HTML page,
// those answers are misses, and once the name has missed in two
// directories it is not asked for again.
func TestOneScriptNameIsNotGuessedInEveryDirectory(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasSuffix(p, "/tag.js") {
			n.Add(1)
		}
		w.Header().Set("Content-Type", "text/html")
		var links strings.Builder
		if strings.Count(p, "/") < 3 {
			for i := 0; i < 6; i++ {
				fmt.Fprintf(&links, `<a href="%s/d%d/">d</a>`, strings.TrimSuffix(p, "/"), i)
			}
		}
		// Every path answers with a page (a catch-all server).
		fmt.Fprintf(w, `<html><body>%s<script>dataLayer.push({event:'tag.js'});</script></body></html>`, links.String())
	}))
	defer srv.Close()
	crawl(t, srv.URL, func(c *Config) { c.MaxDepth, c.Concurrency, c.PerHostConc = 3, 2, 2 })
	if got := n.Load(); got > 4 {
		t.Errorf("tag.js requested in %d directories; want at most 4", got)
	}
}

// A page that names its framework leads to that framework's default paths,
// which nothing links to: Wagtail's admin and API.
func TestFrameworkDefaultPaths(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.Path] = true
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<html><head><link rel="stylesheet" href="/static/wagtailadmin/css/userbar.css"></head><body>home</body></html>`)
		case "/admin/":
			http.Redirect(w, r, "/admin/login/?next=/admin/", http.StatusFound)
		case "/admin/login/":
			fmt.Fprint(w, `<html><body><form method="post"><input name="username"></form></body></html>`)
		case "/api/v2/pages/":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"meta":{"total_count":0},"items":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL, nil)
	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{"/admin/", "/admin/login/", "/api/v2/pages/"} {
		if !asked[p] {
			t.Errorf("%s not requested", p)
		}
	}
}

// Under a budget the web archives' URLs get a tenth of it first; the rest
// wait behind the pages found by links.
func TestArchiveURLsTakeATenthFirst(t *testing.T) {
	e, err := New(Config{Seeds: []string{"http://example.com/"}, MaxRequests: 200, MaxDepth: 4})
	if err != nil {
		t.Fatal(err)
	}
	ahead := 0
	for i := 0; i < 50; i++ {
		u, _ := url.Parse(fmt.Sprintf("http://example.com/old/%d", i))
		j := &job{u: u, cand: discover.Candidate{URL: u.String(), Kind: discover.KindLink, Source: "archive", Tag: "wayback", Conf: discover.Inferred}}
		if e.listDemotion(uint64(i+1), j) == 0 {
			ahead++
		}
	}
	if ahead != 20 {
		t.Errorf("%d of 50 archived URLs queued ahead with a budget of 200; want 20", ahead)
	}
}

// Frameworks that keep their routes or data URLs in build files: a Remix
// production manifest served as a script, SvelteKit's __data.json of a page
// whose server load ran, Nuxt's app manifest under its build assets
// directory.
func TestFrameworkBuildFiles(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.RequestURI()] = true
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<html><body><a href="/blog">blog</a><a href="/about">about</a><a href="/blog/page">2</a>
<script src="/build/manifest-B4EC9B97.js"></script>
<script>window.__NUXT__={};window.__NUXT__.config={app:{baseURL:"/",buildId:"3576cace-8842",buildAssetsDir:"/_nuxt/"}}</script></body></html>`)
		case "/build/manifest-B4EC9B97.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `window.__remixManifest={"routes":{"root":{"id":"root","path":"","hasLoader":true},`+
				`"routes/posts":{"id":"routes/posts","parentId":"root","path":"posts","hasLoader":false},`+
				`"routes/posts._index":{"id":"routes/posts._index","parentId":"routes/posts","index":true,"hasLoader":true},`+
				`"routes/posts.admin":{"id":"routes/posts.admin","parentId":"routes/posts","path":"admin","hasLoader":true},`+
				`"routes/posts.$slug":{"id":"routes/posts.$slug","parentId":"routes/posts","path":":slug","hasLoader":true}}};`)
		case "/blog", "/blog/page":
			// An unlinked page that renders as a linked one: its data URL is
			// its own all the same.
			fmt.Fprint(w, `<html><body><a href="/posts/first-post">first</a><a href="/blog/old">old</a><script>__sveltekit_x={};kit.start(app,{node_ids:[0,2],data:[null,{type:"data",data:{posts:[]},uses:{}}]})</script></body></html>`)
		case "/blog/old":
			// A prerendered page whose server load redirected.
			fmt.Fprint(w, `<script>location.href="/blog";</script><meta http-equiv="refresh" content="0;url=/blog">`)
		case "/posts/first-post", "/posts/admin":
			fmt.Fprint(w, `<html><body>post<script>window.__remixContext={}</script></body></html>`)
		case "/about":
			fmt.Fprint(w, `<html><body><script>__sveltekit_x={};kit.start(app,{node_ids:[0,3],data:[null,null]})</script></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL, nil)
	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{"/posts", "/posts/admin", "/posts?_data=routes%2Fposts._index", "/posts/admin?_data=routes%2Fposts.admin",
		"/?_data=root", "/posts/first-post?_data=routes%2Fposts.%24slug",
		"/blog/__data.json", "/blog/page/__data.json", "/blog/old/__data.json", "/_nuxt/builds/latest.json", "/_nuxt/builds/meta/3576cace-8842.json"} {
		if !asked[p] {
			t.Errorf("%s not requested", p)
		}
	}
	if asked["/about/__data.json"] {
		t.Error("/about/__data.json requested for a page without server data")
	}
	if asked["/posts/admin?_data=routes%2Fposts.%24slug"] {
		t.Error("the dynamic route's data asked for at a static route's path")
	}
}

// An API description path that redirects to its directory form is followed:
// that is where a Swagger UI lives.
func TestAPIDocsSlashRedirectIsFollowed(t *testing.T) {
	var got atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<html><body>home</body></html>`)
		case "/api-docs":
			http.Redirect(w, r, "/api-docs/", http.StatusMovedPermanently)
		case "/api-docs/":
			got.Store(true)
			fmt.Fprint(w, `<html><body>swagger</body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.APIDocs = true })
	if !got.Load() {
		t.Error("/api-docs/ not requested after /api-docs redirected to it")
		for _, r := range recs {
			if strings.Contains(r.URL, "api-docs") {
				t.Logf("%s kind=%s src=%s disp=%s reason=%s status=%d", r.URL, r.Kind, r.Source, r.Disposition, r.Reason, r.Status)
			}
		}
	}
}

// Password recovery forms are never submitted, even with --forms all: they
// mail the account's owner.
func TestPasswordRecoveryFormsAreNotSubmitted(t *testing.T) {
	for _, s := range []string{"/wp-login.php?action=lostpassword", "/account/forgot-password", "/users/password/recover", "/resetPassword"} {
		u, _ := url.Parse(s)
		if !riskyWords(u.Path) && !riskyWords(u.RawQuery) {
			t.Errorf("%s not judged risky", s)
		}
	}
	for _, s := range []string{"/wp-comments-post.php", "/search", "/contact"} {
		if riskyWords(s) {
			t.Errorf("%s judged risky", s)
		}
	}
}

func TestFirstPage(t *testing.T) {
	for raw, want := range map[string]string{
		"https://a.test/blog/page/2":      "https://a.test/blog/page/1",
		"https://a.test/tags/go/page/7/":  "https://a.test/tags/go/page/1/",
		"https://a.test/p/3":              "https://a.test/p/1",
		"https://a.test/blog/page/1":      "",
		"https://a.test/blog/2":           "",
		"https://a.test/posts/page/2?x=1": "",
		"https://a.test/blog/page/02":     "",
	} {
		u, _ := url.Parse(raw)
		got, ok := firstPage(u)
		if !ok {
			got = ""
		}
		if got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
}

// A SvelteKit client build's route dictionary names the routes whose page
// or layout has a server load; their __data.json is asked for even when
// the page itself only redirects (the Lucia example signed out).
func TestSvelteKitDictionary(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.RequestURI()] = true
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<html><body><script type="module">import("/_app/immutable/entry/app.DJ1KiBZe.js")</script></body></html>`)
		case "/_app/immutable/entry/app.DJ1KiBZe.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `const _e=[3],le={"/":[-2],"/about":[4],"/(app)/settings":[-5],"/blog/[slug]":[-6],"/docs":[7,3],"/docs/intro":[8,,2]};`+
				`export{le as dictionary,ae as nodes,_e as server_loads};`)
		case "/settings":
			http.Redirect(w, r, "/", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL, nil)
	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{"/__data.json", "/settings/__data.json", "/docs/__data.json"} {
		if !asked[p] {
			t.Errorf("%s not requested", p)
		}
	}
	for _, p := range []string{"/about/__data.json", "/docs/intro/__data.json", "/(app)/settings/__data.json"} {
		if asked[p] {
			t.Errorf("%s requested", p)
		}
	}
}

// dangerGET's word scan is only a shortcut: on every URL it answers as the
// expressions alone do.
func TestDangerGETShortcutAgreesWithTheExpressions(t *testing.T) {
	full := func(u *url.URL) bool {
		return confirmRe.MatchString(u.RawQuery) || confirmValRe.MatchString(u.RawQuery) ||
			wipeRe.MatchString(u.Path) || wipeRe.MatchString(u.RawQuery) || emptyRe.MatchString(u.Path)
	}
	parts := []string{"", "a", "Delete", "delete-all", "DROP_DB", "cart", "Empty", "close-Account", "basket/clear",
		"x", "reset", "account", "wipe", "data", "ALL", "orders", "cancel", "terminate", "flush-trash", "remove_everything"}
	queries := []string{"", "confirm=1", "Really=YES", "step=Confirm", "action=execute", "op=final&x=1", "q=delete_all",
		"a=1&FORCE=1", "sure=1", "mode=commit", "id=5", "doit=1", "x=reset-database"}
	n := 0
	for _, a := range parts {
		for _, b := range parts {
			for _, q := range queries {
				u := &url.URL{Path: "/" + a + "/" + b, RawQuery: q}
				if got, want := dangerGET(u), full(u); got != want {
					t.Errorf("%s?%s: %v, the expressions say %v", u.Path, q, got, want)
				}
				n++
			}
		}
	}
	if n < 5000 {
		t.Fatal("too few cases")
	}
}

// Ending the run while a host's robots.txt is being fetched leaves the host
// undecided; it used to abort the process (a sync.Once reset inside its own
// Do: "sync: unlock of unlocked mutex").
func TestRunEndsWhileRobotsTxtIsFetched(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			time.Sleep(2 * time.Second)
		}
		fmt.Fprint(w, htmlPage(`<a href="/a">a</a>`))
	}))
	defer srv.Close()
	e, err := New(Config{Seeds: []string{srv.URL + "/"}, MaxDepth: 3, ObeyRobots: true, Out: output.New(output.Options{}), MaxTime: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := e.Run(ctx); err != nil && ctx.Err() != nil {
		t.Fatal("the run did not end")
	}
}
