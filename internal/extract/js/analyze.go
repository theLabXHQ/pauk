// Package jsx statically extracts endpoints from JavaScript source.
//
// The analysis has two tiers. Tier A is a linear, resynchronising scan over
// string and template literals that classifies each literal as URL-like or
// not; it works on minified, truncated and syntactically broken input. Tier B
// parses the source with github.com/tdewolff/parse/v2/js, walks the AST for
// request sinks (fetch, XMLHttpRequest, axios, jQuery, WebSocket, import()
// ...) and partially evaluates their URL arguments, including constant
// propagation and {placeholder} templates for the parts that are only known
// at run time. Tier B also recognises bundler artefacts (webpack chunk maps,
// the Next.js build manifest, Vite dependency arrays).
//
// The package performs no I/O and never panics.
package jsx

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/theLabXHQ/pauk/internal/discover"
)

const (
	defaultMaxASTBytes = 4 << 20
	defaultASTTimeout  = 5 * time.Second
	// maxCandidates bounds the size of one Result.
	maxCandidates = 100000
)

// Options controls Analyze.
type Options struct {
	// MaxASTBytes: sources larger than this get Tier A only; 0 = default 4 MiB.
	MaxASTBytes int
	// ASTTimeout is the budget for the AST tier; 0 = default 5s.
	//
	// The tdewolff parser cannot be cancelled, so the budget is advisory for
	// the parse itself: it is checked once the parse returns and then
	// periodically during the AST walk. When it is exceeded the walk stops,
	// what was found so far is kept, Tier stays "A" and ParseError is set.
	// MaxASTBytes is the hard bound on parse cost.
	ASTTimeout time.Duration
	// NoAST restricts the analysis to Tier A.
	NoAST bool
	// RoutePrefix is the path under which the route table of this script
	// is mounted: a lazily loaded module's routes are relative to the route
	// that loads it.
	RoutePrefix string
	// RouteBase is the document's base URL when the page declares one
	// (<base href>): client-side routers resolve their route paths against
	// it, not against the site root.
	RouteBase string
	// AssetBase is the directory the page's own bundles are served under
	// when they live in a static/ tree (/_next/, /app/): build output
	// names its files as "static/chunks/x.js" relative to it, not to the
	// page.
	AssetBase string
	// RequestBase is what an interceptor found in another script of the
	// application puts before every request URL (an Angular HttpInterceptor
	// that clones requests with url: `/api${req.url}`); the paths at the
	// calls of this script are taken as relative to it.
	RequestBase []string
}

// Result is the outcome of one Analyze call.
type Result struct {
	Candidates []discover.Candidate
	Tier       string // "A" or "B": the deepest tier that completed
	ParseError string // non-empty when the AST tier failed and Tier A results were used
	// HashRouting: the script configures a client router that routes by
	// the URL fragment (/#/name), so its route table names fragment routes.
	HashRouting bool
	// RequestBase is what this script's request interceptor puts before
	// every request URL, for the application's other scripts.
	RequestBase []string
}

// Analyze statically extracts endpoints from JavaScript source. scriptURL is
// the URL the script was loaded from (or the page URL for inline scripts) and
// pageURL the document that referenced it (may be nil = same as scriptURL).
// It never panics and never performs I/O. src is not modified.
func Analyze(src []byte, scriptURL, pageURL *url.URL, opt Options) (res *Result) {
	res = &Result{Tier: "A", HashRouting: hashRouting(src)}
	var a, b collector
	var suppress map[string]struct{}
	defer func() {
		if r := recover(); r != nil {
			res.Tier = "A"
			res.ParseError = "internal error: " + firstLine(fmt.Sprint(r))
		}
		res.Candidates = safeMerge(&b, &a, suppress)
		if opt.AssetBase != "" {
			rebaseStatic(res.Candidates, pageURL, opt.AssetBase)
		}
	}()

	if pageURL == nil {
		pageURL = scriptURL
	}
	if scriptURL == nil {
		scriptURL = pageURL
	}
	e := &env{script: scriptURL, page: pageURL, routePrefix: opt.RoutePrefix, requestBase: opt.RequestBase}
	defer func() { res.RequestBase = e.foundRequestBase }()
	if opt.RouteBase != "" {
		if u, err := url.Parse(opt.RouteBase); err == nil && len(u.Path) > 1 {
			e.routeBase = u
		}
	}
	if pageURL != nil && pageURL.Host != "" {
		e.origin = pageURL.Scheme + "://" + pageURL.Host
	}

	if err := tierA(src, e, &a); err != "" {
		res.ParseError = err
	}

	if opt.NoAST {
		return res
	}
	limit := opt.MaxASTBytes
	if limit <= 0 {
		limit = defaultMaxASTBytes
	}
	if len(src) > limit {
		res.ParseError = fmt.Sprintf("source is %d bytes, over the AST limit of %d", len(src), limit)
		return res
	}
	timeout := opt.ASTTimeout
	if timeout <= 0 {
		timeout = defaultASTTimeout
	}
	var errB string
	suppress, errB = tierB(src, e, &b, time.Now().Add(timeout))
	if errB != "" {
		res.ParseError = errB
		return res
	}
	res.Tier = "B"
	return res
}

