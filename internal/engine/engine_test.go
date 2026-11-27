package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/bench/bed"
	"github.com/theLabXHQ/pauk/internal/export"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/render"
)

// crawl runs a crawl of srv with cfg adjustments and returns the records.
func crawl(t *testing.T, seed string, mod func(*Config)) ([]output.Record, *Summary) {
	t.Helper()
	var buf bytes.Buffer
	w := output.New(output.Options{JSON: &buf})
	cfg := Config{Seeds: []string{seed}, MaxDepth: 10, KnownFiles: true, FetchInferred: true, Soft404: true, SourceMaps: true, Out: w, ParamCap: 50}
	if mod != nil {
		mod(&cfg)
	}
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), slow*60*time.Second)
	defer cancel()
	sum, err := e.Run(ctx)
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("crawl did not terminate")
	}
	var recs []output.Record
	dec := json.NewDecoder(&buf)
	for dec.More() {
		var r output.Record
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	return recs, sum
}

func TestCrawlBedFindsEveryTechnique(t *testing.T) {
	site := bed.New(200, 1)
	srv := httptest.NewServer(site)
	defer srv.Close()
	recs, sum := crawl(t, srv.URL, nil)

	listed := map[string]bool{}
	for i := range recs {
		if recs[i].Printable() {
			listed[bed.Canonical(strings.TrimPrefix(recs[i].URL, srv.URL))] = true
		}
	}
	missing := map[string]int{}
	for _, e := range site.Inventory() {
		if !listed[bed.Canonical(e.Path)] {
			missing[e.Technique]++
		}
	}
	// js-websocket is a ws:// URL on the same host; the bed lists it by path.
	for _, r := range recs {
		if r.Disposition == output.WebSocket {
			delete(missing, "js-websocket")
		}
	}
	if len(missing) > 0 {
		t.Errorf("techniques with unlisted targets: %v", missing)
	}
	traps := 0
	for u := range listed {
		if bed.IsTrap(u) {
			traps++
		}
	}
	if traps > 12 {
		t.Errorf("%d trap URLs listed as endpoints", traps)
	}
	if sum.Requests > int64(len(site.Inventory()))+60 {
		t.Errorf("%d requests for %d inventory URLs: too many wasted", sum.Requests, len(site.Inventory()))
	}
	// Every discovered URL ends in exactly one record.
	seen := map[string]int{}
	for _, r := range recs {
		if r.Type == "url" {
			seen[r.Method+" "+r.URL]++
		}
	}
	for k, n := range seen {
		if n > 1 {
			t.Errorf("%d records for %s", n, k)
		}
	}
}

func TestNeverLeavesScopeOrFollowsUnsafeRedirects(t *testing.T) {
	var otherHits, internalHits atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		fmt.Fprint(w, "other")
	}))
	defer other.Close()
	// A second loopback port stands in for an internal service: it is the
	// same address as the seed, so the seed exception permits the address,
	// but scope must still refuse it in origin mode.
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
	}))
	defer internal.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `<a href="/redir">r</a><a href="%s/x">out</a><a href="/meta">m</a>
<form method="post" action="/delete"><input name="id"></form><a href="/ok">ok</a>`, other.URL)
	})
	mux.HandleFunc("/redir", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/secret", http.StatusFound)
	})
	mux.HandleFunc("/meta", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	})
	var deletes atomic.Int64
	mux.HandleFunc("/delete", func(w http.ResponseWriter, r *http.Request) { deletes.Add(1) })
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<p>ok</p>") })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	recs, _ := crawl(t, srv.URL, func(c *Config) { c.Scope = "origin"; c.KnownFiles = false })
	if otherHits.Load() != 0 || internalHits.Load() != 0 {
		t.Errorf("out-of-scope requests: other=%d internal=%d", otherHits.Load(), internalHits.Load())
	}
	if deletes.Load() != 0 {
		t.Error("POST form target was requested")
	}
	disp := map[string]string{}
	for _, r := range recs {
		if r.Type == "url" {
			disp[strings.TrimPrefix(r.URL, srv.URL)] = r.Disposition
		}
	}
	if disp["/ok"] != output.Fetched || disp["/delete"] != output.Method {
		t.Errorf("dispositions: %v", disp)
	}
	if disp[internal.URL+"/secret"] != output.OutOfScope || disp["http://169.254.169.254/latest/meta-data/"] != output.OutOfScope {
		t.Errorf("redirect targets not reported as out of scope: %v", disp)
	}
}

