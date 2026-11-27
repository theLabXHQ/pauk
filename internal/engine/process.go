package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html/charset"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/export"
	htmlx "github.com/theLabXHQ/pauk/internal/extract/html"
	jsx "github.com/theLabXHQ/pauk/internal/extract/js"
	"github.com/theLabXHQ/pauk/internal/extract/meta"
	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/simhash"
	"github.com/theLabXHQ/pauk/internal/urlx"
	"golang.org/x/net/publicsuffix"
)

const maxRedirectHops = 10

// processSafe runs process and converts any panic it does not catch itself
// (for example in a transport or decompression dependency handling a hostile
// response, before the parser-level recover is in scope) into a dropped URL,
// so one bad response can never crash the whole crawl.
func (e *Engine) processSafe(ctx context.Context, j *job) (o sched.Outcome) {
	defer func() {
		if p := recover(); p != nil {
			e.count(e.errs, "worker-panic")
			o = sched.Outcome{Result: sched.OK}
		}
	}()
	return e.process(ctx, j)
}

// process fetches one job and feeds what it finds back through the gate.
func (e *Engine) process(ctx context.Context, j *job) (out sched.Outcome) {
	if j.u != nil && j.us == "" {
		j.us = j.u.String() // before any link of the page is gated
	}
	// A page handed to the render queue keeps its parameter groups open
	// until the browser is done with it; the queue releases them then.
	queued := false
	defer func() {
		if !queued {
			e.releaseHolds(j)
		}
	}()
	if j.seed {
		defer func() {
			if !j.moved {
				e.seedRead(urlx.HostKey(j.u))
			}
		}()
	}
	if j.route {
		queued = e.processRoute(j)
		return sched.Outcome{Result: sched.OK}
	}
	if j.ext {
		return e.processExternal(ctx, j)
	}
	if j.ws {
		return e.processWS(ctx, j)
	}
	if j.tmpl != "" {
		// The template may have been found pointless while this job waited.
		e.mu.Lock()
		p := e.params[j.tmpl]
		sat := p != nil && p.saturated
		e.mu.Unlock()
		if sat {
			r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
			r.Disposition = output.TemplateDup
			e.memberDone(j, r, 0)
			return sched.Outcome{Result: sched.OK, NoRequest: true}
		}
	}
	if j.class != "" && j.cand.Kind != discover.KindRedirect {
		// The kind of guess may have been found to miss while this job
		// waited: guesses found together (two commented-out links on each
		// of a thousand pages) are queued before the first answers. Not the
		// target of a guess the server answered with a redirect: the server
		// named it. /api-docs redirected to /api-docs/ (a Swagger UI) had
		// its target dropped when /v2/api-docs and /v3/api-docs answered
		// 404 first, in some runs.
		e.mu.Lock()
		low := e.guessLow(j)
		e.mu.Unlock()
		if low {
			r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
			r.Disposition = output.LowYield
			e.deferKey(j.key, deferGuess)
			e.memberDone(j, r, 0)
			return sched.Outcome{Result: sched.OK, NoRequest: true}
		}
	}
	if j.ptmpl != "" && e.cfg.TemplateCap > 0 {
		// Its path template may have been verified, and its sample filled,
		// while this job waited.
		e.mu.Lock()
		pt := e.ptmpls[j.ptmpl]
		full := pt != nil && pt.verified && pt.n >= e.cfg.TemplateCap
		e.mu.Unlock()
		if full {
			r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
			r.Disposition = output.TemplateSampled
			e.memberDone(j, r, 0)
			return sched.Outcome{Result: sched.OK, NoRequest: true}
		}
	}
	if out, done := e.leafLow(j); done {
		return out
	}
	if out, done := e.sinkSkip(j); done {
		return out
	}
	if !e.addAlias(j) {
		r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
		r.Disposition, r.Reason = output.TemplateDup, "alias-duplicate"
		e.memberDone(j, r, 0)
		return sched.Outcome{Result: sched.OK, NoRequest: true}
	}
	if !e.addSlash(j) {
		r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
		r.Disposition, r.Reason = output.TemplateDup, "slash-duplicate"
		e.memberDone(j, r, 0)
		return sched.Outcome{Result: sched.OK, NoRequest: true}
	}
	method := http.MethodGet
	if j.head {
		method = http.MethodHead
	}
	if e.cfg.ObeyRobots && !e.robotsAllow(ctx, j.u) {
		// The not-found probes too: a made-up path under a disallowed
		// directory is still a request to it (reqres.in's /api/, joomla.org's
		// /media/). The probe goes unanswered, as when it fails.
		switch {
		case j.probe != nil:
			e.probeDone(j.probe, nil)
		case j.cal != nil:
			e.calDone(j.cal, nil, nil)
		default:
			e.robotsRecord(j)
		}
		return sched.Outcome{Result: sched.OK, NoRequest: true} // not sent: no budget spent
	}
	level := fetch.PlainHeaders
	if e.credsFor(ctx, j.u) {
		level = fetch.AllHeaders
	}
	// The body is reserved at its largest before the request and at its
	// real size after it, until this job is done with it.
	held := e.bodyEstimate()
	if j.head {
		held = 0
	}
	if !e.flight.acquire(ctx, held) {
		return sched.Outcome{Result: sched.Failed}
	}
	defer func() { e.flight.adjust(-held) }()
	var resp *fetch.Response
	var err error
	if j.body != nil {
		method = j.body.Method
		resp, err = e.client.DoBody(ctx, method, j.u, level, j.body.Type, []byte(j.body.Data))
	} else {
		resp, err = e.client.Do(ctx, method, j.u, level)
	}
	e.requests.Add(1)
	if resp != nil {
		e.flight.adjust(int64(len(resp.Body)) - held)
		held = int64(len(resp.Body))
		e.noteBodySize(held)
		j.lat = resp.Elapsed
		e.noteAddr(j.u, resp)
		if n := e.bytes.Add(int64(len(resp.Body))); e.cfg.MaxBytes > 0 && n >= e.cfg.MaxBytes && e.bytesOut.CompareAndSwap(false, true) {
			e.sch.Exhaust("budget-bytes")
		}
	}
	if err != nil {
		class := fetch.Classify(err)
		e.count(e.errs, string(class))
		j.err = err.Error()
		if j.cal != nil && !class.Retryable() {
			e.calDone(j.cal, nil, nil)
			return sched.Outcome{Result: sched.OK}
		}
		if class == fetch.ClassBlocked {
			if j.probe != nil {
				e.probeDone(j.probe, nil)
				return sched.Outcome{Result: sched.OK}
			}
			r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
			r.Disposition, r.Error = output.Blocked, j.err
			e.memberDone(j, r, 0)
			return sched.Outcome{Result: sched.OK}
		}
		if class.Retryable() && j.body == nil {
			return sched.Outcome{Result: sched.Failed}
		}
		// A request with a body is not repeated: it may not be idempotent.
		return sched.Outcome{Result: sched.Fatal}
	}
	if e.cfg.StoreDir != "" && j.probe == nil && j.cal == nil {
		e.store(method, j.u, resp)
	}
	if e.cfg.HAR != nil {
		e.cfg.HAR.Add(&export.Exchange{Method: method, URL: j.u, Started: resp.Started, ReqHeader: resp.ReqHeader,
			Status: resp.Status, Proto: resp.Proto, RespHeader: resp.Header, ContentType: resp.ContentType,
			Body: resp.Body, Truncated: resp.Truncated, Wait: resp.Elapsed, Total: resp.Total})
	}
	e.cmu.Lock()
	e.status[resp.Status]++
	e.cmu.Unlock()
	if j.probe == nil && j.cal == nil {
		e.allowMethods(j, resp.Header, resp.Status)
	}
	if e.authed && level == fetch.AllHeaders && j.probe == nil && j.cal == nil {
		e.sessionNote(j, resp.Status, resp.Header.Get("Location"))
	}
	if (resp.Status == http.StatusTooManyRequests || resp.Status == http.StatusServiceUnavailable) &&
		!j.refusedRead && j.probe == nil && j.cal == nil && len(resp.Body) > 0 && strings.Contains(resp.ContentType, "html") {
		// A maintenance or rate-limit page may name a status page or a
		// way round; it is read once, whatever happens to the request.
		j.refusedRead = true
		if res, err := htmlx.Extract(bytes.NewReader(resp.Body), j.u, htmlx.Options{}); err == nil {
			for _, c := range res.Candidates {
				e.gate(c, j)
			}
		}
	}
	if isChallenge(resp) {
		return e.challengeOutcome(ctx, j)
	}
	if e.blocked(ctx, j, resp) {
		return blockOutcome(j)
	}
	if j.probe == nil && j.cal == nil && j.body == nil && !j.head {
		e.noteAnswer(j.u, resp)
	}
	switch resp.Status {
	case http.StatusTooManyRequests:
		j.err = http.StatusText(resp.Status)
		route := e.routeLimited(j.u, resp)
		return sched.Outcome{Result: sched.Throttled, RetryAfter: fetch.RetryAfter(resp.Header, 2*time.Minute), OneURL: route, Route: route}
	case http.StatusServiceUnavailable:
		// With Retry-After the server asks for a pause. Without it, 503 is
		// as often one broken page as a busy host, and is treated like the
		// other gateway errors below.
		if ra := fetch.RetryAfter(resp.Header, 2*time.Minute); ra > 0 {
			j.err = http.StatusText(resp.Status)
			return sched.Outcome{Result: sched.Throttled, RetryAfter: ra, OneURL: true}
		}
		fallthrough
	case http.StatusBadGateway, http.StatusGatewayTimeout, http.StatusRequestTimeout:
		// Often transient: try again before recording the answer.
		if j.probe == nil && j.body == nil && j.tries < e.cfg.Retries {
			j.tries++
			j.err = http.StatusText(resp.Status)
			return sched.Outcome{Result: sched.Failed}
		}
	}
	if j.probe != nil {
		e.probeDone(j.probe, resp)
		return sched.Outcome{Result: sched.OK}
	}
	if j.cal != nil {
		e.calDone(j.cal, j.u, resp)
		return sched.Outcome{Result: sched.OK}
	}

	r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
	r.Disposition = output.Fetched
	r.Status, r.ContentType, r.Length, r.Truncated = resp.Status, resp.ContentType, len(resp.Body), resp.Truncated
	r.DurationMs, r.Proto = resp.Total.Milliseconds(), resp.Proto
	if j.head {
		r.Verified = "head"
	}

	// A parser bug must cost one document, never the crawl.
	defer func() {
		if p := recover(); p != nil {
			e.count(e.errs, "parser-panic")
			r.Error = "parser panic"
			e.memberDone(j, r, 0)
			out = sched.Outcome{Result: sched.OK}
		}
	}()

	if resp.Status >= 300 && resp.Status < 400 {
		if loc := resp.Header.Get("Location"); loc != "" && j.hops < maxRedirectHops {
			if lu, err := j.u.Parse(loc); err == nil {
				lu.Fragment = ""
				r.RedirectTo = lu.String()
				if j.seed {
					// A seed that redirects to the same site under another
					// scheme, port or host label still names that site.
					if ok, _ := e.scope.Decide(lu); ok && !e.scope.IsTarget(lu) && urlx.HostKey(lu) != urlx.HostKey(j.u) {
						// Another host of the seed's site (www to the bare
						// domain): it is the seed's now, and gets its share of
						// a request budget. prestashop.com had been left 7
						// requests of 400, the rest going to other hosts.
						e.scope.AddTarget(lu)
						e.sch.Prefer(urlx.HostKey(lu))
					}
					if ok, _ := e.scope.Decide(lu); !ok && e.scope.Widen(j.u, lu, resp.Status == http.StatusMovedPermanently || resp.Status == http.StatusPermanentRedirect) {
						e.cfg.Logf("seed %s redirects to %s; that origin is now in scope", j.u, lu.Scheme+"://"+lu.Host)
						e.sch.Prefer(urlx.HostKey(lu))
						// Its address is judged as any other: only a machine the
						// user named as a seed may be reached on another port.
						if a, err := e.dialer.Lookup(ctx, lu.Hostname()); err == nil && len(a) > 0 && e.onSeedMachines(a) {
							if a := e.dialer.AllowSeed(ctx, lu); len(a) > 0 {
								e.cfg.Logf("%s resolves to the seed's non-public address %v; allowing that port too", lu.Hostname(), a)
							}
						}
					}
				}
				fresh := false
				slash := lu.Path == j.u.Path+"/" && lu.RawQuery == j.u.RawQuery && urlx.HostKey(lu) == urlx.HostKey(j.u)
				if j.cand.Source == "known" && j.cand.Kind == discover.KindMeta && slash && j.u.Path != "/.well-known/change-password" {
					// A file every host is asked for, sent on to the same name
					// as a directory: a framework that appends a slash to any
					// path it does not know (www.postgresql.org did it for
					// nine such files, each then 404). Nothing is there. Not
					// the API description paths: /api-docs to /api-docs/ is
					// where Juice Shop serves its Swagger UI.
					r.Reason = "known-file-redirect"
				} else {
					j.yieldLater = j.class != "" && e.inScope(r.RedirectTo)
					fresh = e.gate(discover.Candidate{URL: r.RedirectTo, Kind: discover.KindRedirect, Source: "header", Tag: "Location", Conf: discover.Observed}, j)
					j.yieldLater = j.yieldLater && fresh
				}
				// The seed document is the redirect's target, on this host.
				j.moved = fresh && urlx.HostKey(lu) == urlx.HostKey(j.u)
				if !fresh && len(resp.Header.Values("Set-Cookie")) > 0 {
					e.afterCookie(lu, j)
				}
			}
		}
	}
	e.sinkSeen(j, resp.Status, r.RedirectTo)
	if e.aliasSeen(j, resp.Status, r.RedirectTo) {
		// The other host had nothing there: the URL is asked for as written.
		r.Disposition, r.Reason = output.TemplateDup, "alias-missed"
		e.memberDone(j, r, 0)
		return sched.Outcome{Result: sched.OK}
	}
	if e.slashSeen(j, resp.Status, r.RedirectTo) {
		// The slash found nothing: the URL is asked for as written.
		r.Disposition, r.Reason = output.TemplateDup, "slash-missed"
		e.memberDone(j, r, 0)
		return sched.Outcome{Result: sched.OK}
	}
	if resp.Status >= 300 && resp.Status < 400 && j.cand.Source == "known" && (j.u.Path != "/.well-known/change-password" || samePathElsewhere(j.u, r.RedirectTo)) {
		// A file every host is asked for, answered by a redirect: the site
		// sends unknown paths to its home or a search page. The target is
		// crawled and listed on its own merits; the asked-for name is not a
		// file of the site. /.well-known/change-password is the exception:
		// a redirect is how it is meant to answer (RFC 8615), except to the
		// same path on another host or scheme (www.kyliecosmetics.com to
		// kyliecosmetics.com, answered 404 there): that is the host's own
		// redirect, and the target is judged on its own answer.
		r.Soft404, r.Reason = true, "known-file-redirect"
	}
	if resp.Status >= 200 && resp.Status < 300 {
		// Location on a 201 or 202 names what was created, or where to
		// watch for it.
		if loc := resp.Header.Get("Location"); loc != "" {
			if lu, err := j.u.Parse(loc); err == nil {
				lu.Fragment = ""
				e.gate(discover.Candidate{URL: lu.String(), Kind: discover.KindLink, Source: "header", Tag: "Location", Conf: discover.Declared}, j)
			}
		}
	}
	for _, c := range meta.Headers(resp.Header, j.u) {
		e.gate(c, j)
	}
	if j.cand.Tag == "introspection" {
		if n := e.introspected(j, resp); n > 0 {
			r.Reason = "introspection"
			// Descriptions are prose that may name REST paths.
			for _, c := range meta.TextURLs(resp.Body, j.u, 500) {
				c.Source, c.Tag = "graphql", "description"
				e.gate(c, j)
			}
		}
		if j.body == nil {
			return sched.Outcome{Result: sched.OK} // a GET probe: no record of its own
		}
		e.emit(r)
		return sched.Outcome{Result: sched.OK}
	}

	var bodyHash uint64
	if len(resp.Body) > 0 {
		h := fnv.New64a()
		h.Write(resp.Body)
		bodyHash = h.Sum64()
		j.bodyHash = bodyHash
		if j.seed && resp.Status == 200 {
			host := urlx.HostKey(j.u)
			e.mu.Lock()
			if _, ok := e.seedDoc[host]; !ok {
				e.seedDoc[host] = seedDoc{url: j.u.String(), body: bodyHash}
			}
			e.mu.Unlock()
		}
		r.Duplicate = !e.bodies.Add(bodyHash)
	}
	isHTML := false
	if len(resp.Body) > 0 {
		// Error pages are read too when they are HTML: a custom 404 or 500
		// page carries the site's navigation. Other error bodies are not.
		// The body of a redirect is not read: it restates the Location as a
		// link, and following that link would be a hop that is not counted.
		redirect := resp.Status >= 300 && resp.Status < 400 && resp.Header.Get("Location") != ""
		if !redirect && (resp.Status < 400 || resp.Status == 401 || resp.Status == 403 || strings.Contains(resp.ContentType, "html")) {
			isHTML = e.extract(ctx, j, resp, r)
		}
	}
	e.leafSeen(j, resp.Status)
	if j.cand.Source == "known" && j.u.Path == "/.well-known/security.txt" && (resp.Status >= 400 || strings.Contains(resp.ContentType, "html")) {
		// RFC 9116's older place, asked for only when the current one
		// holds nothing.
		ru := *j.u
		ru.Path, ru.RawQuery = "/security.txt", ""
		e.gate(discover.Candidate{URL: ru.String(), Kind: discover.KindMeta, Source: "known", Conf: discover.Declared}, j)
	}
	if e.cfg.Climb && resp.Status < 400 {
		e.climb(j)
	}
	// Everything from here on judges and writes the record. For a page that
	// is to be rendered it runs after the browser has added what it found.
	// The structure is taken now: a page that waits for the browser must not
	// keep its body alive until then.
	var sigp *simhash.Sig
	var sig simhash.Sig
	// HTML by the server's own word counts too, whatever the URL promised:
	// a robots.txt that comes back as text/html is judged as a page.
	htmlish := resp.Status == 200 && len(resp.Body) > 0 && (isHTML || strings.Contains(resp.ContentType, "html"))
	if htmlish {
		sig = simhash.Structure(resp.Body)
		sigp = &sig
	}
	var calResp *fetch.Response
	// A guess is judged against the server's answer for a made-up name when
	// its own answer proves little: a status other than 200, or a 200 to a
	// HEAD, which carries no body to tell a file from a catch-all page.
	// So does a JSON 200 to a guess: many APIs answer every unknown name
	// with 200 and {"error": "not found"}.
	if e.cfg.Soft404 && j.cand.Conf == discover.Inferred && resp.Status != 404 && resp.Status != 410 &&
		(resp.Status >= 300 || j.head && resp.Status == 200 || resp.Status == 200 && !htmlish && strings.Contains(resp.ContentType, "json")) {
		calResp = resp
	}
	// HTML where a script, a source map, a sitemap or an image was asked for
	// is suspect: usually the server's page for names it does not know. It
	// is not proof (a server may well keep HTML at such a URL), so it only
	// makes the directory be probed at once.
	suspect := htmlish && htmlForNonPage(j)
	if suspect {
		r.Reason = "html-for-non-page"
	}
	// So is a page with the very body the server gave to a made-up name.
	var ans uint64
	if htmlish && e.cfg.Soft404 && !j.seed && j.u.Path != "/" {
		ans = bodyHash
		e.mu.Lock()
		if e.softBody[urlx.HostKey(j.u)][ans] {
			r.Soft404 = true
		}
		e.mu.Unlock()
	}
	resp = nil
	finish := func() sched.Outcome {
		e.afterFetch(j, r, sigp)
		if j.tmpl != "" {
			// A URL with a query string is not probed by itself, but what
			// is known about the host's not-found page applies to it.
			if sigp != nil && e.cfg.Soft404 {
				e.mu.Lock()
				r.Soft404 = r.Soft404 || e.softSig[urlx.HostKey(j.u)][sig.Exact]
				e.mu.Unlock()
			}
			j.ans = ans
			e.memberDone(j, r, bodyHash)
			return sched.Outcome{Result: sched.OK}
		}

		if sigp != nil {
			e.structure(j, sig, r)
			if e.cfg.Soft404 && j.body == nil && e.soft404(j, sig.Exact, ans, suspect, r) {
				return sched.Outcome{Result: sched.OK} // emitted later, when the probe returns
			}
		}
		if calResp != nil {
			if e.calibrate(j, calResp, r) {
				return sched.Outcome{Result: sched.OK} // emitted when the calibration probe returns
			}
		}
		e.emit(r)
		return sched.Outcome{Result: sched.OK}
	}
	if j.render != nil {
		st := j.render
		j.render = nil
		queued = true
		e.queueRender(&renderTask{j: j, r: r, st: st, tail: func() {
			finish()
			e.releaseHolds(j)
		}})
		return sched.Outcome{Result: sched.OK}
	}
	return finish()
}

