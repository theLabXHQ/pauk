// Package bed implements a deterministic local test site for crawler
// benchmarks. The site has a known inventory of valid URLs, each labelled with
// the discovery technique a crawler needs in order to find it, plus a set of
// traps (infinite calendar, soft-404 area, duplicate-parameter URLs) that a
// good crawler should spend few requests on.
//
// A Site is immutable after New and safe for concurrent use.
package bed

import (
	"bytes"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Entry kinds.
const (
	KindPage  = "page"
	KindAsset = "asset"
	KindAPI   = "api"
)

// Technique labels that are not single-target discovery techniques.
const (
	// TechStructure labels scaffolding: the root, hubs, sub-hubs and the
	// carrier files (robots.txt, sitemaps, app.js, manifest) that techniques
	// hang off. They are valid URLs, so emitting them must not cost precision.
	TechStructure   = "structure"
	TechTree        = "tree"
	TechTrapCal     = "trap-calendar"
	TechSoft404Real = "soft404-real"
	TechDupParams   = "dup-params"
)

// originPlaceholder is replaced with scheme://host of the incoming request in
// resources that must carry absolute URLs (sitemaps).
const originPlaceholder = "{{ORIGIN}}"

// Entry is one valid URL of the site.
type Entry struct {
	// Path is the URL path, plus "?query" if the URL has a query.
	Path string `json:"path"`
	// Technique is the discovery technique required to find the URL.
	Technique string `json:"technique"`
	// Kind is "page", "asset" or "api".
	Kind string `json:"kind"`
	// Host is the virtual host label ("h007") in the multi-host bed, empty
	// elsewhere.
	Host string `json:"host,omitempty"`
}

// resource is a precomputed response.
type resource struct {
	status int
	ctype  string
	body   []byte
	header [][2]string
	// query, when hasQuery is set, is the canonical query the request must
	// carry; any other query yields 404.
	query    string
	hasQuery bool
	// origin marks bodies containing originPlaceholder.
	origin bool
}

// Site is the in-memory test site. It implements http.Handler.
type Site struct {
	pages int
	seed  uint64

	static map[string]*resource // keyed by URL path
	fixed  []Entry              // inventory without the tree
	bufs   sync.Pool
}

// New builds a site with the given number of tree pages (at least 1) and seed.
// The same (pages, seed) always yields the same site.
func New(pages int, seed int64) *Site {
	return NewWithOptions(Options{Pages: pages, Seed: seed})
}

func newSite(pages int, seed int64) *Site {
	if pages < 1 {
		pages = 1
	}
	s := &Site{
		pages:  pages,
		seed:   uint64(seed),
		static: make(map[string]*resource),
	}
	s.bufs.New = func() any {
		b := make([]byte, 0, 1024)
		return &b
	}
	return s
}

// Pages returns the number of tree pages.
func (s *Site) Pages() int { return s.pages }

// IsTrap reports whether path (plus optional ?query) is a trap URL. See the
// package-level IsTrap.
func (s *Site) IsTrap(path string) bool { return IsTrap(path) }

// ServeHTTP implements http.Handler.
func (s *Site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if res, ok := s.static[p]; ok {
		s.serveStatic(w, r, res)
		return
	}
	switch {
	case strings.HasPrefix(p, "/p/"):
		s.serveTree(w, r)
	case p == calPath:
		s.serveCalendar(w, r)
	case p == dupPath:
		s.serveDup(w, r)
	case strings.HasPrefix(p, softPrefix):
		s.serveSoft404(w, r)
	default:
		s.notFound(w, r)
	}
}

func (s *Site) serveStatic(w http.ResponseWriter, r *http.Request, res *resource) {
	if res.hasQuery && canonicalQuery(r.URL.RawQuery) != res.query {
		s.notFound(w, r)
		return
	}
	body := res.body
	if res.origin {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		body = bytes.ReplaceAll(body, []byte(originPlaceholder), []byte(scheme+"://"+r.Host))
	}
	h := w.Header()
	for _, kv := range res.header {
		h.Set(kv[0], kv[1])
	}
	write(w, res.status, res.ctype, body)
}

const (
	ctHTML = "text/html; charset=utf-8"
	ctJSON = "application/json"
	ctJS   = "text/javascript; charset=utf-8"
	ctText = "text/plain; charset=utf-8"
	ctXML  = "application/xml"
)

func write(w http.ResponseWriter, status int, ctype string, body []byte) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// notFound answers 404 with a body that echoes the path, so that no two
// missing paths share an identical body.
func (s *Site) notFound(w http.ResponseWriter, r *http.Request) {
	body := `<!doctype html><html><head><title>404 Not Found</title></head><body><h1>Not Found</h1><p>No resource at <code>` +
		html.EscapeString(r.URL.RequestURI()) + `</code>.</p></body></html>`
	write(w, http.StatusNotFound, ctHTML, []byte(body))
}

// --- tree -------------------------------------------------------------------

// treeFanout is the number of children per tree page.
const treeFanout = 4

// treeIndex parses "/p/{i}.html" and returns i, accepting only the canonical
// decimal spelling of an index below the page count.
func (s *Site) treeIndex(p string) (int, bool) {
	d, ok := strings.CutPrefix(p, "/p/")
	if !ok {
		return 0, false
	}
	d, ok = strings.CutSuffix(d, ".html")
	if !ok || d == "" || len(d) > 18 || (len(d) > 1 && d[0] == '0') {
		return 0, false
	}
	n := 0
	for i := 0; i < len(d); i++ {
		c := d[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, n < s.pages
}

// crossLink returns the k-th seeded pseudo-random cross link of page i.
func (s *Site) crossLink(i, k int) int {
	return int(mix64(s.seed^mix64(uint64(i)*2+uint64(k)+1)) % uint64(s.pages))
}

// mix64 is the splitmix64 finaliser.
func mix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func (s *Site) serveTree(w http.ResponseWriter, r *http.Request) {
	i, ok := s.treeIndex(r.URL.Path)
	if !ok {
		s.notFound(w, r)
		return
	}
	bp := s.bufs.Get().(*[]byte)
	buf := s.appendTreePage((*bp)[:0], i)
	write(w, http.StatusOK, ctHTML, buf)
	*bp = buf
	s.bufs.Put(bp)
}

// appendTreePage renders tree page i: plain anchors to its children
// (root-relative) and to two cross links (relative).
func (s *Site) appendTreePage(b []byte, i int) []byte {
	b = append(b, `<!doctype html><html><head><meta charset="utf-8"><title>Page `...)
	b = strconv.AppendInt(b, int64(i), 10)
	b = append(b, `</title></head><body><h1>Page `...)
	b = strconv.AppendInt(b, int64(i), 10)
	b = append(b, `</h1><ul>`...)
	for c := treeFanout*i + 1; c <= treeFanout*i+treeFanout && c < s.pages; c++ {
		b = append(b, `<li><a href="/p/`...)
		b = strconv.AppendInt(b, int64(c), 10)
		b = append(b, `.html">child `...)
		b = strconv.AppendInt(b, int64(c), 10)
		b = append(b, `</a></li>`...)
	}
	b = append(b, `</ul><p>See also`...)
	for k := range 2 {
		x := s.crossLink(i, k)
		b = append(b, ` <a href="`...)
		b = strconv.AppendInt(b, int64(x), 10)
		b = append(b, `.html">page `...)
		b = strconv.AppendInt(b, int64(x), 10)
		b = append(b, `</a>`...)
	}
	b = append(b, `</p></body></html>`...)
	return b
}

// --- builder ----------------------------------------------------------------

// builder registers precomputed resources and their inventory entries while a
// Site is being constructed.
type builder struct {
	site *Site
}

// add registers a resource at uri (path plus optional ?query). An empty
// technique keeps the resource out of the inventory.
func (b *builder) add(uri, technique, kind string, res *resource) {
	path, query, hasQuery := strings.Cut(uri, "?")
	if _, dup := b.site.static[path]; dup {
		panic("bed: duplicate resource " + path)
	}
	if hasQuery {
		res.hasQuery = true
		res.query = canonicalQuery(query)
	}
	if res.status == 0 {
		res.status = http.StatusOK
	}
	res.origin = bytes.Contains(res.body, []byte(originPlaceholder))
	b.site.static[path] = res
	if technique != "" {
		b.site.fixed = append(b.site.fixed, Entry{Path: uri, Technique: technique, Kind: kind})
	}
}

func (b *builder) html(uri, technique, kind, body string) {
	b.add(uri, technique, kind, &resource{ctype: ctHTML, body: []byte(body)})
}

func (b *builder) buildRoot(spa bool) {
	extra := ""
	if spa {
		extra = `<li><a href="/spa/index.html">Single-page application</a></li>` + "\n" +
			`<li><a href="/spa/app/index.html">Hash-routed application</a></li>` + "\n"
	}
	b.html("/", TechStructure, KindPage, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>PAUK test bed</title></head>
<body>
<h1>PAUK test bed</h1>
<ul>
<li><a href="/t/index.html">Discovery techniques</a></li>
<li><a href="/p/0.html">Page tree</a></li>
<li><a href="/trap/index.html">Duplicates and traps</a></li>
`+extra+`</ul>
</body>
</html>
`)
}
