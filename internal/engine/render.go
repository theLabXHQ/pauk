package engine

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/theLabXHQ/pauk/internal/discover"
	htmlx "github.com/theLabXHQ/pauk/internal/extract/html"
	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/render"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// renderer is the selective browser tier.
//
// The HTTP engine fetches every page. A page is additionally rendered when
// its HTML suggests that links or requests are produced by JavaScript, and,
// as an audit, the first time each URL shape is seen. A URL shape whose
// renders stop yielding anything new is no longer rendered.
type renderer struct {
	mu    sync.Mutex
	br    *render.Browser
	proxy *render.Proxy
	// The render queue. Pages wait here, not in the HTTP workers, so that
	// fetching goes on at full speed while the browser works.
	qmu     sync.Mutex
	qcond   *sync.Cond
	queue   []*renderTask
	closed  bool
	wg      sync.WaitGroup
	shapes  map[string]*shapeState
	clicked map[string]int // host|control signature -> clicks so far
	// signingIn is set while the sign-in flow runs: it may send the
	// non-GET requests a login needs.
	signingIn atomic.Bool
	resign    atomic.Bool // the next sign-in replaces the session the HTTP engine holds
	signedIn  atomic.Bool
	count     atomic.Int64
	failed    atomic.Int64
	restart   int
}

type shapeState struct {
	renders int
	barren  int // consecutive renders that found nothing new
}

func (e *Engine) startRenderer(ctx context.Context) error {
	px, err := render.StartProxy(e.dialer.DialContext, e.cfg.Proxy)
	if err != nil {
		return err
	}
	px.Check = e.dialer.CheckProxied
	px.AllowMethod = func(method string, u *url.URL) bool {
		in, _ := e.scope.Decide(u)
		return in && (e.cfg.RenderUnsafe || e.rend.signingIn.Load())
	}
	r := &renderer{proxy: px, shapes: map[string]*shapeState{}, clicked: map[string]int{}}
	r.qcond = sync.NewCond(&r.qmu)
	e.rend = r
	br, err := e.launchBrowser(ctx, px)
	if err != nil {
		px.Close()
		e.rend = nil
		return err
	}
	r.br = br
	if e.cfg.Render != "off" {
		for i := 0; i < e.cfg.RenderPages; i++ {
			r.wg.Add(1)
			go e.renderWorker()
		}
	}
	return nil
}

// renderTask is one page waiting for the browser. tail completes the page's
// record after the render, or without one when the crawl was stopped.
type renderTask struct {
	j    *job
	r    *output.Record
	st   *shapeState
	tail func()
}

// queueRender hands a page to the browser tier. The scheduler is told that
// work is outstanding, since a render usually discovers new URLs.
func (e *Engine) queueRender(t *renderTask) {
	rd := e.rend
	e.sch.Hold()
	rd.qmu.Lock()
	rd.queue = append(rd.queue, t)
	rd.qmu.Unlock()
	rd.qcond.Signal()
}

func (e *Engine) renderWorker() {
	rd := e.rend
	defer rd.wg.Done()
	for {
		rd.qmu.Lock()
		for len(rd.queue) == 0 && !rd.closed {
			rd.qcond.Wait()
		}
		if len(rd.queue) == 0 {
			rd.qmu.Unlock()
			return
		}
		t := rd.queue[0]
		rd.queue[0] = nil
		rd.queue = rd.queue[1:]
		rd.qmu.Unlock()
		func() {
			defer e.sch.Release()
			defer func() {
				if p := recover(); p != nil {
					e.count(e.errs, "parser-panic")
				}
			}()
			func() {
				// A failure while rendering must still leave the record.
				defer func() {
					if p := recover(); p != nil {
						e.count(e.errs, "parser-panic")
					}
				}()
				if e.ctx.Err() == nil {
					e.renderAndGate(e.ctx, t.j, t.r, t.st)
				}
			}()
			t.tail()
			e.releaseRoutes(urlx.HostKey(t.j.u))
		}()
	}
}

// drainRenders ends the render workers once everything queued is done.
func (e *Engine) drainRenders() {
	rd := e.rend
	if rd == nil || rd.qcond == nil {
		return
	}
	rd.qmu.Lock()
	rd.closed = true
	rd.qmu.Unlock()
	rd.qcond.Broadcast()
	rd.wg.Wait()
}