// errorEcho reports whether a candidate read from an error page u answered
// with status is noise: a URL that repeats the missing path under another
// prefix or in its query (a language switcher's "/ca/sitemap.xml", a sign-in
// link's "?came_from=/sitemap.xml"), or, on a page other than 401 or 403, a
// URL only inferred. A custom error page is read for the site's navigation,
// its declared links; on demo.ckan.org every 404 offered the missing name in
// 57 languages, and 171 of 400 requests went to them.
func errorEcho(c *discover.Candidate, u *url.URL, status int) bool {
	if c.Conf == discover.Inferred && status != 401 && status != 403 {
		return true
	}
	if u.Path == "/" || u.Path == "" {
		return false
	}
	cu, err := url.Parse(c.URL)
	if err != nil {
		return false
	}
	if cu.Path != u.Path && strings.HasSuffix(cu.Path, u.Path) {
		return true
	}
	q, _ := url.QueryUnescape(cu.RawQuery)
	return strings.Contains(q, u.Path) && len(u.Path) > 4
}

// htmlForNonPage reports whether j asked for something that cannot be an
// HTML page: a script, a source map, a known file such as sitemap.xml, or a
// resource with an image, font, style or script extension.
func htmlForNonPage(j *job) bool {
	ext := urlx.Ext(j.u)
	switch j.cand.Kind {
	case discover.KindScript, discover.KindSourceMap:
		return true
	case discover.KindMeta:
		return ext == "xml" || ext == "txt" || ext == "json" || ext == "gz" || ext == "webmanifest"
	case discover.KindResource:
		return assetExt[ext] || ext == "css" || ext == "js"
	}
	return false
}

