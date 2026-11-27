package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// docs.npmjs.com: every page is linked without its final slash and
// answered with a 301 to the slashed path. After a few such redirects the
// links are asked for with the slash directly, and every page is found.
func TestHostThatAddsSlashes(t *testing.T) {
	var log reqLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		p := r.URL.Path
		switch {
		case p == "/":
			var b strings.Builder
			for i := 0; i < 30; i++ {
				fmt.Fprintf(&b, `<a href="/page-%d">%d</a>`, i, i)
			}
			fmt.Fprint(w, htmlPage(b.String()))
		case strings.HasPrefix(p, "/page-") && !strings.HasSuffix(p, "/"):
			http.Redirect(w, r, p+"/", http.StatusMovedPermanently)
		case strings.HasPrefix(p, "/page-"):
			fmt.Fprint(w, htmlPage("<p>"+p+"</p>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Soft404 = false; c.Concurrency, c.PerHostConc = 1, 1 })
	got := byPath(recs, srv.URL)
	for i := 0; i < 30; i++ {
		if r := got[fmt.Sprintf("/page-%d/", i)]; r.Status != 200 {
			t.Errorf("/page-%d/ not fetched: %+v", i, r)
		}
	}
	redirects := 0
	for _, k := range log.seen {
		if strings.HasPrefix(k, "GET /page-") && !strings.HasSuffix(k, "/") {
			redirects++
		}
	}
	if redirects > 6 {
		t.Errorf("%d requests answered with a redirect, want a few before the rule", redirects)
	}
}

// A host where some pages redirect to a slash and others are served as
// written: the slash is not added where it finds nothing, and no page is
// lost.
func TestSlashRuleBacksOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/":
			var b strings.Builder
			for i := 0; i < 4; i++ {
				fmt.Fprintf(&b, `<a href="/dir-%d">d</a>`, i)
			}
			for i := 0; i < 20; i++ {
				fmt.Fprintf(&b, `<a href="/file-%d">f</a>`, i)
			}
			fmt.Fprint(w, htmlPage(b.String()))
		case strings.HasPrefix(p, "/dir-") && !strings.HasSuffix(p, "/"):
			http.Redirect(w, r, p+"/", http.StatusMovedPermanently)
		case strings.HasPrefix(p, "/dir-"), strings.HasPrefix(p, "/file-") && !strings.HasSuffix(p, "/"):
			fmt.Fprint(w, htmlPage("<p>"+p+"</p>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Soft404 = false; c.Concurrency, c.PerHostConc = 1, 1 })
	got := byPath(recs, srv.URL)
	for i := 0; i < 20; i++ {
		if r := got[fmt.Sprintf("/file-%d", i)]; r.Status != 200 {
			t.Errorf("/file-%d lost: %+v", i, r)
		}
	}
}

func TestSlashable(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://a.test/tag/ui":              true,
		"https://a.test/jquery.inputmask":    true,
		"https://a.test/handsontable/0.9.16": true,
		"https://a.test/":                    false,
		"https://a.test/docs/":               false,
		"https://a.test/app.js":              false,
		"https://a.test/index.php":           false,
		"https://a.test/logo.png":            false,
		"https://a.test/search?q=1":          false,
	} {
		u, _ := url.Parse(raw)
		if got := slashable(u); got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}

// developer.mozilla.org: pages linked with a final slash are redirected to
// the path without it. After a few such redirects the links are asked for
// without the slash directly, and every page is found.
func TestHostThatStripsSlashes(t *testing.T) {
	var log reqLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		p := r.URL.Path
		switch {
		case p == "/":
			var b strings.Builder
			for i := 0; i < 30; i++ {
				fmt.Fprintf(&b, `<a href="/doc-%d/">%d</a>`, i, i)
			}
			fmt.Fprint(w, htmlPage(b.String()))
		case strings.HasPrefix(p, "/doc-") && strings.HasSuffix(p, "/"):
			http.Redirect(w, r, strings.TrimSuffix(p, "/"), http.StatusMovedPermanently)
		case strings.HasPrefix(p, "/doc-"):
			fmt.Fprint(w, htmlPage("<p>"+p+"</p>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Soft404 = false; c.Concurrency, c.PerHostConc = 1, 1 })
	got := byPath(recs, srv.URL)
	for i := 0; i < 30; i++ {
		if r := got[fmt.Sprintf("/doc-%d", i)]; r.Status != 200 {
			t.Errorf("/doc-%d not fetched: %+v", i, r)
		}
	}
	redirects := 0
	for _, k := range log.seen {
		if strings.HasPrefix(k, "GET /doc-") && strings.HasSuffix(k, "/") {
			redirects++
		}
	}
	if redirects > 6 {
		t.Errorf("%d requests answered with a redirect, want a few before the rule", redirects)
	}
}

func TestStrippable(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://a.test/docs/x/": true,
		"https://a.test/":        false,
		"https://a.test/docs/x":  false,
		"https://a.test/d/?q=1":  false,
	} {
		u, _ := url.Parse(raw)
		if got := strippable(u); got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}

// A guess read from a script's strings is not rewritten: it may not exist.
func TestSlashRuleLeavesGuessesAlone(t *testing.T) {
	u, _ := url.Parse("https://a.test/uswds-core/src/js/events/")
	declared := &job{u: u, cand: discover.Candidate{Kind: discover.KindLink, Source: "html", Conf: discover.Declared}}
	guess := &job{u: u, cand: discover.Candidate{Kind: discover.KindLink, Source: "js", Conf: discover.Inferred}}
	if !slashJob(declared) || slashJob(guess) {
		t.Errorf("declared link %v, guess %v; want true, false", slashJob(declared), slashJob(guess))
	}
}

// MDN: each live sample's iframe names its own page with a final slash in
// data-live-path. That guess is not asked for; a link to the same twin is.
func TestGuessThatIsItsOwnPageButForASlash(t *testing.T) {
	var log reqLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/docs/cheatsheet">c</a><a href="/blog">b</a>`))
		case "/docs/cheatsheet":
			fmt.Fprint(w, htmlPage(`<iframe src="about:blank" data-live-path="/docs/cheatsheet/" data-live-id="a"></iframe>`))
		case "/docs/cheatsheet/":
			http.Redirect(w, r, "/docs/cheatsheet", http.StatusMovedPermanently)
		case "/blog":
			fmt.Fprint(w, htmlPage(`<a href="/blog/">all posts</a>`))
		case "/blog/":
			fmt.Fprint(w, htmlPage("posts"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false; c.Soft404 = false })
	if n := log.count("GET /docs/cheatsheet/"); n != 0 {
		t.Errorf("the page's own path with a slash, from data-live-path, asked for %d times", n)
	}
	if log.count("GET /blog/") != 1 {
		t.Error("a link the site states to its slash twin was not followed")
	}
}
