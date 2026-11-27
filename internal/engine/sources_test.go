package engine

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/scope"
)

func TestDocumentSourcesBeyondHTML(t *testing.T) {
	var cdnHits sync.Map
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Store(r.URL.Path, r.Header.Get("Authorization"))
		if r.URL.Path == "/static/app.js" {
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `fetch("/api/from-cdn-bundle"); var other = "/cdn-only/page.html";`)
			return
		}
		fmt.Fprint(w, htmlPage(`<a href="/cdn-only/deeper.html">x</a>`))
	}))
	defer cdn.Close()

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	mux := http.NewServeMux()
	var host string
	ok := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, htmlPage(body)) })
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, htmlPage(`<h1>Not found</h1><nav><a href="/from-404-nav.html">only linked from the error page</a></nav>`))
			return
		}
		fmt.Fprint(w, htmlPage(`<link rel="alternate" type="application/rss+xml" href="/feed.xml">
<a href="/openapi.json">api</a> <a href="/list.txt">list</a> <a href="#/client/route">route</a>
<a href="/docs/guide/intro.html;jsessionid=AAA111">intro</a> <a href="/docs/guide/intro.html;jsessionid=BBB222">intro again</a>
<a href="/missing-page">broken</a>
<script src="`+cdn.URL+`/static/app.js"></script>`))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "User-agent: *\nSitemap: /sitemap.xml.gz\n")
	})
	mux.HandleFunc("/sitemap.xml.gz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Write(gz.Bytes())
	})
	mux.HandleFunc("/feed.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss><channel><item><link>http://`+host+`/from-feed.html</link></item>
<item><enclosure url="/from-enclosure.html"/></item></channel></rss>`)
	})
	mux.HandleFunc("/openapi.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"openapi":"3.0.0","servers":[{"url":"/api/v3"}],"paths":{
"/pets":{"get":{"parameters":[{"name":"limit","in":"query"}]},"post":{"requestBody":{"content":{"application/json":{"schema":{"properties":{"name":{},"tag":{}}}}}}}},
"/pets/{petId}":{"delete":{"parameters":[{"name":"X-Api-Key","in":"header"}]}}}}`)
	})
	mux.HandleFunc("/list.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "see http://"+host+"/from-text.html.\n/from-text-path.html\n")
	})
	mux.HandleFunc("/api/v3/pets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("/api/from-cdn-bundle", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("/docs/guide/intro.html", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, htmlPage("intro")) })
	ok("/docs/guide/", `<a href="/docs/guide/only-in-listing.html">l</a>`)
	for _, p := range []string{"/from-sitemap.html", "/from-feed.html", "/from-enclosure.html", "/from-text.html", "/from-text-path.html",
		"/from-404-nav.html", "/docs/guide/only-in-listing.html", "/docs/"} {
		ok(p, "<p>"+p+"</p>")
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()
	host = strings.TrimPrefix(srv.URL, "http://")
	zw.Write([]byte(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>` + srv.URL + `/from-sitemap.html</loc></url></urlset>`))
	zw.Close()

	recs, _ := crawl(t, srv.URL, func(c *Config) {
		c.AllowPrivate = true // the other host is another loopback port here; in the field it is a public CDN
		c.Scope = scope.Host
		c.Include = []string{`^` + srv.URL + `/`} // the two servers share 127.0.0.1; keep them apart by port
		c.Scope = scope.Origin
		c.Include = nil
		c.Climb = true
		c.Headers = http.Header{"Authorization": {"Bearer secret"}}
	})
	got := map[string]output.Record{}
	listed := map[string]bool{}
	intro := 0
	for _, r := range recs {
		if r.Type != "url" {
			continue
		}
		k := strings.TrimPrefix(r.URL, srv.URL)
		if r.Method != "" {
			k = r.Method + " " + k
		}
		if strings.HasPrefix(k, "/docs/guide/intro.html") && r.Disposition == output.Fetched {
			intro++
		}
		if _, dup := got[k]; !dup || r.Disposition == output.Fetched {
			got[k] = r
		}
		if r.Printable() {
			listed[k] = true
		}
	}
	for _, u := range []string{"/from-sitemap.html", "/from-feed.html", "/from-enclosure.html", "/from-text.html", "/from-text-path.html",
		"/from-404-nav.html", "/api/v3/pets", "/api/from-cdn-bundle", "/docs/guide/only-in-listing.html"} {
		if got[u].Status != 200 {
			t.Errorf("%s: not fetched (%+v)", u, got[u].Disposition)
		}
	}
	if r := got["POST /api/v3/pets"]; r.Disposition != output.Method || len(r.BodyKeys) != 2 || !r.Printable() {
		t.Errorf("POST /api/v3/pets from the OpenAPI document: %+v", r)
	}
	if r := got["DELETE /api/v3/pets/{petId}"]; r.Disposition != output.Template || len(r.HeaderNames) != 1 {
		t.Errorf("DELETE /api/v3/pets/{petId} from the OpenAPI document: %+v", r)
	}
	if _, wrong := got["/pets"]; wrong {
		t.Error("an OpenAPI path was requested without the server base path")
	}
	if r := got["/#/client/route"]; r.Disposition != output.Route || !r.Printable() {
		t.Errorf("hash route in static HTML: %+v", r)
	}
	if intro != 1 {
		t.Errorf("the page under two session ids was fetched %d times", intro)
	}
	// The script on the other host was analysed, without credentials, and
	// nothing else there was requested.
	auth, fetched := cdnHits.Load("/static/app.js")
	if !fetched {
		t.Error("the script on the other host was not fetched")
	} else if auth != "" {
		t.Errorf("credentials were sent to the other host: %q", auth)
	}
	cdnHits.Range(func(k, _ any) bool {
		if k != "/static/app.js" {
			t.Errorf("%s was requested on the out-of-scope host", k)
		}
		return true
	})
	for k := range listed {
		if strings.HasPrefix(k, cdn.URL) {
			t.Errorf("%s on the out-of-scope host is listed", k)
		}
	}
}

func TestSeedRedirectWidensHostScope(t *testing.T) {
	var target *httptest.Server
	target = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/inside.html">in</a>`))
		case "/inside.html":
			fmt.Fprint(w, htmlPage("in"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer target.Close()
	// Same host (127.0.0.1), another port: another origin of the same site.
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/", http.StatusMovedPermanently)
	}))
	defer front.Close()
	recs, _ := crawl(t, front.URL, func(c *Config) { c.Scope = scope.Origin; c.KnownFiles = false })
	found := false
	for _, r := range recs {
		if r.URL == target.URL+"/inside.html" && r.Status == 200 {
			found = true
		}
	}
	if !found {
		t.Error("a seed that redirects to another origin of the same site ended the crawl")
	}
}

