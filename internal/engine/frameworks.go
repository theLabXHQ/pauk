package engine

import (
	"bytes"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
	htmlx "github.com/theLabXHQ/pauk/internal/extract/html"
	jsx "github.com/theLabXHQ/pauk/internal/extract/js"
	"github.com/theLabXHQ/pauk/internal/extract/meta"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Framework data in pages: what server-side rendering frameworks write into
// the document for the client to pick up. Each names routes and data URLs
// in a form of its own.

var (
	nextFRe      = regexp.MustCompile(`__next_f\.push\((\[[0-9]+,\s*"(?:[^"\\]|\\.)*"\])\)`)
	nextDataRe   = regexp.MustCompile(`(?s)<script[^>]+id=["']__NEXT_DATA__["'][^>]*>(.*?)</script>`)
	remixRe      = regexp.MustCompile(`__remixManifest\s*=\s*`)
	nuxtBuildRe  = regexp.MustCompile(`buildId:"([A-Za-z0-9_-]{4,64})"`)
	nuxtDirRe    = regexp.MustCompile(`buildAssetsDir:"(/[A-Za-z0-9_./-]{0,60})"`)
	gatsbyRe     = regexp.MustCompile(`window\.pagePath\s*=\s*"([^"]{1,300})"`)
	djangoURLRe  = regexp.MustCompile(`(?s)Using the URLconf defined in.*?<ol>(.*?)</ol>`)
	liRe         = regexp.MustCompile(`(?s)<li>\s*(.*?)\s*</li>`)
	railsRouteRe = regexp.MustCompile(`data-route-path=["']([^"']+)["']`)
	djangoArgRe  = regexp.MustCompile(`<(?:[a-z_]+:)?([A-Za-z_][\w]*)>|\(\?P<([A-Za-z_]\w*)>[^)]*\)`)
)

// fingerprints are page markers that name a framework, and the paths that
// framework serves by default whatever the site: its sign-in page and its
// API roots, which nothing links to. Each is asked for once per host, as a
// guess. Only markers the framework itself writes are used: its static
// directory, its form fields, its generator line.
var fingerprints = []struct {
	name    string
	markers []string
	paths   []string
}{
	// Wagtail's admin, and the three endpoints its API documentation
	// registers (docs.wagtail.org, "Wagtail API v2 Configuration Guide").
	{"wagtail", []string{"/static/wagtail", "wagtail-userbar", "wagtailcore"}, []string{"/admin/", "/api/v2/pages/", "/api/v2/images/", "/api/v2/documents/"}},
	// Django's admin site, where its tutorial mounts it.
	{"django", []string{`name="csrfmiddlewaretoken"`}, []string{"/admin/"}},
	{"wordpress", []string{"/wp-content/", "/wp-includes/"}, []string{"/wp-json/", "/wp-login.php"}},
	{"drupal", []string{"drupal-settings-json", `content="Drupal`}, []string{"/user/login", "/jsonapi"}},
	{"joomla", []string{"joomla-script-options", `content="Joomla!`}, []string{"/administrator/", "/api/index.php/v1"}},
	{"ghost", []string{`content="Ghost `}, []string{"/ghost/", "/ghost/api/content/"}},
}

// fingerprint asks, once per host, for the default paths of the frameworks
// the page names.
func (e *Engine) fingerprint(j *job, body []byte) {
	if !e.cfg.KnownFiles || !e.cfg.FetchInferred {
		return
	}
	host := urlx.HostKey(j.u)
	for _, f := range fingerprints {
		hit := false
		for _, m := range f.markers {
			if bytes.Contains(body, []byte(m)) {
				hit = true
				break
			}
		}
		if !hit || !e.strs.Add("fp|"+f.name+"|"+host) {
			continue
		}
		for _, p := range f.paths {
			e.gate(discover.Candidate{URL: host + p, Kind: discover.KindLink, Source: "framework", Tag: "default-path", Attr: f.name, Conf: discover.Inferred}, j)
		}
	}
}

// pageFrameworks reads the framework data of an HTML document.
func (e *Engine) pageFrameworks(j *job, body []byte) {
	base := urlx.HostKey(j.u)
	e.fingerprint(j, body)
	gate := func(raw, tag string, conf discover.Confidence, tmpl bool) {
		if raw == "" {
			return
		}
		u, err := j.u.Parse(raw)
		if err != nil {
			return
		}
		u.Fragment = ""
		s := u.String()
		if tmpl {
			s = strings.ReplaceAll(strings.ReplaceAll(s, "%7B", "{"), "%7D", "}")
		}
		e.gate(discover.Candidate{URL: s, Kind: discover.KindLink, Source: "framework", Tag: tag, Conf: conf, Template: tmpl}, j)
	}
	// Next.js app router: the React Server Components payload, a list of
	// strings pushed to self.__next_f, holds the rendered links.
	if bytes.Contains(body, []byte("__next_f")) {
		var payload bytes.Buffer
		for _, m := range nextFRe.FindAllSubmatch(body, 200) {
			var arr []any
			if json.Unmarshal(m[1], &arr) == nil && len(arr) == 2 {
				if s, ok := arr[1].(string); ok {
					payload.WriteString(s)
					payload.WriteByte('\n')
				}
			}
		}
		if payload.Len() > 0 {
			res := jsx.Analyze(payload.Bytes(), j.u, j.u, jsx.Options{NoAST: true})
			for _, c := range res.Candidates {
				c.Source, c.Tag = "framework", "next-rsc"
				e.gate(c, j)
			}
		}
	}
	// Next.js pages router: a page rendered with getServerSideProps or
	// getInitialProps fetches /_next/data/<build>/<path>.json when reached
	// by client-side navigation.
	if m := findIf(body, "__NEXT_DATA__", nextDataRe); m != nil {
		var nd struct {
			BuildID string         `json:"buildId"`
			Gssp    bool           `json:"gssp"`
			Gip     bool           `json:"gip"`
			Props   map[string]any `json:"props"`
			Page    string         `json:"page"`
		}
		if json.Unmarshal(m[1], &nd) == nil && nd.BuildID != "" && !strings.ContainsAny(nd.BuildID, "/?#") {
			_, ssp := nd.Props["__N_SSP"]
			if nd.Gssp || nd.Gip || ssp || nd.Props["__N_SSG"] != nil {
				p := strings.TrimSuffix(j.u.Path, "/")
				if p == "" {
					p = "/index"
				}
				gate(base+"/_next/data/"+nd.BuildID+p+".json", "next-data", discover.Inferred, false)
			}
		}
	}
	// Remix: the route manifest, inline in development builds.
	e.remixManifest(body, j)
	e.pathData(j, body)
	// Nuxt: the app manifest the client polls for new deployments, under
	// the build assets directory and named by the build id, both stated in
	// the page's config (window.__NUXT__.config).
	if bytes.Contains(body, []byte("__NUXT__")) {
		if id := nuxtBuildRe.FindSubmatch(body); id != nil {
			dir := "/_nuxt/"
			if d := nuxtDirRe.FindSubmatch(body); d != nil {
				dir = strings.TrimSuffix(string(d[1]), "/") + "/"
			}
			e.mu.Lock()
			if len(e.nuxtDirs) < 10000 {
				e.nuxtDirs[base] = dir
			}
			e.mu.Unlock()
			gate(base+dir+"builds/latest.json", "nuxt-app-manifest", discover.Inferred, false)
			gate(base+dir+"builds/meta/"+string(id[1])+".json", "nuxt-app-manifest", discover.Inferred, false)
		}
	}
	// Gatsby: every page has its data at /page-data/<path>/page-data.json.
	if m := findIf(body, "window.pagePath", gatsbyRe); m != nil || bytes.Contains(body, []byte(`id="___gatsby"`)) {
		p := j.u.Path
		if m != nil {
			p = string(m[1])
		}
		p = strings.Trim(p, "/")
		if p == "" {
			p = "index"
		}
		gate(base+"/page-data/"+p+"/page-data.json", "gatsby-page-data", discover.Inferred, false)
	}
}

// pathData asks for the data URL a framework's client fetches for this very
// path. It runs also for a document already read under another path (an
// unlinked page that renders like a linked one), since the data URL is the
// path's own.
func (e *Engine) pathData(j *job, body []byte) {
	base := urlx.HostKey(j.u)
	// SvelteKit: a page whose server load ran states its data in the
	// hydration call ({type:"data",...}); the client fetches the same data
	// at <path>/__data.json when it navigates there. No link names it.
	svelte := bytes.Contains(body, []byte("__sveltekit_"))
	if svelte {
		e.strs.Add("sveltekit|" + base)
	}
	// A prerendered page whose server load redirected is written as a stub
	// (location.href and a meta refresh), with no hydration call; its
	// __data.json holds the redirect. Known only on a host already seen to
	// be SvelteKit.
	stub := !svelte && len(body) < 512 && bytes.Contains(body, []byte(`<script>location.href=`)) &&
		bytes.Contains(body, []byte(`http-equiv="refresh"`)) && e.strs.Has("sveltekit|"+base)
	if stub || svelte && (bytes.Contains(body, []byte(`type:"data"`)) || bytes.Contains(body, []byte(`"type":"data"`))) {
		p := strings.TrimSuffix(j.u.EscapedPath(), "/")
		e.gate(discover.Candidate{URL: base + p + "/__data.json", Kind: discover.KindAPI, Source: "framework", Tag: "sveltekit-data", Conf: discover.Inferred}, j)
	}
	// A listing whose pagination a route template names: its first page.
	e.mu.Lock()
	pag := e.paginated[base]
	e.mu.Unlock()
	for _, re := range pag {
		if re.MatchString(j.u.Path) {
			e.gate(discover.Candidate{URL: base + strings.TrimSuffix(j.u.EscapedPath(), "/") + "/page/1", Kind: discover.KindLink, Source: "pagination", Tag: "first-page", Conf: discover.Inferred}, j)
			break
		}
	}
	// Remix: a page of a dynamic route whose loader the manifest named. A
	// page read before the manifest is remembered and matched when it comes.
	e.mu.Lock()
	loaders := e.remixLoaders[base]
	if bytes.Contains(body, []byte("__remixContext")) && len(e.remixPages[base]) < 5000 {
		e.remixPages[base] = append(e.remixPages[base], j.u.EscapedPath())
	}
	e.mu.Unlock()
	if e.strs.Has("remix-static|" + base + strings.TrimSuffix(j.u.Path, "/")) {
		loaders = nil
	}
	for _, l := range loaders {
		if l.re.MatchString(j.u.Path) {
			e.gate(discover.Candidate{URL: base + j.u.EscapedPath() + "?_data=" + url.QueryEscape(l.id), Kind: discover.KindAPI, Source: "framework", Tag: "remix-data", Conf: discover.Inferred}, j)
			break
		}
	}
}

// remixLoader is a dynamic Remix route with a loader: its path pattern and
// the route id its data URL names.
type remixLoader struct {
	re *regexp.Regexp
	id string
}

// remixManifest reads a Remix route manifest (window.__remixManifest = {...})
// in a page or in the manifest file a production build serves on its own
// (/build/manifest-<hash>.js): the routes, nested through parentId, and for
// each route with a loader the data URL its client asks for,
// <path>?_data=<route id>. On the Remix blog tutorial the manifest file named
// six pages no link reaches, and PAUK had read it only as a script.
func (e *Engine) remixManifest(body []byte, j *job) {
	loc := remixRe.FindIndex(body)
	if loc == nil {
		return
	}
	var mf struct {
		Routes map[string]struct {
			ID        string `json:"id"`
			ParentID  string `json:"parentId"`
			Path      string `json:"path"`
			Index     bool   `json:"index"`
			HasLoader bool   `json:"hasLoader"`
		} `json:"routes"`
	}
	if json.NewDecoder(bytes.NewReader(body[loc[1]:])).Decode(&mf) != nil {
		return
	}
	base := urlx.HostKey(j.u)
	// The loader whose data a page's client asks for: its own route's, else
	// the nearest enclosing route's below the root.
	loaderOf := func(id string) string {
		for cur, n := id, 0; cur != "" && n < 16; n++ {
			r, ok := mf.Routes[cur]
			if !ok || r.ParentID == "" {
				break
			}
			if r.HasLoader {
				return cur
			}
			cur = r.ParentID
		}
		return ""
	}
	var loaders []remixLoader
	for id, route := range mf.Routes {
		if route.ParentID == "" {
			if route.HasLoader {
				// The root layout's data, as fetched for the home page.
				e.gate(discover.Candidate{URL: base + "/?_data=" + url.QueryEscape(id), Kind: discover.KindAPI, Source: "framework", Tag: "remix-data", Conf: discover.Inferred}, j)
			}
			continue
		}
		var segs []string
		for cur, n := id, 0; cur != "" && n < 16; n++ {
			r, ok := mf.Routes[cur]
			if !ok {
				break
			}
			if r.Path != "" {
				segs = append([]string{strings.Trim(r.Path, "/")}, segs...)
			}
			cur = r.ParentID
		}
		if len(segs) == 0 && !route.Index {
			continue // a pathless layout
		}
		p := "/" + strings.Join(segs, "/")
		tmpl := false
		parts := strings.Split(p, "/")
		reParts := make([]string, len(parts))
		for i, s := range parts {
			reParts[i] = regexp.QuoteMeta(s)
			if strings.HasPrefix(s, ":") || s == "*" {
				parts[i] = "{" + strings.Trim(strings.TrimPrefix(s, ":"), "?*") + "}"
				if parts[i] == "{}" {
					parts[i] = "{splat}"
				}
				reParts[i] = "[^/]+"
				if s == "*" {
					reParts[i] = ".+"
				}
				tmpl = true
			}
		}
		p = strings.Join(parts, "/")
		if !tmpl {
			// A static route wins over a dynamic one at the same place:
			// /jokes/new is not /jokes/:jokeId.
			e.strs.Add("remix-static|" + base + strings.TrimSuffix(p, "/"))
		}
		if len(segs) > 0 {
			e.gate(discover.Candidate{URL: base + p, Kind: discover.KindLink, Source: "framework", Tag: "remix-route", Conf: discover.Inferred, Template: tmpl}, j)
		}
		lid := loaderOf(id)
		if lid == "" {
			continue
		}
		if tmpl {
			// Asked for when a page of the route is met (pathData).
			if re, err := regexp.Compile("^" + strings.Join(reParts, "/") + "/?$"); err == nil {
				loaders = append(loaders, remixLoader{re: re, id: lid})
			}
			continue
		}
		// A loader's data, as the client fetches it on navigation.
		e.gate(discover.Candidate{URL: base + p + "?_data=" + url.QueryEscape(lid), Kind: discover.KindAPI, Source: "framework", Tag: "remix-data", Conf: discover.Inferred}, j)
	}
	if len(loaders) > 0 {
		e.mu.Lock()
		if len(e.remixLoaders) < 1000 {
			e.remixLoaders[base] = append(e.remixLoaders[base], loaders...)
		}
		read := append([]string(nil), e.remixPages[base]...)
		e.mu.Unlock()
		for _, p := range read {
			pp, err := url.PathUnescape(p)
			if err != nil || e.strs.Has("remix-static|"+base+strings.TrimSuffix(pp, "/")) {
				continue
			}
			for _, l := range loaders {
				if l.re.MatchString(pp) {
					e.gate(discover.Candidate{URL: base + p + "?_data=" + url.QueryEscape(l.id), Kind: discover.KindAPI, Source: "framework", Tag: "remix-data", Conf: discover.Inferred}, j)
					break
				}
			}
		}
	}
}

// debugRoutes reads the route lists that frameworks show on error pages in
// development mode: Django's "Page not found" with DEBUG = True, Rails'
// routing error page.
func (e *Engine) debugRoutes(j *job, body []byte) {
	base := urlx.HostKey(j.u) + "/"
	add := func(p string) {
		p = strings.TrimSpace(html.UnescapeString(p))
		if i := strings.Index(p, " [name="); i >= 0 {
			p = p[:i]
		}
		p = strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(p, "^"), "$"), "/")
		p = strings.TrimSuffix(p, "(.:format)")
		if p == "" || len(p) > 300 || strings.ContainsAny(p, " <>\"'\\|") && !strings.Contains(p, "<") {
			return
		}
		tmpl := false
		p = djangoArgRe.ReplaceAllStringFunc(p, func(s string) string {
			tmpl = true
			m := djangoArgRe.FindStringSubmatch(s)
			if m[1] != "" {
				return "{" + m[1] + "}"
			}
			return "{" + m[2] + "}"
		})
		if strings.ContainsAny(p, "()[]*+?<>") {
			return // a regular expression that is not a plain path
		}
		parts := strings.Split(p, "/")
		for i, s := range parts {
			if strings.HasPrefix(s, ":") {
				parts[i], tmpl = "{"+s[1:]+"}", true
			}
		}
		e.gate(discover.Candidate{URL: base + strings.Join(parts, "/"), Kind: discover.KindLink, Source: "debug-page", Tag: "route-list", Conf: discover.Inferred, Template: tmpl}, j)
	}
	if m := djangoURLRe.FindSubmatch(body); m != nil {
		for _, li := range liRe.FindAllSubmatch(m[1], 2000) {
			// Nested includes are written as several <span>s in one <li>.
			add(regexp.MustCompile(`<[^>]+>`).ReplaceAllString(string(li[1]), ""))
		}
	}
	if bytes.Contains(body, []byte("Routing Error")) {
		for _, m := range railsRouteRe.FindAllSubmatch(body, 2000) {
			add(string(m[1]))
		}
	}
}

