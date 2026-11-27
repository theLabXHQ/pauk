package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/scope"
)

// A sitemap index on the seed names sub-sitemaps on another host (a CDN), as
// kaspi.kz/shop/sitemap.xml names 677 sitemaps under resources.cdn-kaspi.kz
// that together list the shop's own kaspi.kz pages. The off-host sub-sitemaps
// are fetched although they are out of scope, because they describe the
// in-scope site; the pages they name are crawled, and the sub-sitemaps' own
// host gets no page crawled on it.
func TestOffHostSitemapIndexIsFollowed(t *testing.T) {
	// The CDN host: a different origin, so out of scope under Origin mode.
	// It serves one sub-sitemap listing pages that live back on the seed.
	var seedURL string
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sub.xml" {
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 0; i < 8; i++ {
				fmt.Fprintf(w, "<url><loc>%s/p/%d</loc></url>", seedURL, i)
			}
			fmt.Fprint(w, `</urlset>`)
			return
		}
		// A page on the CDN host must never be crawled (out of scope).
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>cdn page</body></html>")
	}))
	defer cdn.Close()

	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><sitemap><loc>%s/sub.xml</loc></sitemap></sitemapindex>`, cdn.URL)
		case strings.HasPrefix(r.URL.Path, "/p/"):
			fmt.Fprintf(w, "<html><body><p>page %s</p></body></html>", r.URL.Path)
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html><body>home</body></html>")
		}
	}))
	defer seed.Close()
	seedURL = seed.URL

	// Origin scope: the CDN server is a different origin, so its pages are
	// out of scope; only its sub-sitemap should be fetched.
	// AllowPrivate: both httptest servers are on loopback; a discovered
	// loopback target is otherwise blocked as an SSRF guard (in production the
	// CDN host resolves to a public address and is fetched normally).
	recs, _ := crawl(t, seed.URL+"/", func(c *Config) {
		c.Scope = scope.Origin
		c.Concurrency = 4
		c.PerHostConc = 4
		c.AllowPrivate = true
	})
	pages, subFetched, cdnPage := 0, false, false
	for _, r := range recs {
		switch {
		case strings.Contains(r.URL, "/p/") && r.Disposition == output.Fetched && r.Status == 200:
			pages++
		case strings.HasSuffix(r.URL, "/sub.xml") && r.Disposition == output.Fetched && r.Status == 200:
			subFetched = true
		case strings.HasPrefix(r.URL, cdn.URL) && !strings.HasSuffix(r.URL, "/sub.xml") && r.Disposition == output.Fetched:
			cdnPage = true
		}
	}
	if !subFetched {
		t.Error("the off-host sub-sitemap was not fetched")
	}
	if pages != 8 {
		t.Errorf("%d of 8 pages named by the off-host sub-sitemap were crawled (want 8)", pages)
	}
	if cdnPage {
		t.Error("a page on the out-of-scope CDN host was crawled; only its sitemap should be")
	}
}