// With GuessMaps a bundle that names no source map is still asked for one,
// and the browser header profile changes what a request carries.
func TestGuessedSourceMapAndHeaderProfile(t *testing.T) {
	var mu sync.Mutex
	var uas, modes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uas = append(uas, r.UserAgent())
		modes = append(modes, r.Header.Get("Sec-Fetch-Mode"))
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<script src="/static/app.min.js"></script>`))
		case "/static/app.min.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `var a=1;`)
		case "/static/app.min.js.map":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"version":3,"sources":["src/api.js"],"sourcesContent":["export const load = () => fetch('/api/only-in-the-map');"],"mappings":""}`)
		case "/api/only-in-the-map":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.NoGuessMaps = true })
	if byPath(recs, srv.URL)["/api/only-in-the-map"].Disposition != "" {
		t.Fatal("the map was guessed although turned off")
	}
	mu.Lock()
	if len(modes) == 0 || modes[0] != "" || !strings.Contains(uas[0], "pauk") {
		t.Errorf("default headers: UA %q, Sec-Fetch-Mode %q", uas[0], modes[0])
	}
	uas, modes = nil, nil
	mu.Unlock()
	recs, _ = crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.HeaderProfile = "browser" })
	if byPath(recs, srv.URL)["/api/only-in-the-map"].Status != 200 {
		t.Errorf("the endpoint named only in the guessed map was not found: %+v", byPath(recs, srv.URL)["/api/only-in-the-map"])
	}
	mu.Lock()
	defer mu.Unlock()
	if modes[0] != "navigate" || !strings.Contains(uas[0], "Chrome/") {
		t.Errorf("browser profile: UA %q, Sec-Fetch-Mode %q", uas[0], modes[0])
	}
}

