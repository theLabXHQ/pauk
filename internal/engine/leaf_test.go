package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// developer.mozilla.org: every page links its own contributors.txt, which
// names nothing new. After a sample they are listed and not requested; the
// pages themselves are all fetched. A file of one name that does name new
// URLs (an index.txt listing pages) is fetched every time.
func TestSameFileUnderEveryPage(t *testing.T) {
	var contrib, index atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/":
			var b strings.Builder
			for i := 0; i < 80; i++ {
				fmt.Fprintf(&b, `<a href="/docs/p%d/">p</a>`, i)
			}
			fmt.Fprint(w, htmlPage(b.String()))
		case strings.HasSuffix(p, "/contributors.txt"):
			contrib.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			// As on MDN: each names its own history, on another site.
			fmt.Fprintf(w, "# Contributors by commit history\nhttps://github.com/mdn/content/commits/main/files%s\n\nAlice\nBob\n", p)
		case strings.HasSuffix(p, "/index.txt"):
			index.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprintf(w, "%s://%s%sextra.html\n", "http", r.Host, strings.TrimSuffix(p, "index.txt"))
		case strings.HasPrefix(p, "/docs/") && strings.HasSuffix(p, "/"):
			fmt.Fprint(w, htmlPage(`<h1>`+p+`</h1><p>`+strings.Repeat(p, 40)+`</p><a href="contributors.txt">c</a><a href="index.txt">i</a>`))
		case strings.HasSuffix(p, "/extra.html"):
			fmt.Fprint(w, htmlPage("x"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Soft404 = false })
	got := byPath(recs, srv.URL)
	for i := 0; i < 80; i++ {
		if r := got[fmt.Sprintf("/docs/p%d/", i)]; r.Status != 200 {
			t.Errorf("/docs/p%d/ not fetched", i)
		}
		if r := got[fmt.Sprintf("/docs/p%d/contributors.txt", i)]; r.URL == "" || !r.Printable() {
			t.Errorf("/docs/p%d/contributors.txt not listed: %+v", i, r)
		}
	}
	if n := contrib.Load(); n > 28 {
		t.Errorf("%d contributors.txt requested, want about 20", n)
	}
	if n := index.Load(); n != 80 {
		t.Errorf("%d index.txt requested, want 80: they name new pages", n)
	}
}