func TestGuardBlocksMetadataEvenInScope(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<a href="http://169.254.169.254/latest/">m</a><a href="http://10.255.255.1:9/x">p</a>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) {
		c.Include = []string{`169\.254\.169\.254`, `10\.255\.255\.1`} // scope allows them; the guard must not
		c.KnownFiles, c.Timeout, c.Retries = false, 3*time.Second, 0
	})
	blocked := 0
	for _, r := range recs {
		if r.Disposition == output.Blocked {
			blocked++
		}
	}
	if blocked != 2 {
		t.Errorf("want 2 blocked records, got %d: %+v", blocked, recs)
	}
}

func TestBudgetAndThrottle(t *testing.T) {
	site := bed.New(300, 1)
	srv := httptest.NewServer(site)
	defer srv.Close()
	_, sum := crawl(t, srv.URL, func(c *Config) { c.MaxRequests = 40 })
	if sum.Requests != 40 || sum.Stopped != "budget" {
		t.Errorf("requests=%d stopped=%q, want 40 budget", sum.Requests, sum.Stopped)
	}

	limited := httptest.NewServer(bed.RateLimit(bed.New(60, 1), 40))
	defer limited.Close()
	recs, sum := crawl(t, limited.URL, func(c *Config) { c.Soft404 = false })
	fetched := 0
	for _, r := range recs {
		if r.Disposition == output.Fetched && strings.Contains(r.URL, "/p/") && r.Status == 200 {
			fetched++
		}
	}
	if fetched != 60 {
		t.Errorf("under rate limiting %d of 60 tree pages were fetched (throttles=%d, gave up=%v)",
			fetched, sum.Sched.Throttles, sum.Sched.GaveUp)
	}
}

func TestResumeCompletesAnInterruptedCrawl(t *testing.T) {
	site := bed.New(300, 1)
	srv := httptest.NewServer(site)
	defer srv.Close()
	dir := t.TempDir()
	listed := map[string]bool{}
	add := func(recs []output.Record) {
		for i := range recs {
			if recs[i].Printable() || recs[i].Disposition == output.WebSocket {
				if u, err := url.Parse(recs[i].URL); err == nil {
					listed[bed.Canonical(u.RequestURI())] = true
				}
			}
		}
	}
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.StateDir = dir; c.MaxRequests = 120 })
	add(recs)
	if sum.Stopped != "budget" {
		t.Fatalf("first run stopped=%q", sum.Stopped)
	}
	first := sum.Requests
	recs, sum = crawl(t, srv.URL, func(c *Config) { c.StateDir = dir })
	add(recs)
	if sum.Resumed == 0 {
		t.Error("second run restored nothing from the journal")
	}
	for _, e := range site.Inventory() {
		if !listed[bed.Canonical(e.Path)] {
			t.Errorf("after resume %s (%s) is still unlisted", e.Path, e.Technique)
		}
	}
	// The resumed run must not start over.
	if total := first + sum.Requests; total > int64(len(site.Inventory()))+80 {
		t.Errorf("%d requests across both runs for %d URLs: work was repeated", total, len(site.Inventory()))
	}
	// A third run has nothing left to do.
	_, sum = crawl(t, srv.URL, func(c *Config) { c.StateDir = dir })
	if sum.Requests != 0 {
		t.Errorf("third run made %d requests", sum.Requests)
	}
}