// noteAddr tells the scheduler which address a host is served from, once per
// host, when a limit per address is set.
func (e *Engine) noteAddr(u *url.URL, resp *fetch.Response) {
	if (e.cfg.PerIPConc <= 0 && e.cfg.IPRate <= 0) || resp.Remote == "" || e.cfg.Proxy != nil {
		return
	}
	if host := urlx.HostKey(u); e.strs.Add("ip|" + host) {
		e.sch.SetHostAddr(host, resp.Remote)
	}
}

// chainMin is how many members of its own parameter template a page must
// have been reached through before it counts as part of a generated chain.
const chainMin = 3

// afterFetch updates the yield guard and the parameter-template state. sig is
// the page structure of an HTML answer, or nil.
func (e *Engine) afterFetch(j *job, r *output.Record, sig *simhash.Sig) {
	if j.class == "" && j.tmpl == "" {
		return
	}
	e.mu.Lock()
	// A 200 that is the server's page for unknown names (HTML where a
	// script was asked for, or the body a made-up name got) is a miss.
	soft := r.Soft404 || r.Reason == "html-for-non-page"
	for _, k := range []string{j.class, j.class2, j.class3} {
		if y := e.yield[k]; k != "" && y != nil {
			if j.yieldLater {
				continue // the redirect's target counts for it
			}
			y.tried++
			if !soft && (r.Status < 300 || r.Status < 400 && e.inScope(r.RedirectTo)) {
				y.hit++
			}
		}
	}
	if j.tmpl != "" {
		if p := e.params[j.tmpl]; p != nil {
			// Two signs that more members of a parameter template are not
			// worth requesting: they return bodies already seen (session
			// ids, reordered parameters), or they lead nowhere except to
			// more of themselves (calendars).
			if r.Duplicate {
				p.dupStreak++
			} else {
				p.dupStreak = 0
			}
			alike := true
			if sig != nil {
				alike = len(p.shapes) == 0
				for _, s := range p.shapes {
					if simhash.Near(s, *sig, 3) {
						alike = true
						break
					}
				}
				if !alike || len(p.shapes) == 0 {
					if len(p.shapes) >= 4 {
						p.shapes = p.shapes[1:]
					}
					p.shapes = append(p.shapes, *sig)
				}
			}
			// A member that found nothing new at all says nothing either
			// way: with several workers, a sibling often gates the same
			// links a moment earlier.
			// Only members reached through a chain of other members count: in
			// a generated space every member is found by the one before it,
			// while the pages of a menu are all found from the first few.
			switch {
			case j.selfFed && !j.contrib && alike && j.chain >= chainMin:
				p.barren++
			case j.contrib || !alike:
				p.barren = 0
			}
			if p.dupStreak >= 3 || p.barren >= 5 {
				p.saturated = true
			}
		}
	}
	e.mu.Unlock()
}