// env is the URL context of one analysis.
type env struct {
	routeBase   *url.URL // see Options.RouteBase
	routePrefix string
	requestBase []string // see Options.RequestBase
	// foundRequestBase is what this script's interceptor puts before
	// request URLs (Result.RequestBase).
	foundRequestBase []string
	script, page     *url.URL
	origin           string // scheme://host of the page, "" when unknown
}

// cand is a candidate plus the raw literal it was read from (Tier A only),
// which lets Tier B suppress literals it has consumed as parts of a larger
// expression.
type cand struct {
	discover.Candidate
	raw string
}

type collector struct {
	list []cand
	idx  map[string]int
}

func (c *collector) add(cd cand) {
	if cd.URL == "" || len(cd.URL) > maxURLLen || len(c.list) >= maxCandidates {
		return
	}
	cd.Source = "js"
	key := cd.URL + "\x00" + cd.Method + "\x00" + cd.Tag
	if i, ok := c.idx[key]; ok {
		old := &c.list[i]
		if cd.Conf > old.Conf {
			old.Conf = cd.Conf
		}
		if old.Attr == "" {
			old.Attr = cd.Attr
		}
		old.HeaderNames = union(old.HeaderNames, cd.HeaderNames)
		old.BodyKeys = union(old.BodyKeys, cd.BodyKeys)
		old.QueryKeys = union(old.QueryKeys, cd.QueryKeys)
		return
	}
	if c.idx == nil {
		c.idx = make(map[string]int)
	}
	c.idx[key] = len(c.list)
	c.list = append(c.list, cd)
}

func union(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	out := a[:len(a):len(a)]
outer:
	for _, s := range b {
		for _, t := range out {
			if s == t {
				continue outer
			}
		}
		out = append(out, s)
	}
	return out
}

func safeMerge(b, a *collector, suppress map[string]struct{}) (out []discover.Candidate) {
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	return merge(b, a, suppress)
}