func TestRenderFindsWhatOnlyABrowserCan(t *testing.T) {
	if _, err := render.FindBrowser(); err != nil {
		t.Skip(err)
	}
	site := bed.NewWithOptions(bed.Options{Pages: 20, Seed: 1, SPA: true})
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			posts.Add(1)
		}
		site.ServeHTTP(w, r)
	}))
	defer srv.Close()

	run := func(mode string, noSandbox bool) ([]output.Record, *Summary, error) {
		var buf bytes.Buffer
		w := output.New(output.Options{JSON: &buf})
		e, err := New(Config{Seeds: []string{srv.URL}, MaxDepth: 8, KnownFiles: true, FetchInferred: true, Soft404: true,
			SourceMaps: true, ParamCap: 50, Out: w, Render: mode, Interact: true, NoSandbox: noSandbox})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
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
	recs, sum, err := run("auto", false)
	if err != nil && strings.Contains(err.Error(), "--no-sandbox") {
		t.Logf("sandbox unavailable here, retrying without: %v", err)
		recs, sum, err = run("auto", true)
	}
	if err != nil {
		t.Skipf("browser unavailable: %v", err)
	}
	listed := map[string]bool{}
	for i := range recs {
		if recs[i].Printable() {
			if u, err := url.Parse(recs[i].URL); err == nil {
				listed[bed.Canonical(u.RequestURI())] = true
			}
		}
	}
	for _, e := range site.Inventory() {
		if strings.HasPrefix(e.Technique, "render-") && !listed[bed.Canonical(e.Path)] {
			t.Errorf("%s (%s) not found with rendering on", e.Path, e.Technique)
		}
	}
	if sum.Rendered == 0 || sum.Rendered > 16 {
		t.Errorf("%d pages rendered; rendering should be selective", sum.Rendered)
	}
	if posts.Load() != 0 {
		t.Errorf("%d non-GET requests reached the server", posts.Load())
	}
}

type nopWC struct{ *bytes.Buffer }

func (nopWC) Close() error { return nil }

func TestSeedFileURLsAreCrawledInScopeAndHARRecordsExchanges(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<html><body><a href="/a.html">a</a></body></html>`)
	})
	mux.HandleFunc("/a.html", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html><body>a</body></html>") })
	mux.HandleFunc("/hidden/admin.html", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><a href="/hidden/deeper.html">d</a></body></html>`)
	})
	mux.HandleFunc("/hidden/deeper.html", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html><body>d</body></html>") })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var har bytes.Buffer
	h := export.NewHAR(nopWC{&har}, "pauk", "test", nil, false)
	recs, _ := crawl(t, srv.URL, func(c *Config) {
		c.KnownFiles = false
		c.HAR = h
		c.Extra = []export.Seed{
			{URL: srv.URL + "/hidden/admin.html"},
			{URL: srv.URL + "/hidden/remove", Method: "DELETE"},
			{URL: "http://elsewhere.invalid/x"},
		}
	})
	h.Close()
	got := map[string]string{}
	for _, r := range recs {
		got[strings.TrimPrefix(r.URL, srv.URL)] = r.Disposition
	}
	for u, want := range map[string]string{
		"/hidden/admin.html":         output.Fetched,
		"/hidden/deeper.html":        output.Fetched,
		"/hidden/remove":             output.Method,
		"http://elsewhere.invalid/x": output.OutOfScope,
	} {
		if got[u] != want {
			t.Errorf("%s: disposition %q, want %q", u, got[u], want)
		}
	}
	var doc struct {
		Log struct {
			Entries []struct {
				Request struct{ Method, URL string }
			}
		}
	}
	if err := json.Unmarshal(har.Bytes(), &doc); err != nil {
		t.Fatalf("HAR: %v", err)
	}
	seen := map[string]bool{}
	for _, e := range doc.Log.Entries {
		if e.Request.Method != "GET" && e.Request.Method != "HEAD" {
			t.Errorf("HAR holds a %s request", e.Request.Method)
		}
		seen[strings.TrimPrefix(e.Request.URL, srv.URL)] = true
	}
	if !seen["/hidden/deeper.html"] || !seen["/"] {
		t.Errorf("HAR entries incomplete: %v", seen)
	}
}