func kindOf(ct string, u *url.URL, body []byte) string {
	p := strings.ToLower(u.Path)
	switch {
	case strings.HasSuffix(p, "/robots.txt"):
		return "robots"
	case strings.Contains(ct, "html"):
		return "html"
	case strings.Contains(ct, "javascript") || strings.Contains(ct, "ecmascript"):
		return "js"
	case ct == "application/wasm" || strings.HasSuffix(p, ".wasm"):
		return "wasm"
	case ct == "text/event-stream":
		return "stream"
	case strings.Contains(ct, "json"):
		return "json"
	case strings.Contains(ct, "xml"):
		return "xml"
	case strings.Contains(ct, "yaml"), strings.HasSuffix(p, ".yaml"), strings.HasSuffix(p, ".yml"):
		return "yaml"
	case ct == "text/css":
		return "css"
	}
	switch {
	case strings.HasSuffix(p, ".js"), strings.HasSuffix(p, ".mjs"):
		return "js"
	case strings.HasSuffix(p, ".json"), strings.HasSuffix(p, ".map"), strings.HasSuffix(p, ".webmanifest"):
		return "json"
	case strings.HasSuffix(p, ".xml"):
		return "xml"
	case strings.HasSuffix(p, ".css"):
		return "css"
	}
	if ct == "text/plain" && (strings.HasSuffix(p, ".txt") || strings.Contains(p, "/.well-known/")) {
		return "text"
	}
	if ct == "" || ct == "application/octet-stream" || ct == "text/plain" {
		sn := http.DetectContentType(body)
		switch {
		case strings.Contains(sn, "html"):
			return "html"
		case strings.Contains(sn, "xml"):
			return "xml"
		}
		t := bytes.TrimLeft(body, " \t\r\n\xef\xbb\xbf")
		if len(t) > 0 && (t[0] == '{' || t[0] == '[') {
			return "json"
		}
	}
	return ""
}