// launchBrowser starts a browser and, when a sign-in flow is configured,
// replays it, so that a browser restarted after a crash is signed in again.
func (e *Engine) launchBrowser(ctx context.Context, px *render.Proxy) (*render.Browser, error) {
	br, err := render.Launch(ctx, render.Options{
		Path:        e.cfg.BrowserPath,
		Proxy:       px.Addr(),
		ProxyAuth:   px.Auth(),
		NoSandbox:   e.cfg.NoSandbox,
		UserAgent:   e.cfg.UserAgent,
		PageTime:    e.cfg.RenderTimeout,
		Decide:      e.decideBrowserRequest,
		Interact:    e.cfg.Interact,
		MaxClicks:   e.cfg.RenderClicks,
		MayClick:    e.mayClick,
		TrustedHost: func(u *url.URL) bool { ok, _ := e.scope.Decide(u); return ok },
		Headers: func(u *url.URL) map[string]string {
			if len(e.cfg.Headers) == 0 {
				return nil
			}
			if ok, _ := e.scope.Decide(u); !ok {
				return nil // nothing the user configured leaves the scope
			}
			creds := e.credsFor(e.ctx, u)
			m := make(map[string]string, len(e.cfg.Headers))
			for k, v := range e.cfg.Headers {
				if creds || !fetch.Sensitive(k) {
					m[k] = strings.Join(v, ", ")
				}
			}
			return m
		},
	})
	if err != nil || e.cfg.AuthFlow == nil {
		return br, err
	}
	if err := e.signIn(ctx, br); err != nil {
		br.Close()
		return nil, err
	}
	return br, nil
}

// signIn replays the recorded flow and hands the resulting session to the
// HTTP engine: cookies of in-scope hosts, and the Authorization header the
// application sent after signing in, if it uses one.
func (e *Engine) signIn(ctx context.Context, br *render.Browser) error {
	e.rend.signingIn.Store(true)
	res, err := br.RunFlow(ctx, e.cfg.AuthFlow)
	e.rend.signingIn.Store(false)
	if err != nil {
		return err
	}
	if e.rend.signedIn.Load() && !e.rend.resign.Swap(false) {
		return nil // a restart: the HTTP engine already has the session
	}
	e.rend.signedIn.Store(true)
	n := 0
	for _, c := range res.Cookies {
		host := strings.TrimPrefix(c.Domain, ".")
		scheme := "http"
		if c.Secure {
			scheme = "https"
		}
		cu := &url.URL{Scheme: scheme, Host: host, Path: "/"}
		if ok, _ := e.scope.Decide(cu); !ok {
			continue
		}
		hc := &http.Cookie{Name: c.Name, Value: c.Value, Path: c.Path, Secure: c.Secure, HttpOnly: c.HTTPOnly}
		if len(c.Value) >= 16 {
			e.red.add(c.Value) // a session identifier
		}
		if strings.HasPrefix(c.Domain, ".") {
			hc.Domain = c.Domain
		}
		e.client.SetCookies(cu, []*http.Cookie{hc})
		n++
	}
	if res.Authorization == "" && res.StorageToken != "" {
		// The application keeps a token in web storage and did not use it
		// during the flow. Sending it as a bearer token is a guess, and the
		// usual convention.
		res.Authorization = "Bearer " + res.StorageToken
		e.cfg.Logf("sign-in flow: using the token stored under %q as a bearer token for in-scope requests", res.StorageKey)
	}
	if res.Authorization != "" {
		e.client.SetHeader("Authorization", res.Authorization)
		e.red.addHeader("Authorization", res.Authorization)
	}
	e.cfg.Logf("sign-in flow: %d steps replayed, %d cookies taken over, authorization header: %v; ended at %s",
		res.Steps, n, res.Authorization != "", res.FinalURL)
	if n == 0 && res.Authorization == "" {
		e.cfg.Logf("sign-in flow left no cookie and no Authorization header for the target; the crawl may be anonymous")
	}
	return nil
}

// mayClick lets the same control be clicked at most twice per host: menus
// and headers repeat on every page and need not be tried on each.
func (e *Engine) mayClick(host, sig string) bool {
	rd := e.rend
	rd.mu.Lock()
	defer rd.mu.Unlock()
	k := host + "|" + sig
	if rd.clicked[k] >= 2 {
		return false
	}
	rd.clicked[k]++
	return true
}

func (e *Engine) stopRenderer() {
	if e.rend == nil {
		return
	}
	e.rend.mu.Lock()
	if e.rend.br != nil {
		e.rend.br.Close()
	}
	e.rend.mu.Unlock()
	e.rend.proxy.Close()
}