// fillQuery turns a template whose placeholders are all in the query into a
// URL that can be requested, with a neutral value: a search page announced
// as https://x/search?q={searchTerms} exists at https://x/search?q=test.
func fillQuery(t string) string {
	i := strings.IndexByte(t, '?')
	if i < 0 || strings.ContainsAny(t[:i], "{}") {
		return ""
	}
	return holeRe.ReplaceAllString(t, "test")
}

// jsonProse gates the paths that the prose of a JSON answer mentions (an
// error message naming where to sign in).
func (e *Engine) jsonProse(j *job, body []byte) {
	if bytes.Contains(body, []byte("href=")) || bytes.Contains(body, []byte("src=")) {
		e.jsonMarkup(j, body)
	}
	if !bytes.Contains(body, []byte(" /")) {
		return
	}
	for _, c := range meta.TextURLs(body, j.u, 200) {
		c.Source, c.Tag, c.Conf = "json", "prose", discover.Inferred
		e.gate(c, j)
	}
}

// Source maps are guessed per host until mapGuessesBlind guesses have found
// none: a site publishes its maps for all bundles or for none. Once one is
// found, up to maxMapGuesses are tried.
const (
	maxMapGuesses   = 200
	mapGuessesBlind = 12
)

func (e *Engine) mapGuessOK(u *url.URL) bool {
	host := urlx.HostKey(u)
	e.mu.Lock()
	defer e.mu.Unlock()
	n, hits := e.probes[host+"|map"], e.probes[host+"|maphit"]
	blind := mapGuessesBlind
	if e.cfg.MaxRequests > 0 {
		// Under a budget fewer blind guesses: on 124 public sites 454 of
		// 460 guessed maps did not exist.
		blind = int(min(mapGuessesBlind, max(3, e.cfg.MaxRequests/100)))
	}
	if n >= maxMapGuesses || hits == 0 && n >= blind {
		return false
	}
	e.probes[host+"|map"]++
	return true
}