// extract runs the extractor that fits the response and gates its findings.
// It reports whether the document was HTML.
func (e *Engine) extract(ctx context.Context, j *job, resp *fetch.Response, r *output.Record) bool {
	body := resp.Body
	ku := j.u
	if z, ok := meta.Gunzip(body, e.cfg.MaxBody); ok {
		// Compressed without Content-Encoding: a .xml.gz sitemap, typically.
		body = z
		cu := *j.u
		cu.Path = strings.TrimSuffix(cu.Path, ".gz")
		ku = &cu
		resp = &fetch.Response{Status: resp.Status, Header: resp.Header, Body: body, ContentType: ""}
	}
	switch kindOf(resp.ContentType, ku, body) {
	case "html":
		var rd io.Reader = bytes.NewReader(body)
		if ct := resp.Header.Get("Content-Type"); !declaresUTF8(ct) && !plainASCII(body) {
			// Decoding is needed only for a document that may be in another
			// encoding: it took an eighth of the reading of a page on the
			// 25,000-host bed, where every page is UTF-8 or ASCII.
			if r, err := charset.NewReader(bytes.NewReader(body), ct); err == nil {
				rd = r
			}
		}
		if j.cand.Source == "known" {
			// The files every host is asked for go out beside the seed. A
			// catch-all server answers them with the seed's own page, which
			// must be read as the seed first.
			e.awaitSeed(ctx, urlx.HostKey(j.u))
		}
		first := j.bodyHash == 0 || e.readPages.Add(j.bodyHash^hostHash(j.u))
		repeat := !first && !j.seed && j.u.Path != "/"
		var res *discover.Result
		if !repeat || e.rend != nil && e.cfg.Render != "off" {
			// A document already read on this host is parsed again only for
			// the browser; its links were taken the first time.
			res, _ = htmlx.Extract(rd, j.u, htmlx.Options{})
		}
		if repeat {
			// The very document already read on this host: a catch-all
			// server's page at a made-up path, or one page under several
			// names. Its absolute links were found the first time; its
			// relative ones now resolve against a directory its author never
			// meant ("/chatbot/assets/favicon.ico" from "/chatbot"). The site
			// root and the seeds are read whatever was read before them. The
			// browser may still see something new in it: a single-page
			// application routed by path draws each path differently.
			if resp.Status == 200 {
				e.pathData(j, body) // the path's own data URL
			}
			if resp.Status == 200 && j.body == nil {
				e.maybeRender(ctx, j, res, r)
			}
			return true
		}
		if resp.Status == 200 {
			e.noteConfig(j, body, "html")
			for _, s := range res.InlineScripts {
				// Settings that inline scripts assign (window.__ENV__ = {...}).
				e.noteConfig(j, s, "js")
			}
			e.pageFrameworks(j, body)
		} else if resp.Status >= 400 {
			e.debugRoutes(j, body)
		}
		if res.Base != "" {
			e.mu.Lock()
			if len(e.pageBase) < 100000 {
				e.pageBase[urlx.Canonical(j.u, e.canon)] = res.Base
			}
			e.mu.Unlock()
		}
		if ab := assetBaseOf(res.Candidates, j.u); ab != "" {
			e.mu.Lock()
			if len(e.assetBase) < 100000 {
				e.assetBase[urlx.Canonical(j.u, e.canon)] = ab
			}
			e.mu.Unlock()
		}
		posts := map[string]bool{}
		for i := range res.Forms {
			f := &res.Forms[i]
			if f.Method != "" && f.Method != "GET" {
				posts[f.Action] = true
			}
			if e.newForm(f) {
				e.emit(&output.Record{Type: "form", URL: f.Action, Method: f.Method, Source: "html", Tag: "form",
					Parent: j.u.String(), Depth: j.depth + 1, Disposition: "reported", Form: f})
				if e.cfg.SubmitGET {
					if su := formGET(f, e.cfg.FormValues); su != "" {
						e.gate(discover.Candidate{URL: su, Kind: discover.KindForm, Source: "form", Tag: "submit", Conf: discover.Inferred}, j)
					}
				}
				if e.cfg.SubmitPOST && f.Method != "" && f.Method != http.MethodGet {
					e.submitForm(f, j)
				}
			}
		}
		for _, c := range res.Candidates {
			if resp.Status >= 400 && errorEcho(&c, j.u, resp.Status) {
				continue
			}
			if c.Kind == discover.KindForm && c.Method == "" && posts[c.URL] {
				c.Method = "POST"
			}
			e.gate(c, j)
		}
		for _, frag := range res.HashRoutes {
			b := *j.u
			b.Fragment, b.RawFragment = "", ""
			e.gateRoute(b.String()+frag, j)
		}
		if e.cfg.JS != "off" {
			budget := 2 << 20
			for _, s := range res.InlineScripts {
				if len(s) > budget {
					continue // too large for what is left; smaller ones may still fit
				}
				budget -= len(s)
				e.analyzeJS(s, j.u, j.u, j, nil)
			}
		}
		e.nextManifests(body, res, j)
		if resp.Status == 200 && j.body == nil {
			e.maybeRender(ctx, j, res, r)
		}
		return true
	case "js":
		if e.sourceMap(j, body, resp.Status) {
			return false // a map served as JavaScript
		}
		e.remixManifest(body, j) // a production build's manifest file
		e.svelteDictionary(body, j)
		if doc := meta.EmbeddedOpenAPI(body); doc != nil {
			for _, c := range meta.OpenAPI(doc, j.u, 5000) {
				e.gate(c, j)
			}
		}
		if e.cfg.JS != "off" {
			page := j.u
			switch j.cand.Tag {
			case "serviceWorker.register", "Worker", "SharedWorker", "importScripts":
				// A worker's relative URLs resolve against the worker's own
				// script, not against the page that started it.
			default:
				if j.parent != "" {
					if pu, err := url.Parse(j.parent); err == nil {
						page = pu
					}
				}
			}
			e.analyzeJS(body, j.u, page, j, r)
			if !e.cfg.NoGuessMaps && e.cfg.SourceMaps && resp.Status == 200 && !strings.HasSuffix(j.u.Path, ".map") && !bytes.Contains(body, []byte("sourceMappingURL=")) && resp.Header.Get("SourceMap") == "" && resp.Header.Get("X-SourceMap") == "" && e.mapGuessOK(j.u) {
				// Build tools write the map next to the bundle even when the
				// bundle does not say so.
				mu := *j.u
				mu.Path, mu.RawPath, mu.RawQuery = mu.Path+".map", "", ""
				e.gate(discover.Candidate{URL: mu.String(), Kind: discover.KindSourceMap, Source: "js", Tag: "map-guess", Conf: discover.Inferred}, j)
			}
		}
	case "json":
		if resp.Status == 200 && j.cand.Kind != discover.KindSourceMap {
			e.noteConfig(j, body, "json")
			e.restItems(j, body)
			e.apiHost(j)
		}
		if j.cand.Kind != discover.KindSourceMap {
			e.jsonProse(j, body)
		}
		if j.cand.Kind == discover.KindSourceMap || strings.HasSuffix(j.u.Path, ".map") {
			e.readSourceMap(j, body, resp.Status)
			return false
		}
		if j.cand.Tag == "link" && j.cand.Attr == "href" || strings.Contains(resp.ContentType, "manifest") ||
			strings.HasSuffix(j.u.Path, ".webmanifest") || strings.HasSuffix(j.u.Path, "manifest.json") {
			e.manifest(body, j)
		}
		if cs := meta.WPRestIndex(body, j.u, 2000); len(cs) > 0 {
			// The routes are listed under the index, with their variable
			// parts as templates; read as plain strings they would be
			// taken as paths under the site root.
			for _, c := range cs {
				e.gate(c, j)
			}
			return false
		}
		if meta.LooksLikeOpenAPI(body) {
			if cs := meta.OpenAPI(body, j.u, 5000); len(cs) > 0 {
				for _, c := range cs {
					e.gate(c, j)
				}
				return false
			}
		}
		if e.cfg.JS != "off" {
			res := jsx.Analyze(body, j.u, j.u, jsx.Options{NoAST: true})
			for _, c := range res.Candidates {
				c.Source = "json"
				// A string in data is not a link: "logo.png" in an API
				// answer need not exist next to the API. Such URLs are
				// confirmed with a request before they are listed.
				c.Conf = discover.Inferred
				e.gate(c, j)
			}
		}
	case "yaml":
		if doc, ok := meta.YAMLOpenAPI(body); ok {
			for _, c := range meta.OpenAPI(doc, j.u, 5000) {
				e.gate(c, j)
			}
		}
	case "xml":
		if meta.LooksLikeSitemap(body) {
			for _, c := range meta.Sitemap(body, j.u, 50000) {
				e.gate(c, j)
			}
		} else {
			// Feeds and service descriptions.
			for _, c := range meta.XMLLinks(body, j.u, 5000) {
				e.gate(c, j)
			}
		}
	case "text":
		for _, c := range meta.TextURLs(body, j.u, 2000) {
			e.gate(c, j)
		}
	case "wasm":
		if e.cfg.JS != "off" {
			if s := wasmStrings(body); len(s) > 0 {
				e.analyzeJS(s, j.u, j.u, j, nil)
			}
		}
	case "stream":
		// What arrived of a server-sent event stream in the time it was read.
		e.realtimeURLs(body, j, "event-stream")
	case "robots":
		for _, c := range meta.Robots(body, j.u) {
			e.gate(c, j)
		}
	case "css":
		for _, c := range meta.CSS(body, j.u) {
			e.gate(c, j)
		}
	}
	return false
}

func (e *Engine) analyzeJS(src []byte, scriptURL, pageURL *url.URL, j *job, r *output.Record) {
	e.analyzeJSOf(src, scriptURL, pageURL, j, r, false)
}