// decideBrowserRequest is the policy for requests a rendered page makes.
func (e *Engine) decideBrowserRequest(u *url.URL, method, rtype string, isNav bool) render.Verdict {
	if e.unsafeGET(u) {
		// What the crawler would not request itself, a click does not
		// request either: the URL is recorded, not sent.
		return render.Block
	}
	if isNav {
		return render.Allow
	}
	switch rtype {
	case "Image", "Media", "Font":
		return render.Block // not needed to discover anything
	}
	in, _ := e.scope.Decide(u)
	switch method {
	case "GET", "HEAD", "OPTIONS":
	default:
		// A page may send state-changing requests on load. They are
		// recorded as findings and not let through.
		if !in || !(e.cfg.RenderUnsafe || e.rend.signingIn.Load()) {
			return render.Block
		}
	}
	if in {
		return render.Allow
	}
	// Out of scope: only what the page needs in order to run at all.
	if (rtype == "Script" || rtype == "Stylesheet") && !e.cfg.RenderStrict {
		return render.Allow
	}
	return render.Block
}

// needsRender scores the static HTML: does it look like the content is
// produced by JavaScript?
func needsRender(res *discover.Result) bool {
	if res.EmptyMount || res.NoScriptJS {
		return true
	}
	return hasScripts(res) && res.Anchors < 3 && res.TextBytes < 400
}

// hasScripts reports whether the page runs any JavaScript at all. A page
// without scripts renders to exactly what the HTTP engine already saw.
func hasScripts(res *discover.Result) bool {
	if res.ScriptBytes > 0 || len(res.InlineScripts) > 0 {
		return true
	}
	for i := range res.Candidates {
		if res.Candidates[i].Kind == discover.KindScript {
			return true
		}
	}
	return false
}

// maybeRender renders the page behind j when the policy says so and gates
// everything the browser saw.
func (e *Engine) maybeRender(ctx context.Context, j *job, res *discover.Result, r *output.Record) {
	rd := e.rend
	if rd == nil || e.cfg.Render == "off" {
		return
	}
	switch j.cand.Kind {
	case discover.KindScript, discover.KindSourceMap, discover.KindResource, discover.KindMeta:
		// HTML where a script, a style sheet or a sitemap was expected is an
		// error page or a catch-all answer, not a page of the application.
		r.Reason = "html-for-non-page"
		return
	}
	tmpl, _ := urlx.Template(j.u)
	key := urlx.HostKey(j.u) + tmpl
	rd.mu.Lock()
	st := rd.shapes[key]
	if st == nil {
		st = &shapeState{}
		rd.shapes[key] = st
	}
	// Render when the HTML looks script-driven, and once per URL shape as an
	// audit, because a complete-looking page can still call APIs on load.
	want := e.cfg.Render == "always" || needsRender(res) || (st.renders == 0 && hasScripts(res))
	if st.renders >= 2 && st.barren >= 2 {
		want = false // this URL shape has stopped paying for its renders
	}
	if want && r.Duplicate && (j.cand.Conf == discover.Inferred || j.cand.Source == "known") {
		// A guessed path that returns a page already seen byte for byte is
		// almost always a catch-all answer (an application shell served for
		// every unknown path). Links the site itself declares are different:
		// a path-routed application serves one shell for all its real routes.
		want = false
		r.Reason = "duplicate-of-seen-page"
	}
	if want && e.cfg.RenderMax > 0 && rd.count.Load() >= int64(e.cfg.RenderMax) {
		want = false
		r.Reason = "render-budget"
	}
	if want {
		st.renders++
		rd.count.Add(1)
		e.renderedLive.Add(1)
	}
	rd.mu.Unlock()
	if want {
		j.render = st
	}
}

// routeShape returns the render-policy key of a client-side route.
func routeShape(u *url.URL) string {
	frag := strings.TrimPrefix(u.Fragment, "!")
	if i := strings.IndexByte(frag, '?'); i >= 0 {
		frag = frag[:i]
	}
	tmpl, _ := urlx.Template(&url.URL{Path: frag})
	return urlx.HostKey(u) + u.EscapedPath() + "#" + tmpl
}

