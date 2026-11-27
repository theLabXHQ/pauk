package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/scope"
)

// terravia.uz: the sitemap names the bare host, and each page there is
// sent with a 308 to the same path on www. After a few such redirects the
// pages are asked for at the other host directly, and all are found.
func TestHostThatSendsEveryPageElsewhere(t *testing.T) {
	var front reqLog
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/p/") {
			fmt.Fprint(w, htmlPage("<h1>"+r.URL.Path+"</h1>"))
			return
		}
		http.NotFound(w, r)
	}))
	defer target.Close()
	frontSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		front.note(r)
		if r.URL.Path == "/" {
			var b strings.Builder
			for i := 0; i < 30; i++ {
				fmt.Fprintf(&b, `<a href="/p/%d">%d</a>`, i, i)
			}
			fmt.Fprint(w, htmlPage(b.String()))
			return
		}
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusPermanentRedirect)
	}))
	defer frontSrv.Close()
	recs, _ := crawl(t, frontSrv.URL+"/", func(c *Config) {
		c.KnownFiles, c.Soft404, c.Scope, c.AllowPrivate = false, false, scope.Host, true
		c.Concurrency, c.PerHostConc = 1, 1
	})
	got := byPath(recs, target.URL)
	for i := 0; i < 30; i++ {
		if r := got[fmt.Sprintf("/p/%d", i)]; r.Status != 200 {
			t.Errorf("/p/%d not fetched at the other host", i)
		}
	}
	n := 0
	for _, k := range front.seen {
		if strings.HasPrefix(k, "GET /p/") {
			n++
		}
	}
	if n > 6 {
		t.Errorf("%d pages asked for at the host that sends them elsewhere; want a few", n)
	}
}

// http:// links to a site that answers each with a 301 to https:// on the
// same host are learned as an alias of the https:// host.
func TestHTTPLinksToAnHTTPSSite(t *testing.T) {
	e, err := New(Config{Seeds: []string{"https://shop.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		u, _ := url.Parse(fmt.Sprintf("http://shop.test/p/%d", i))
		j := &job{u: u, cand: discover.Candidate{Kind: discover.KindLink, Source: "html", Conf: discover.Declared}}
		e.aliasSeen(j, 301, fmt.Sprintf("https://shop.test/p/%d", i))
	}
	if s := e.aliases["http://shop.test"]; !s.on() || s.to != "https://shop.test" {
		t.Fatalf("http -> https on one host not learned: %+v", s)
	}
}