// sourceMap reads body as a source map when it is one (a map requested as
// such, or a .map file, that holds mappings), whatever type it was served
// with, and reports whether it was: read as a script, the file names it
// lists would be taken as URLs of the site, and a map guessed for it.
func (e *Engine) sourceMap(j *job, body []byte, status int) bool {
	if j.cand.Kind != discover.KindSourceMap && !strings.HasSuffix(j.u.Path, ".map") {
		return false
	}
	t := bytes.TrimSpace(body)
	if len(t) == 0 || t[0] != '{' || !bytes.Contains(t, []byte(`"mappings"`)) {
		return false
	}
	e.readSourceMap(j, body, status)
	return true
}

// readSourceMap reads the original sources a source map embeds.
func (e *Engine) readSourceMap(j *job, body []byte, status int) {
	if j.cand.Tag == "map-guess" && status == 200 && bytes.Contains(body, []byte(`"mappings"`)) {
		e.mapHit(j.u)
	}
	if j.cand.Source == "css" || strings.HasSuffix(j.u.Path, ".css.map") {
		return // the sources of a style sheet (Sass, Less) are not scripts
	}
	for _, src := range meta.SourceMapSources(bytes.NewReader(body), 200) {
		e.analyzeJSOf(src, j.u, j.u, j, nil, true)
	}
}

// sameSite reports whether a and b share a registrable domain.
func sameSite(a, b *url.URL) bool {
	ra, err1 := publicsuffix.EffectiveTLDPlusOne(a.Hostname())
	rb, err2 := publicsuffix.EffectiveTLDPlusOne(b.Hostname())
	if err1 != nil || err2 != nil {
		return strings.EqualFold(a.Hostname(), b.Hostname())
	}
	return strings.EqualFold(ra, rb)
}

// hostOf returns the host name of raw, or "".
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// fromMapOnly are the references that, in an original source embedded in a
// source map, name files of the source tree rather than of the deployed
// site: module imports, chunk names, source-map comments. On 124 public
// sites 1,492 of 1,563 such URLs requested answered 404.
var fromMapOnly = map[string]bool{"import": true, "webpack-chunk": true, "sourceMappingURL": true}

// analyzeJSOf is analyzeJS; fromMap says src is an original source taken
// from a source map, whose module references are not URLs of the site.
func (e *Engine) analyzeJSOf(src []byte, scriptURL, pageURL *url.URL, j *job, r *output.Record, fromMap bool) {
	// The same script under the same base yields the same findings: an
	// inline snippet repeated on every page is analysed once per directory.
	e.mu.Lock()
	prefix := e.routePrefix[urlx.Canonical(scriptURL, e.canon)]
	routeBase := e.pageBase[urlx.Canonical(pageURL, e.canon)]
	assetBase := e.assetBase[urlx.Canonical(pageURL, e.canon)]
	e.mu.Unlock()
	if routeBase != "" {
		// Relative URLs in the page's scripts resolve against its base.
		if bu, err := url.Parse(routeBase); err == nil {
			pageURL = bu
		}
	}
	h := fnv.New64a()
	h.Write(src)
	h.Write([]byte{0})
	h.Write([]byte(dirOf(scriptURL)))
	h.Write([]byte{0})
	h.Write([]byte(dirOf(pageURL)))
	h.Write([]byte{0})
	h.Write([]byte(prefix))
	h.Write([]byte{0})
	h.Write([]byte(assetBase))
	if fromMap {
		h.Write([]byte{0, 'm'})
	}
	if !e.jsSeen.Add(h.Sum64()) {
		if r != nil {
			r.JSTier = "cached"
		}
		return
	}
	if len(src) > 256<<10 {
		// Large bundles are parsed a few at a time: each parse holds a
		// tree several times the size of its source.
		e.jsSem <- struct{}{}
		defer func() { <-e.jsSem }()
		if e.cfg.MaxRequests > 0 && e.firstBundles(scriptURL) && e.sch.Reading() {
			// Under a budget, what the first bundles of a host name is
			// usually worth more than the requests queued while they are
			// read. Only while parsing, and only the first three: a site
			// with dozens of bundles would otherwise wait on each.
			defer e.sch.Read()
		}
	}
	var reqBase []string
	if pageURL != nil {
		e.mu.Lock()
		reqBase = e.reqBase[urlx.HostKey(pageURL)]
		e.mu.Unlock()
	}
	res := jsx.Analyze(src, scriptURL, pageURL, jsx.Options{NoAST: e.cfg.JS == "scan", RoutePrefix: prefix, RouteBase: routeBase, AssetBase: assetBase, RequestBase: reqBase})
	var late []discover.Candidate
	if pageURL != nil {
		host := urlx.HostKey(pageURL)
		prefixed := func(cs []discover.Candidate, bases []string) {
			for _, c := range cs {
				if !strings.HasPrefix(c.Tag, "call.") {
					continue
				}
				if u, err := urlx.Parse(c.URL); err == nil && urlx.HostKey(u) == host {
					for _, b := range bases {
						lc := c
						lu := *u
						lu.Path = strings.TrimRight(b, "/") + "/" + strings.TrimLeft(u.Path, "/")
						lc.URL = strings.NewReplacer("%7B", "{", "%7D", "}").Replace(lu.String())
						late = append(late, lc)
					}
				}
			}
		}
		e.mu.Lock()
		if bases, known := e.reqBase[host]; known && reqBase == nil && len(res.RequestBase) == 0 {
			// The interceptor was read while this script was: its calls
			// get the base now.
			prefixed(res.Candidates, bases)
		} else if len(res.RequestBase) > 0 && !known && len(e.reqBase) < 10000 {
			// The application's request interceptor: its other scripts'
			// calls are relative to what it puts before them, also those
			// of scripts read before this one.
			e.reqBase[host] = res.RequestBase
			prefixed(e.callsBefore[host], res.RequestBase)
			delete(e.callsBefore, host)
		} else if !known && reqBase == nil {
			for _, c := range res.Candidates {
				if strings.HasPrefix(c.Tag, "call.") && len(e.callsBefore[host]) < 2000 {
					e.callsBefore[host] = append(e.callsBefore[host], c)
				}
			}
		}
		e.mu.Unlock()
	}
	res.Candidates = append(res.Candidates, late...)
	if r != nil {
		r.JSTier = res.Tier
	}
	if res.HashRouting {
		e.hashRoutingSeen(pageURL, j)
	}
	for _, c := range res.Candidates {
		if (c.Tag == "string" || c.Tag == "var") && pageURL != nil && !sameSite(scriptURL, pageURL) && strings.EqualFold(hostOf(c.URL), pageURL.Hostname()) {
			// A bare string or variable of another site's script (a tag
			// manager, a payment widget) resolved against this page names a
			// path of that vendor, not of the site: on 124 public sites 98
			// of 100 such requests from Google's tag script failed.
			continue
		}
		if fromMap && (fromMapOnly[c.Tag] || c.Tag == "string" && !bytes.Contains(src, []byte(c.URL))) {
			// A bare string there written as a relative path ("./utils.js",
			// "static/js/constants") names a file of the source tree too: on
			// the 124 public sites 133 of 172 such requests failed, nearly
			// all the live ones absolute URLs, which are kept.
			continue
		}
		e.gate(c, j)
	}
}