// In an original source taken from a source map, module imports name files
// of the source tree (404 on the site); calls to the API are still read.
func TestSourceMapImportsAreNotSiteURLs(t *testing.T) {
	var asked sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.URL.Path, true)
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<script src="/assets/app.js"></script>`))
		case "/assets/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, "var a=1;\n//# sourceMappingURL=app.js.map")
		case "/assets/app.js.map":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"version":3,"sources":["../src/main.ts"],"sourcesContent":["import { rule } from './rules/KnownDirectivesRule.mjs';\nconst lazy = () => import('./pages/Admin.vue');\nexport const load = () => fetch('/api/from-the-map');"],"mappings":""}`)
		case "/api/from-the-map":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	got := byPath(recs, srv.URL)
	if got["/api/from-the-map"].Status != 200 {
		t.Errorf("the API call in the map was not followed: %+v", got["/api/from-the-map"])
	}
	for _, p := range []string{"/assets/rules/KnownDirectivesRule.mjs", "/assets/pages/Admin.vue"} {
		if _, ok := asked.Load(p); ok || got[p].Disposition != "" {
			t.Errorf("%s, an import of the source tree, was taken as a URL of the site", p)
		}
	}
}

// A source map served as JavaScript is read as a map: the files it lists
// are not URLs of the site, no map is guessed for it, and in its sources a
// relative bare string names a file of the source tree, while an API call
// is kept.
func TestSourceMapServedAsJavaScript(t *testing.T) {
	var asked sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.URL.Path, true)
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<script src="/lw/livewire.min.js"></script>`))
		case "/lw/livewire.min.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, "var a=1;\n//# sourceMappingURL=livewire.min.js.map")
		case "/lw/livewire.min.js.map":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `{"version":3,"sources":["../js/utils.js","../js/request/index.js"],"sourcesContent":["const helper = './features/supportEntangle.js';\nexport const go = () => fetch('/api/from-the-map');"],"mappings":"AAAA"}`)
		case "/api/from-the-map":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	got := byPath(recs, srv.URL)
	if got["/api/from-the-map"].Status != 200 {
		t.Errorf("the API call in the map was not followed: %+v", got["/api/from-the-map"])
	}
	for _, p := range []string{"/js/utils.js", "/js/request/index.js", "/lw/features/supportEntangle.js", "/features/supportEntangle.js", "/lw/livewire.min.js.map.map"} {
		if _, ok := asked.Load(p); ok {
			t.Errorf("%s was requested", p)
		}
	}
}

// Bare strings of another site's script are not paths of this site, and
// under a budget each script's strings are judged on their own: a library
// whose strings all miss is stopped, though another script's answer.
func TestScriptStringsAreJudgedPerScriptAndSite(t *testing.T) {
	var asked sync.Map
	var port string
	var lib strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&lib, "var s%d = '/lib-word-%d/x';\n", i, i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.Host[:strings.IndexByte(r.Host, ':')]+r.URL.Path, true)
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, htmlPage(`<script src="/app.js"></script><script src="/lib.js"></script><script src="http://localhost:`+port+`/vendor/tag.js"></script>`))
		case r.URL.Path == "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, "var a='/good-1/x', b='/good-2/x', c='/good-3/x';")
		case r.URL.Path == "/lib.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, lib.String())
		case r.URL.Path == "/vendor/tag.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, "var v='/g/collect/x';")
		case strings.HasPrefix(r.URL.Path, "/good-"):
			fmt.Fprint(w, htmlPage("<p>ok</p>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	port = srv.URL[strings.LastIndexByte(srv.URL, ':')+1:]
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.MaxRequests = 400; c.Concurrency = 2 })
	for i := 1; i <= 3; i++ {
		if _, ok := asked.Load(fmt.Sprintf("127.0.0.1/good-%d/x", i)); !ok {
			t.Errorf("/good-%d/x of the site's own script was not requested", i)
		}
	}
	if _, ok := asked.Load("localhost/vendor/tag.js"); !ok {
		t.Skip("the other site's script was not fetched; nothing to judge")
	}
	if _, ok := asked.Load("127.0.0.1/g/collect/x"); ok {
		t.Error("a bare string of another site's script was requested on this site")
	}
	n := 0
	for i := 0; i < 40; i++ {
		if _, ok := asked.Load(fmt.Sprintf("127.0.0.1/lib-word-%d/x", i)); ok {
			n++
		}
	}
	if n > 12 {
		t.Errorf("%d of the library's 40 missing strings were requested; want it stopped after about 10", n)
	}
}

// www.olympus-lifescience.com: its robots.txt redirects to the new site's
// /en/ before the seed's own redirect (to /en/…, then /en/) widens the scope.
// The target met out of scope first is fetched once the scope takes it in.
func TestRedirectTargetMetBeforeTheSeedMoved(t *testing.T) {
	var got atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/en/":
			got.Store(true)
			fmt.Fprint(w, htmlPage("new site"))
		case "/en/life":
			http.Redirect(w, r, "/en/", http.StatusMovedPermanently)
		default:
			http.NotFound(w, r)
		}
	}))
	defer target.Close()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			time.Sleep(300 * time.Millisecond) // the known files are answered first
			http.Redirect(w, r, target.URL+"/en/life", http.StatusMovedPermanently)
			return
		}
		http.Redirect(w, r, target.URL+"/en/", http.StatusMovedPermanently)
	}))
	defer front.Close()
	crawl(t, front.URL+"/", func(c *Config) { c.Scope = scope.Origin })
	if !got.Load() {
		t.Error("the new site's /en/, met out of scope before the seed moved there, was not fetched")
	}
}

// www.ebay.com: every page names its own CSP report endpoint (a report id
// in the query). Browsers POST there; the endpoint is listed, and asked for
// with GET once for its shape, not once per page.
func TestCSPReportEndpointIsNotAskedPerPage(t *testing.T) {
	var reports atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/csp-report/home":
			reports.Add(1)
			http.Redirect(w, r, "/", http.StatusFound)
		case r.URL.Path == "/" || strings.HasPrefix(r.URL.Path, "/p/"):
			w.Header().Set("Content-Security-Policy", fmt.Sprintf("default-src 'self'; report-uri /csp-report/home?id=%d", time.Now().UnixNano()))
			var b strings.Builder
			if r.URL.Path == "/" {
				for i := 0; i < 30; i++ {
					fmt.Fprintf(&b, `<a href="/p/%d">%d</a>`, i, i)
				}
			}
			fmt.Fprint(w, htmlPage(r.URL.Path+b.String()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false; c.Soft404 = false })
	if n := reports.Load(); n > 1 {
		t.Errorf("the CSP report endpoint was asked for %d times", n)
	}
	listed := false
	for _, r := range recs {
		if strings.Contains(r.URL, "/csp-report/home") && r.Method == "POST" && r.Printable() {
			listed = true
		}
	}
	if !listed {
		t.Error("the CSP report endpoint was not listed as a POST endpoint")
	}
}