// gateRoute handles URLs whose fragment is a client-side route ("#/users",
// "#!/users"). To a server they are all the same document, so they are not
// fetched; each new one is loaded in the browser. It reports whether raw was
// such a URL, and whether it was new.
func (e *Engine) gateRoute(raw string, parent *job) (isRoute, fresh bool) {
	pu, err := url.Parse(raw)
	if err != nil || !(strings.HasPrefix(pu.Fragment, "/") || strings.HasPrefix(pu.Fragment, "!/")) {
		return false, false
	}
	base, err := urlx.Parse(raw)
	if err != nil {
		return false, false
	}
	if pu.Fragment == "/" || pu.Fragment == "!/" {
		return true, false // the default route: the document itself, already known
	}
	// A catch-all server gives the application's shell at every path, so
	// the same routes turn up under each path a link happens to name. When
	// the document is byte for byte one that routes were already read
	// from, the route belongs to that first document.
	if parent.bodyHash != 0 && parent.u != nil && urlx.Canonical(parent.u, e.canon) == urlx.Canonical(base, e.canon) {
		host := urlx.HostKey(base)
		// HTML that came back for a sitemap, a script or an image is not a
		// document of the application, and neither is a guessed path read
		// before the seed's own document is known: their routes, if real,
		// are read from the application's own pages.
		switch parent.cand.Kind {
		case discover.KindScript, discover.KindSourceMap, discover.KindMeta, discover.KindResource:
			return true, false
		}
		if parent.cand.Conf == discover.Inferred && !parent.seed {
			e.mu.Lock()
			_, known := e.seedDoc[host]
			e.mu.Unlock()
			if !known {
				return true, false
			}
		}
		e.mu.Lock()
		m := e.hashDocs[host]
		if m == nil {
			m = map[uint64]string{}
			e.hashDocs[host] = m
		}
		first, seen := m[parent.bodyHash]
		// The seed's own document comes first whatever the order in which
		// pages were read: a guessed path that returns the shell must not
		// become the place the application's routes are listed under.
		if sd, ok := e.seedDoc[host]; ok && sd.body == parent.bodyHash {
			first, seen = sd.url, true
		}
		if !seen && len(m) < 256 {
			m[parent.bodyHash] = base.String()
		}
		e.mu.Unlock()
		if seen && first != base.String() {
			if fu, err := urlx.Parse(first); err == nil {
				base = fu
			}
		}
	}
	ru := *base
	ru.Fragment = pu.Fragment
	if !e.strs.Add("r|" + urlx.Canonical(base, e.canon) + "#" + pu.Fragment) {
		return true, false
	}
	// The application routes by fragment. Route names that static analysis
	// read from its route table can now be tried the same way.
	host := urlx.HostKey(base)
	e.mu.Lock()
	var pending []string
	if _, known := e.hashBase[host]; !known {
		e.hashBase[host] = base.String()
		pending = e.routeNames[host]
	}
	e.mu.Unlock()
	for _, name := range pending {
		if strings.Contains(name, "{") {
			e.emitRouteTemplate(base.String()+"#"+name, parent)
		} else {
			e.gateRoute(base.String()+"#"+name, parent)
		}
	}
	depth := parent.depth + 1
	parentURL := ""
	if parent.u != nil {
		parentURL = parent.u.String()
	}
	c := discover.Candidate{URL: ru.String(), Kind: discover.KindRoute, Source: "browser", Tag: "route", Conf: discover.Observed}
	r := recordFor(&c, ru.String(), depth, parentURL)
	rd := e.rend
	switch ok, rule := e.scope.Decide(base); {
	case !ok:
		r.Disposition, r.Reason = output.OutOfScope, rule
	case depth > e.cfg.MaxDepth:
		r.Disposition = output.DepthLimit
	case rd == nil || e.cfg.Render == "off":
		r.Disposition, r.Reason = output.Route, "not-rendered"
	}
	if r.Disposition != "" {
		e.emit(r)
		return true, true
	}
	j := &job{u: &ru, depth: depth, hops: parent.hops, parent: parentURL, cand: c, route: true}
	if !e.sch.Push(&sched.Item{Host: urlx.HostKey(base), Prio: depth*3 + 2, V: j}) {
		r.Disposition, r.Reason = output.Route, "not-rendered"
		e.emit(r)
	}
	return true, true
}

// processRoute queues one client-side route for the browser. It reports
// whether the route was queued; if not, its record has been written.
func (e *Engine) processRoute(j *job) bool {
	r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
	r.Disposition = output.Route
	rd := e.rend
	key := routeShape(j.u)
	rd.mu.Lock()
	st := rd.shapes[key]
	if st == nil {
		st = &shapeState{}
		rd.shapes[key] = st
	}
	switch {
	case st.renders >= 2 && st.barren >= 2:
		r.Reason = "route-shape-saturated"
	case e.cfg.RenderMax > 0 && rd.count.Load() >= int64(e.cfg.RenderMax):
		r.Reason = "render-budget"
	default:
		st.renders++
		rd.count.Add(1)
		e.renderedLive.Add(1)
	}
	rd.mu.Unlock()
	if r.Reason != "" {
		e.emit(r)
		return false
	}
	e.queueRender(&renderTask{j: j, r: r, st: st, tail: func() {
		e.emit(r)
		e.releaseHolds(j)
	}})
	return true
}