// mapHit records that a guessed source map existed.
func (e *Engine) mapHit(u *url.URL) {
	e.mu.Lock()
	e.probes[urlx.HostKey(u)+"|maphit"]++
	e.mu.Unlock()
}

// maxAssetDirs bounds the asset directories asked for per host.
const maxAssetDirs = 12

// assetDir asks once for the directory of a file the site links to: static
// directories are often served with an index of everything in them.
func (e *Engine) assetDir(u *url.URL, parent *job) {
	if !e.cfg.FetchInferred || !e.cfg.KnownFiles {
		return
	}
	p := u.Path
	i := strings.LastIndexByte(p, '/')
	if i <= 0 {
		return
	}
	dir := urlx.HostKey(u) + p[:i+1]
	if !e.strs.Add("ad|" + dir) {
		return
	}
	host := urlx.HostKey(u)
	e.mu.Lock()
	n := e.probes[host+"|adir"]
	e.probes[host+"|adir"] = n + 1
	e.mu.Unlock()
	limit := maxAssetDirs
	if e.cfg.MaxRequests > 0 {
		// Under a budget fewer: on 124 public sites 266 of 287 asked for
		// gave no index.
		limit = int(min(maxAssetDirs, max(3, e.cfg.MaxRequests/100)))
	}
	if n >= limit {
		return
	}
	e.gate(discover.Candidate{URL: dir, Kind: discover.KindLink, Source: "climb", Tag: "asset-dir", Conf: discover.Inferred}, parent)
}