// manifest reads the URL members of a web app manifest.
func (e *Engine) manifest(body []byte, j *job) {
	var m struct {
		StartURL  string                 `json:"start_url"`
		Scope     string                 `json:"scope"`
		Icons     []struct{ Src string } `json:"icons"`
		Shortcuts []struct{ URL string } `json:"shortcuts"`
	}
	if json.Unmarshal(body, &m) != nil {
		return
	}
	add := func(ref string, kind discover.Kind) {
		if ref == "" {
			return
		}
		if u, err := j.u.Parse(ref); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			u.Fragment = ""
			e.gate(discover.Candidate{URL: u.String(), Kind: kind, Source: "manifest", Conf: discover.Declared}, j)
		}
	}
	add(m.StartURL, discover.KindLink)
	add(m.Scope, discover.KindLink)
	for _, s := range m.Shortcuts {
		add(s.URL, discover.KindLink)
	}
	for _, i := range m.Icons {
		add(i.Src, discover.KindResource)
	}
}

// maxStructIndex bounds the near-duplicate index of one host.
const maxStructIndex = 200000

// pathTmpl is what is known about one path template such as /item/{int}.
type pathTmpl struct {
	n        int           // members fetched
	barren   int           // consecutive members that led to nothing outside the template
	shapes   []simhash.Sig // distinct page structures its members had
	verified bool
	queued   int // members queued since the template was verified
}

// A guessed template is verified, and its remaining members demoted, once
// this many members were fetched, the last verifyBarren of them led nowhere
// new, and they all share at most two page structures.
const (
	verifyMembers = 20
	verifyBarren  = 10
)

// structure records the page structure of a fetched HTML page: it marks
// pages that are near-duplicates of an earlier page of the host, and it
// learns whether the page's path template is uniform.
func (e *Engine) structure(j *job, sig simhash.Sig, r *output.Record) {
	host := urlx.HostKey(j.u)
	learned := ""
	defer func() {
		if learned != "" && e.strs.Add("t||"+learned) {
			// A template the crawl worked out by itself is reported like
			// one read from code.
			e.emit(&output.Record{Type: "url", URL: learned, Kind: string(discover.KindLink), Source: "learned", Tag: "path-template",
				Confidence: discover.Inferred.String(), Depth: j.depth, Disposition: output.Template})
		}
	}()
	e.mu.Lock()
	defer e.mu.Unlock()
	ix := e.structs[host]
	if ix == nil {
		ix = simhash.NewIndex(maxStructIndex)
		e.structs[host] = ix
	}
	if ix.Seen(sig) && !r.Duplicate {
		r.NearDuplicate = true
	}
	if j.ptmpl == "" {
		return
	}
	pt := e.ptmpls[j.ptmpl]
	if pt == nil || e.softSig[host][sig.Exact] {
		return // the host's not-found page is no member of any template
	}
	pt.n++
	if j.contribP {
		pt.barren = 0
	} else {
		pt.barren++
	}
	known := false
	for _, s := range pt.shapes {
		if simhash.Near(s, sig, 3) {
			known = true
			break
		}
	}
	if !known && len(pt.shapes) < 8 {
		pt.shapes = append(pt.shapes, sig)
	}
	was := pt.verified
	pt.verified = pt.n >= verifyMembers && pt.barren >= verifyBarren && len(pt.shapes) <= 2
	if pt.verified && !was {
		learned = j.ptmpl
	}
}

// slugDirMin is how many different names a directory must hold before they
// are taken to be values of one variable (/blog/{slug}) and no longer
// separate pages.
const slugDirMin = 30

// slugTemplate counts the untyped last segment of a path against its
// directory and returns the key of the directory's {slug} template once the
// directory holds many such names, or "".
func (e *Engine) slugTemplate(host, path string) string {
	p := strings.TrimSuffix(path, "/")
	i := strings.LastIndexByte(p, '/')
	if i < 0 || i == len(p)-1 {
		return ""
	}
	leaf := p[i+1:]
	if len(leaf) < 3 || len(leaf) > 120 {
		return ""
	}
	ext := ""
	if k := strings.LastIndexByte(leaf, '.'); k > 0 {
		ext = leaf[k:]
	}
	key := host + p[:i+1]
	e.mu.Lock()
	n := e.slugs[key]
	if n < slugDirMin && len(e.slugs) < 200000 {
		n++
		e.slugs[key] = n
	}
	e.mu.Unlock()
	if n < slugDirMin {
		return ""
	}
	return key + "{slug}" + ext
}

// formGET builds the URL a browser would request when a GET form is
// submitted with its default values; empty text fields get a neutral value.
// It returns "" for forms that are not GET or have no named field.
func formGET(f *discover.Form, values map[string]string) string {
	if f.Method != "" && f.Method != http.MethodGet {
		return ""
	}
	u, err := url.Parse(f.Action)
	if err != nil {
		return ""
	}
	q := url.Values{}
	for _, fl := range f.Fields {
		if fl.Name == "" {
			continue
		}
		t := strings.ToLower(fl.Type)
		if (t == "checkbox" || t == "radio") && q.Has(fl.Name) {
			continue // one choice per group
		}
		v, ok := fieldValue(fl, values)
		if !ok {
			continue
		}
		q.Add(fl.Name, v)
	}
	if len(q) == 0 {
		return ""
	}
	u.RawQuery = q.Encode()
	u.Fragment = ""
	return u.String()
}

// afterCookie requests a redirect target again although it was seen before.
// "Set a cookie and redirect to the same page" is how many sites check for
// cookie support and start sessions; the second request is the real one.
// Each URL gets this second chance once.
func (e *Engine) afterCookie(u *url.URL, j *job) {
	if j.hops >= maxRedirectHops || !e.strs.Add("ck|"+urlx.Canonical(u, e.canon)) {
		return
	}
	if ok, _ := e.scope.Decide(u); !ok {
		return
	}
	c := discover.Candidate{URL: u.String(), Kind: discover.KindRedirect, Source: "header", Tag: "Location", Conf: discover.Observed}
	e.sch.Push(&sched.Item{Host: urlx.HostKey(u), Prio: j.depth * 3, V: &job{u: u, depth: j.depth, hops: j.hops + 1, parent: j.u.String(), cand: c}})
}

// processExternal fetches a script from a host outside the scope and
// analyses it as part of the page that loaded it. No credentials are sent,
// and the response is used for nothing else.
func (e *Engine) processExternal(ctx context.Context, j *job) (out sched.Outcome) {
	resp, err := e.client.Do(ctx, http.MethodGet, j.u, fetch.NoHeaders)
	e.requests.Add(1)
	r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
	r.Disposition, r.Reason = output.Fetched, "external-script"
	if err != nil {
		e.count(e.errs, string(fetch.Classify(err)))
		r.Disposition, r.Error = output.Error, err.Error()
		e.emit(r)
		return sched.Outcome{Result: sched.OK}
	}
	e.bytes.Add(int64(len(resp.Body)))
	e.cmu.Lock()
	e.status[resp.Status]++
	e.cmu.Unlock()
	r.Status, r.ContentType, r.Length, r.Truncated = resp.Status, resp.ContentType, len(resp.Body), resp.Truncated
	defer func() {
		if p := recover(); p != nil {
			e.count(e.errs, "parser-panic")
			r.Error = "parser panic"
			e.emit(r)
			out = sched.Outcome{Result: sched.OK}
		}
	}()
	if resp.Status == 200 && kindOf(resp.ContentType, j.u, resp.Body) == "js" {
		page := j.u
		if pu, err := url.Parse(j.parent); err == nil && j.parent != "" {
			page = pu
		}
		e.analyzeJS(resp.Body, j.u, page, j, r)
	}
	e.emit(r)
	return sched.Outcome{Result: sched.OK}
}

