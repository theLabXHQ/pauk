package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// www.weber.com: every page of its Chinese section redirects to one shop on
// another site. After a few, the rest of the section is listed, not asked
// for; the pages of another section, and a section whose pages redirect
// each to its own place (http to https here: a final slash), are all asked.
func TestSectionThatRedirectsToOnePlace(t *testing.T) {
	var cn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/":
			var b strings.Builder
			for i := 0; i < 40; i++ {
				fmt.Fprintf(&b, `<a href="/CN/zh/p%d.html">c</a><a href="/US/en/p%d.html">u</a><a href="/DE/de/p%d">d</a>`, i, i, i)
			}
			fmt.Fprint(w, htmlPage(b.String()))
		case strings.HasPrefix(p, "/CN/zh/"):
			cn.Add(1)
			http.Redirect(w, r, "https://shop.example.net/", http.StatusMovedPermanently)
		case strings.HasPrefix(p, "/DE/de/") && !strings.HasSuffix(p, "/"):
			http.Redirect(w, r, p+"/", http.StatusMovedPermanently)
		case strings.HasPrefix(p, "/US/en/"), strings.HasPrefix(p, "/DE/de/"):
			fmt.Fprint(w, htmlPage("<h1>"+p+"</h1>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false; c.Soft404 = false; c.Concurrency, c.PerHostConc = 1, 1 })
	got := byPath(recs, srv.URL)
	for i := 0; i < 40; i++ {
		if r := got[fmt.Sprintf("/US/en/p%d.html", i)]; r.Status != 200 {
			t.Errorf("/US/en/p%d.html not fetched", i)
		}
		if r := got[fmt.Sprintf("/DE/de/p%d/", i)]; r.Status != 200 {
			t.Errorf("/DE/de/p%d/ not fetched", i)
		}
	}
	if n := cn.Load(); n > 8 {
		t.Errorf("%d of 40 pages of the section that redirects to one place asked for; want about 5", n)
	}
}