// merge combines the AST-tier candidates with the string-tier ones. A URL
// found by both tiers is reported once, with the AST record's detail and the
// higher of the two confidences.
func merge(b, a *collector, suppress map[string]struct{}) []discover.Candidate {
	if len(b.list)+len(a.list) == 0 {
		return nil
	}
	out := make([]discover.Candidate, 0, len(b.list)+len(a.list))
	byURL := make(map[string][]int, len(b.list))
	for _, c := range b.list {
		byURL[c.URL] = append(byURL[c.URL], len(out))
		out = append(out, c.Candidate)
	}
	for _, c := range a.list {
		if idx, ok := byURL[c.URL]; ok {
			for _, i := range idx {
				if c.Conf > out[i].Conf && !out[i].Template {
					out[i].Conf = c.Conf
				}
			}
			continue
		}
		if c.raw != "" {
			if _, drop := suppress[c.raw]; drop {
				continue
			}
		}
		out = append(out, c.Candidate)
	}
	return out
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

var remoteRe = regexp.MustCompile(`^[A-Za-z_$][\w$-]{0,60}@((?:https?:)?/[^\s"'@]+\.m?js)$`)

// addString classifies one decoded literal (holes in the internal encoding)
// and records it when it looks like a URL or path.
func (e *env) addString(c *collector, v string) {
	if m := remoteRe.FindStringSubmatch(v); m != nil {
		// Module federation: "name@https://host/remoteEntry.js".
		v = m[1]
	}
	if len(v) > 20 && strings.IndexByte(v, '{') > 0 {
		if ops := graphqlOps(v); ops != nil {
			for _, op := range ops {
				c.add(cand{Candidate: op})
			}
			return
		}
	}
	raw := anonHoles(v)
	v = colonParams(v)
	if hasHole(v) {
		lit := literalPart(v)
		if !hasLetter(lit) || strings.IndexByte(lit, '/') < 0 {
			return
		}
		if _, rest, ok := leadingHole(v); ok {
			// {base}/api/x: report the template and, separately, the suffix
			// as a root-relative guess.
			pr := probe(rest)
			if classify(pr) != clsRoot {
				return
			}
			c.add(cand{Candidate: discover.Candidate{
				URL: render(v), Kind: kindFor(pr, clsRoot), Tag: "string",
				Conf: discover.Inferred, Template: true,
			}, raw: raw})
			e.addClassified(c, rest, clsRoot, raw)
			return
		}
	}
	cls := classify(probe(v))
	if cls == clsNone {
		return
	}
	e.addClassified(c, v, cls, raw)
}

// colonParams turns the :name segments of a route pattern such as
// /users/:id/posts into holes, and the bracketed ones of a file-system
// router (Next.js, Nuxt 3, SvelteKit): /users/[id], /docs/[...slug],
// /shop/[[...rest]]. A pages-router chunk of Next.js names its route so,
// (window.__NEXT_P=...).push(["/users/[id]",...]); requested as written it
// answered 500.
func colonParams(v string) string {
	if !(strings.Contains(v, "/:") || strings.Contains(v, "/[")) || strings.Contains(v, "://") {
		return v
	}
	path, query := v, ""
	if i := strings.IndexAny(v, "?#"); i >= 0 && !strings.HasSuffix(v, "?") {
		path, query = v[:i], v[i:]
	}
	segs := strings.Split(path, "/")
	for i, sg := range segs {
		if i == 0 || len(sg) < 2 {
			continue
		}
		var name string
		switch {
		case sg[0] == ':':
			name = strings.TrimRight(sg[1:], "?")
		case sg[0] == '[' && sg[len(sg)-1] == ']':
			name = strings.TrimPrefix(strings.Trim(sg, "[]"), "...")
			if name == "" || name[0] >= '0' && name[0] <= '9' {
				return v // an index such as [0], not a parameter
			}
		default:
			continue
		}
		ok := true
		for j := 0; j < len(name); j++ {
			if c := name[j]; !(c < 0x80 && isIdentByte(c)) {
				ok = false
				break
			}
		}
		if !ok || name == "" {
			return v
		}
		segs[i] = hole(name)
	}
	return strings.Join(segs, "/") + query
}

func (e *env) addClassified(c *collector, v string, cls strClass, raw string) {
	p := probe(v)
	var u string
	var ok bool
	switch cls {
	case clsRel:
		base := e.page
		if scriptish(p) {
			base = e.script
		}
		if v[0] == '.' {
			u, ok = resolve(base, v)
		} else {
			u, ok = resolveBare(base, v)
		}
	case clsAPI:
		// A bare api/v1/users is almost always appended to an origin or a
		// "/" base, so it is anchored at the root.
		u, ok = resolve(e.page, "/"+v)
	default:
		u, ok = resolve(e.page, v)
	}
	if !ok {
		return
	}
	conf := discover.Inferred
	tmpl := hasHole(v)
	if cls == clsAbs && !tmpl {
		conf = discover.Declared
	}
	c.add(cand{Candidate: discover.Candidate{
		URL: u, Kind: kindFor(p, cls), Tag: "string", Conf: conf, Template: tmpl,
	}, raw: raw})
}

// resolveBare resolves a relative path that has no ./ prefix, such as
// "assets/chunk-1.js". Bundlers write such names relative to their output
// root, not to the referencing file; when the base path already contains the
// first segment as a directory, the name is resolved against the parent of
// that directory.
func resolveBare(base *url.URL, v string) (string, bool) {
	if base == nil {
		return "", false
	}
	if i := strings.IndexByte(v, '/'); i > 0 && !hasHole(v[:i]) {
		dir := "/" + v[:i] + "/"
		if j := strings.Index(base.Path, dir); j >= 0 {
			b := *base
			b.Path, b.RawPath, b.RawQuery = base.Path[:j+1], "", ""
			return resolve(&b, v)
		}
	}
	return resolve(base, v)
}

// rebaseStatic moves "static/..." names that were resolved against the
// page's directory under the page's asset base.
func rebaseStatic(cs []discover.Candidate, page *url.URL, base string) {
	if page == nil {
		return
	}
	bu, err := url.Parse(base)
	if err != nil || bu.Host != page.Host {
		return
	}
	dir := page.Path[:strings.LastIndexByte(page.Path, '/')+1]
	if dir == bu.Path {
		return
	}
	from := page.Scheme + "://" + page.Host + dir + "static/"
	to := strings.TrimSuffix(base, "/") + "/static/"
	for i := range cs {
		if strings.HasPrefix(cs[i].URL, from) {
			cs[i].URL = to + cs[i].URL[len(from):]
		}
	}
}