// climb queues the parent directories of a page that exists: /a/b/c.html
// suggests /a/b/ and /a/. They are guesses and are confirmed by a request.
func (e *Engine) climb(j *job) {
	p := j.u.Path
	for i := 0; i < 8; i++ {
		p = strings.TrimSuffix(p, "/")
		k := strings.LastIndexByte(p, '/')
		if k <= 0 {
			return
		}
		p = p[:k+1]
		u := *j.u
		u.Path, u.RawPath, u.RawQuery = p, "", ""
		if !e.gate(discover.Candidate{URL: u.String(), Kind: discover.KindLink, Source: "climb", Tag: "parent", Conf: discover.Inferred}, j) {
			return // this directory and those above it were already known
		}
	}
}

// credsFor decides whether the credentials the user supplied may go to u:
// only to a host that was named as a target (or that a target redirected
// to), and only when its certificate verifies. The registrable-domain scope
// reaches further than that, to subdomains that may be run by someone else.
func (e *Engine) credsFor(ctx context.Context, u *url.URL) bool {
	if len(e.cfg.Headers) == 0 && e.cfg.AuthFlow == nil {
		return true // nothing to protect; the session cookie jar scopes itself
	}
	if !e.cfg.CredsEverywhere && !e.scope.IsTarget(u) {
		return false
	}
	// Over plain HTTP only where the user named (or a seed redirected to)
	// that very origin: a link from https://site to http://site would
	// otherwise carry the token in clear text.
	if (u.Scheme == "http" || u.Scheme == "ws") && !e.cfg.AllowInsecureAuth && !e.scope.IsOrigin(u) {
		if e.strs.Add("plaincred|" + u.Host) {
			e.cfg.Logf("%s: plain HTTP; credentials are not sent there (--allow-insecure-auth overrides)", u.Host)
		}
		return false
	}
	if e.cfg.AllowInsecureAuth || e.cfg.TLSStrict || e.client.CertOK(ctx, u) {
		return true
	}
	if e.strs.Add("tlscred|" + u.Host) {
		e.cfg.Logf("%s: certificate does not verify; credentials are not sent there (--allow-insecure-auth overrides)", u.Host)
	}
	return false
}

// onSeedMachines reports whether every address is one of the non-public
// addresses the user named as a seed.
func (e *Engine) onSeedMachines(addrs []netip.Addr) bool {
	for _, a := range addrs {
		if !e.seedAddrs[a.Unmap()] && !e.seedAddrs[a] {
			return false
		}
	}
	return true
}

// dirOf returns scheme, host and directory of u.
func dirOf(u *url.URL) string {
	p := u.Path
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		p = p[:i+1]
	}
	return u.Scheme + "://" + u.Host + p
}

// store writes one exchange under Config.StoreDir.
func (e *Engine) store(method string, u *url.URL, resp *fetch.Response) {
	h := fnv.New64a()
	h.Write([]byte(method + " " + u.String()))
	dir := filepath.Join(e.cfg.StoreDir, strings.NewReplacer(":", "_", "/", "_").Replace(u.Host))
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	name := filepath.Join(dir, strconv.FormatUint(h.Sum64(), 16)+".txt")
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s\n", method, u.String())
	for k, vs := range resp.ReqHeader {
		for _, v := range vs {
			if fetch.Sensitive(k) {
				v = "REDACTED"
			}
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	fmt.Fprintf(&b, "\n%s %d\n", resp.Proto, resp.Status)
	for k, vs := range resp.Header {
		for _, v := range vs {
			if strings.EqualFold(k, "Set-Cookie") {
				if i := strings.IndexByte(v, '='); i >= 0 {
					v = v[:i+1] + "REDACTED"
				}
			}
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	b.WriteString("\n")
	b.Write(resp.Body)
	if os.WriteFile(name, []byte(e.red.do(b.String())), 0o600) == nil {
		e.storeMu.Lock()
		if e.storeIdx == nil {
			e.storeIdx, _ = os.OpenFile(filepath.Join(e.cfg.StoreDir, "index.txt"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		}
		if e.storeIdx != nil {
			fmt.Fprintf(e.storeIdx, "%s %s %s (%d)\n", name, method, e.red.do(u.String()), resp.Status)
		}
		e.storeMu.Unlock()
	}
}

// assetBaseOf returns the directory above the static/ tree that the page's
// scripts are served from (https://h/_next/ for /_next/static/chunks/x.js),
// or "".
func assetBaseOf(cs []discover.Candidate, page *url.URL) string {
	for _, c := range cs {
		if c.Kind != discover.KindScript {
			continue
		}
		u, err := url.Parse(c.URL)
		if err != nil || u.Host != page.Host {
			continue
		}
		if i := strings.Index(u.Path, "/static/"); i >= 0 {
			return u.Scheme + "://" + u.Host + u.Path[:i+1]
		}
	}
	return ""
}

// hostHash mixes a URL's host into a body hash, so that two hosts serving
// the same document are told apart.
func hostHash(u *url.URL) uint64 {
	h := fnv.New64a()
	h.Write([]byte(urlx.HostKey(u)))
	return h.Sum64() * 0x9e3779b97f4a7c15
}

// seedRead marks the seed document of host as read.
func (e *Engine) seedRead(host string) {
	e.mu.Lock()
	if c := e.seedWait[host]; c != nil {
		close(c)
		delete(e.seedWait, host)
	}
	e.mu.Unlock()
}

// awaitSeed waits, for a few seconds at most, until the seed document of
// host has been read.
func (e *Engine) awaitSeed(ctx context.Context, host string) {
	e.mu.Lock()
	c := e.seedWait[host]
	e.mu.Unlock()
	if c == nil {
		return
	}
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case <-c:
	case <-t.C:
	case <-ctx.Done():
	}
}

// firstBundles reports whether u is one of the first three large bundles
// read on its host.
func (e *Engine) firstBundles(u *url.URL) bool {
	if u == nil {
		return false
	}
	k := urlx.HostKey(u) + "|bundles"
	e.mu.Lock()
	defer e.mu.Unlock()
	e.probes[k]++
	return e.probes[k] <= 3
}

// newForm reports whether f is a form not seen before: by method, action
// and the names of its fields. Next.js server actions all post to the page
// itself and differ only by a field named after the action ($ACTION_ID_...),
// so "Add note" and "Log out" on one page are two forms. At most four field
// sets count per method and action, so a form whose field names change with
// every page (random honeypot names) is not a new form on every page.
func (e *Engine) newForm(f *discover.Form) bool {
	names := make([]string, 0, len(f.Fields))
	for _, fl := range f.Fields {
		names = append(names, fl.Name)
	}
	slices.Sort(names)
	base := "f|" + f.Method + "|" + f.Action
	if !e.strs.Add(base + "|" + strings.Join(names, "&")) {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.formShapes[base] >= 4 || len(e.formShapes) >= 100000 && e.formShapes[base] == 0 {
		return false
	}
	e.formShapes[base]++
	return true
}

// samePathElsewhere reports whether to names the same path as u on another
// host or scheme.
func samePathElsewhere(u *url.URL, to string) bool {
	t, err := url.Parse(to)
	return err == nil && t.Path == u.Path && (t.Host != u.Host || t.Scheme != u.Scheme)
}

// declaresUTF8 reports whether a Content-Type states charset=utf-8.
func declaresUTF8(ct string) bool {
	i := strings.Index(strings.ToLower(ct), "charset=")
	if i < 0 {
		return false
	}
	v := strings.Trim(strings.ToLower(ct[i+len("charset="):]), "\" \t;")
	return v == "utf-8" || v == "utf8"
}

// plainASCII reports whether b holds only ASCII and no NUL byte (UTF-16
// text holds NULs): it reads the same in any encoding HTML allows but
// UTF-16.
func plainASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 || c == 0 {
			return false
		}
	}
	return true
}