// renderAndGate loads j.u in the browser and gates everything it saw.
func (e *Engine) renderAndGate(ctx context.Context, j *job, r *output.Record, st *shapeState) {
	rd := e.rend
	page, err := e.renderOnce(ctx, j.u)
	if err != nil {
		rd.failed.Add(1)
		e.count(e.errs, "render")
		return
	}
	r.Rendered = true
	r.Clicks = page.Clicks
	gain := 0
	final := j.u
	if fu, err := urlx.Parse(page.FinalURL); err == nil {
		final = fu
	}
	for _, q := range page.Requests {
		c := discover.Candidate{URL: q.URL, Method: q.Method, Source: "browser", Tag: strings.ToLower(q.Type),
			Conf: discover.Observed, HeaderNames: q.HeaderNames, BodyKeys: q.BodyKeys}
		if c.Method == "GET" {
			c.Method = ""
		}
		if strings.HasSuffix(q.URL, "/favicon.ico") {
			// The browser asks for this by itself; the site did not name it.
			c.Conf = discover.Inferred
		}
		switch q.Type {
		case "Script":
			c.Kind = discover.KindScript
		case "Stylesheet", "Image", "Font", "Media":
			c.Kind = discover.KindResource
		case "WebSocket":
			c.Kind = discover.KindWebSocket
		case "Document":
			c.Kind = discover.KindLink
		default:
			c.Kind = discover.KindAPI
		}
		if e.gate(c, j) {
			gain++
		}
	}
	link := func(raw, tag string) {
		isRoute, fresh := e.gateRoute(raw, j)
		if !isRoute {
			fresh = e.gate(discover.Candidate{URL: raw, Kind: discover.KindLink, Source: "browser", Tag: tag, Conf: discover.Observed}, j)
			if !fresh {
				e.clientRoute(raw, tag, j)
			}
		}
		if fresh {
			gain++
		}
	}
	for _, route := range page.Routes {
		link(route, "route")
	}
	for _, l := range page.Links {
		link(l, "a")
	}
	if page.HTML != "" {
		dom, _ := htmlx.Extract(strings.NewReader(page.HTML), final, htmlx.Options{})
		for _, c := range dom.Candidates {
			c.Source = "dom"
			if e.gate(c, j) {
				gain++
			}
		}
		for i := range dom.Forms {
			f := &dom.Forms[i]
			if e.strs.Add("f|" + f.Method + "|" + f.Action) {
				e.emit(&output.Record{Type: "form", URL: f.Action, Method: f.Method, Source: "dom", Tag: "form",
					Parent: j.u.String(), Depth: j.depth + 1, Disposition: "reported", Form: f})
			}
		}
	}
	r.RenderGain = gain
	rd.mu.Lock()
	if gain == 0 {
		st.barren++
	} else {
		st.barren = 0
	}
	rd.mu.Unlock()
}

// renderOnce renders u, restarting the browser once if it has died.
func (e *Engine) renderOnce(ctx context.Context, u *url.URL) (*render.Page, error) {
	rd := e.rend
	rd.mu.Lock()
	br := rd.br
	if br == nil || !br.Alive() {
		if rd.restart >= 5 {
			rd.mu.Unlock()
			return nil, context.Canceled
		}
		rd.restart++
		if br != nil {
			br.Close()
		}
		nb, err := e.launchBrowser(ctx, rd.proxy)
		if err != nil {
			rd.br = nil
			rd.mu.Unlock()
			return nil, err
		}
		rd.br, br = nb, nb
		e.cfg.Logf("browser restarted")
	}
	rd.mu.Unlock()
	return br.Render(ctx, u)
}

// maxRouteNames bounds the route names remembered per host.
const maxRouteNames = 500