// apiDocsShort are the places an API description most often lives. They are
// asked for, once per host, on hosts that have shown they serve an API.
var apiDocsShort = []string{"/openapi.json", "/swagger.json", "/v3/api-docs", "/api-docs", "/swagger/v1/swagger.json"}

// apiHost notes that a host answers JSON and, the first time, asks for the
// usual API description paths, unless they were all asked for already.
func (e *Engine) apiHost(j *job) {
	if !e.cfg.KnownFiles || e.cfg.APIDocs || !e.cfg.FetchInferred {
		return
	}
	host := urlx.HostKey(j.u)
	if !e.strs.Add("apihost|" + host) {
		return
	}
	paths := apiDocsShort
	if e.cfg.MaxRequests > 0 {
		// Under a budget the two most common: on 124 public sites none of
		// the 172 requests found a description.
		paths = paths[:2]
	}
	for _, p := range paths {
		e.gate(discover.Candidate{URL: host + p, Kind: discover.KindAPI, Source: "known", Tag: "api-docs", Conf: discover.Inferred}, &job{depth: 0})
	}
}

// maxCSSHeads bounds the style-sheet references confirmed per host.
const maxCSSHeads = 150

func (e *Engine) cssHeadOK(u *url.URL) bool {
	host := urlx.HostKey(u)
	limit := maxCSSHeads
	if b := int(e.cfg.MaxRequests / 20); e.cfg.MaxRequests > 0 && b < limit {
		// Under a request budget these checks, which are quick and many
		// (every font of an icon set), would take the budget while a large
		// script is still being read. They get a twentieth of it; the rest
		// are listed unchecked.
		limit = max(b, 5)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.probes[host+"|csshead"] >= limit {
		return false
	}
	e.probes[host+"|csshead"]++
	return true
}

// jsonMarkup reads the links of HTML kept in JSON string values:
// translation messages, CMS fields, rendered snippets.
func (e *Engine) jsonMarkup(j *job, body []byte) {
	var doc any
	if len(body) > 4<<20 || json.Unmarshal(body, &doc) != nil {
		return
	}
	n := 0
	var walk func(x any)
	walk = func(x any) {
		if n >= 200 {
			return
		}
		switch t := x.(type) {
		case string:
			if strings.Contains(t, "<") && (strings.Contains(t, "href=") || strings.Contains(t, "src=")) {
				n++
				if res, err := htmlx.Extract(strings.NewReader(t), j.u, htmlx.Options{}); err == nil {
					for _, c := range res.Candidates {
						c.Source, c.Tag = "json", "markup"
						e.gate(c, j)
					}
				}
			}
		case []any:
			for _, v := range t {
				walk(v)
			}
		case map[string]any:
			for _, v := range t {
				walk(v)
			}
		}
	}
	walk(doc)
}

var (
	svelteRouteRe = regexp.MustCompile(`"(/[^"\[\]]*)":\[(-?\d+)((?:,-?\d*)*)\]`)
	svelteLoadsRe = regexp.MustCompile(`\b([\w$]+) as server_loads\b`)
)

// svelteDictionary reads the route dictionary of a SvelteKit client build
// (export {... as dictionary, ... as server_loads} in _app/.../app.*.js):
// "/settings":[-21] names a route whose page has a server load (a negative
// leaf), and server_loads the layouts that have one. The client fetches
// <route>/__data.json for each such route when it navigates there. A page
// that redirects the anonymous visitor (302 with no body) states none of
// this itself: on the Lucia example 17 of 20 data URLs were known only here.
func (e *Engine) svelteDictionary(body []byte, j *job) {
	if !bytes.Contains(body, []byte(" as dictionary")) || !bytes.Contains(body, []byte(" as server_loads")) {
		return
	}
	loads := map[string]bool{}
	if m := svelteLoadsRe.FindSubmatch(body); m != nil {
		if lm := regexp.MustCompile(`\b` + regexp.QuoteMeta(string(m[1])) + `=\[([\d,]*)\]`).FindSubmatch(body); lm != nil {
			for _, n := range strings.Split(string(lm[1]), ",") {
				if n != "" {
					loads[n] = true
				}
			}
		}
	}
	// The app's base path: what comes before /_app/ in the script's path.
	base := urlx.HostKey(j.u)
	if i := strings.Index(j.u.EscapedPath(), "/_app/"); i > 0 {
		base += j.u.EscapedPath()[:i]
	}
	n := 0
	for _, m := range svelteRouteRe.FindAllSubmatch(body, 2000) {
		data := bytes.HasPrefix(m[2], []byte("-"))
		for _, l := range strings.Split(strings.TrimPrefix(string(m[3]), ","), ",") {
			if l != "" && loads[l] {
				data = true
			}
		}
		if !data {
			continue
		}
		// A route id keeps its groups, /(app)/settings; the URL does not.
		segs := strings.Split(string(m[1]), "/")
		kept := segs[:0]
		for _, sg := range segs {
			if !(strings.HasPrefix(sg, "(") && strings.HasSuffix(sg, ")")) {
				kept = append(kept, sg)
			}
		}
		p := strings.TrimSuffix(strings.Join(kept, "/"), "/")
		e.gate(discover.Candidate{URL: base + p + "/__data.json", Kind: discover.KindAPI, Source: "framework", Tag: "sveltekit-data", Conf: discover.Inferred}, j)
		if n++; n >= 1000 {
			break
		}
	}
}

// findIf runs re on body only when body holds the literal its match needs:
// most pages are neither Next.js nor Gatsby, and scanning each whole page
// with the expressions cost more than a search for the literal.
func findIf(body []byte, literal string, re *regexp.Regexp) [][]byte {
	if !bytes.Contains(body, []byte(literal)) {
		return nil
	}
	return re.FindSubmatch(body)
}