// noteRouteName remembers a path that static analysis read from a client-side
// route table. Whether the application reaches it as /name or as #/name is
// not visible in the table; once fragment routing has been observed on the
// host, the name is loaded as a fragment route too.
func (e *Engine) noteRouteName(u *url.URL, parent *job) {
	if u.Path == "" || u.Path == "/" || !e.strs.Add("rn|"+urlx.HostKey(u)+u.Path) {
		return
	}
	host := urlx.HostKey(u)
	e.mu.Lock()
	base := e.hashBase[host]
	if base == "" && len(e.routeNames[host]) < maxRouteNames {
		e.routeNames[host] = append(e.routeNames[host], u.Path)
	}
	e.mu.Unlock()
	if base != "" {
		e.gateRoute(base+"#"+u.Path, parent)
	}
}

// noteRouteTemplate is noteRouteName for a route with parameters, such as
// /orders/{id}: it cannot be loaded, and is reported in its fragment form
// once the application is known to route by fragment. It reports whether
// the host is known to route by fragment.
func (e *Engine) noteRouteTemplate(raw string, parent *job) bool {
	i := strings.Index(raw, "://")
	if i < 0 {
		return false
	}
	j := strings.IndexByte(raw[i+3:], '/')
	if j < 0 {
		return false
	}
	host, path := raw[:i+3+j], raw[i+3+j:]
	e.mu.Lock()
	base := e.hashBase[host]
	e.mu.Unlock()
	if !e.strs.Add("rn|" + host + path) {
		return base != ""
	}
	e.mu.Lock()
	if base = e.hashBase[host]; base == "" && len(e.routeNames[host]) < maxRouteNames {
		e.routeNames[host] = append(e.routeNames[host], path)
	}
	e.mu.Unlock()
	if base != "" {
		e.emitRouteTemplate(base+"#"+path, parent)
	}
	return base != ""
}

func (e *Engine) emitRouteTemplate(u string, parent *job) {
	if !e.strs.Add("t||" + u) {
		return
	}
	parentURL := ""
	if parent.u != nil {
		parentURL = parent.u.String()
	}
	c := discover.Candidate{URL: u, Kind: discover.KindRoute, Source: "js", Tag: "route", Conf: discover.Inferred, Template: true}
	r := recordFor(&c, u, parent.depth+1, parentURL)
	r.Disposition = output.Template
	e.emit(r)
}

// clientRoute lists a URL that the rendered application links to and that
// was judged soft-404 when it was fetched: on a single-page application
// with a catch-all server the shell page is exactly what a route of the
// client router returns. Each URL is listed this way once.
func (e *Engine) clientRoute(raw, tag string, j *job) {
	u, err := urlx.Parse(raw)
	if err != nil {
		return
	}
	k := urlx.Canonical(u, e.canon)
	e.mu.Lock()
	soft := e.softURLs[k]
	e.mu.Unlock()
	if !soft || !e.strs.Add("cr|"+k) {
		return
	}
	c := discover.Candidate{URL: u.String(), Kind: discover.KindRoute, Source: "browser", Tag: tag, Conf: discover.Observed}
	r := recordFor(&c, u.String(), j.depth+1, j.u.String())
	r.Disposition, r.Reason = output.Route, "client-route"
	e.emit(r)
}

// unsafeGET reports whether a GET of u is held back: it would end a session
// or perform a destructive action. --follow-risky lifts it.
func (e *Engine) unsafeGET(u *url.URL) bool {
	if e.cfg.FollowRisky {
		return false
	}
	if dangerGET(u) || e.authed && riskyGET(u) {
		return true
	}
	return (e.authed || e.client.HasCookies(u)) && endsSession(u)
}

// hashRoutingSeen records that a script of the page configures routing by
// fragment. The route names read so far, and from now on, are listed as
// fragment routes of the host's application document (loaded in the
// browser when there is one), without waiting to see a fragment route in a
// rendered page.
func (e *Engine) hashRoutingSeen(page *url.URL, parent *job) {
	if page == nil {
		return
	}
	host := urlx.HostKey(page)
	e.mu.Lock()
	_, known := e.hashBase[host]
	doc := ""
	if sd, ok := e.seedDoc[host]; ok {
		doc = sd.url
	}
	e.mu.Unlock()
	if known {
		return
	}
	if doc == "" {
		b := *page
		b.Fragment, b.RawFragment, b.RawQuery = "", "", ""
		doc = b.String()
	}
	e.mu.Lock()
	var pending []string
	if _, ok := e.hashBase[host]; !ok {
		e.hashBase[host] = doc
		pending = e.routeNames[host]
	}
	e.mu.Unlock()
	for _, name := range pending {
		if strings.Contains(name, "{") {
			e.emitRouteTemplate(doc+"#"+name, parent)
		} else {
			e.gateRoute(doc+"#"+name, parent)
		}
	}
}
