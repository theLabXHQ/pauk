package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
	jsx "github.com/theLabXHQ/pauk/internal/extract/js"
	"github.com/theLabXHQ/pauk/internal/extract/meta"
	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Inference from what the site has shown: endpoints that nothing names in
// full, but that follow from the shape of what it returned.

// REST items. A collection such as /api/orders that answers with a list of
// objects carrying ids has, by the usual convention, an item endpoint
// /api/orders/{id}. The ids are taken from the answer itself, so the item
// URLs requested are ones the application has just named; they are guesses
// all the same and are judged like guesses.

var restListKeys = []string{"data", "items", "results", "records", "content", "rows", "list", "hits", "entries", "elements", "values", "nodes"}
var restIDKeys = []string{"id", "_id", "uuid", "Id", "ID", "slug", "key", "code", "uid"}

// maxRestItems is how many item URLs one collection yields.
const maxRestItems = 2

func (e *Engine) restItems(j *job, body []byte) {
	if j.body != nil || j.u.RawQuery != "" && len(j.u.RawQuery) > 200 {
		return
	}
	p := strings.TrimSuffix(j.u.Path, "/")
	if p == "" || urlx.Ext(j.u) != "" {
		return
	}
	last := p[strings.LastIndexByte(p, '/')+1:]
	if last == "" || isNumber(last) {
		return // an item already, not a collection
	}
	t := bytes.TrimLeft(body, " \t\r\n")
	if len(t) == 0 || (t[0] != '[' && t[0] != '{') {
		return
	}
	var v any
	if json.Unmarshal(body, &v) != nil {
		return
	}
	arr, _ := v.([]any)
	if arr == nil {
		if m, ok := v.(map[string]any); ok {
			for _, k := range restListKeys {
				if a, ok := m[k].([]any); ok {
					arr = a
					break
				}
			}
		}
	}
	if len(arr) == 0 {
		return
	}
	n := 0
	for _, it := range arr {
		obj, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id := ""
		for _, k := range restIDKeys {
			switch x := obj[k].(type) {
			case string:
				if x != "" && len(x) <= 80 && !strings.ContainsAny(x, "/?#\n ") {
					id = x
				}
			case float64:
				if x == float64(int64(x)) {
					id = strconv.FormatInt(int64(x), 10)
				}
			}
			if id != "" {
				break
			}
		}
		if id == "" {
			continue
		}
		iu := *j.u
		iu.Path, iu.RawPath, iu.RawQuery = p+"/"+url.PathEscape(id), "", ""
		// The template is listed once an item is: a list of objects with
		// ids does not by itself mean that the ids address anything
		// (search results, a list of languages).
		e.mu.Lock()
		if len(e.restTmpl) < 100000 {
			e.restTmpl[urlx.Canonical(&iu, e.canon)] = restTemplate{
				url:    urlx.HostKey(j.u) + strings.TrimSuffix(j.u.EscapedPath(), "/") + "/{id}",
				parent: j.u.String(), depth: j.depth + 1,
			}
		}
		e.mu.Unlock()
		e.gate(discover.Candidate{URL: iu.String(), Kind: discover.KindAPI, Source: "rest", Tag: "item", Conf: discover.Inferred}, j)
		if n++; n >= maxRestItems {
			return
		}
	}
}

// restTemplate is an item template waiting for one of its items to be
// listed.
type restTemplate struct {
	url, parent string
	depth       int
}

// restItemDone lists the item template of a REST item once the item has
// answered as a route would, or was left unrequested by the budget: with something other than the host's
// not-found page, or with 401 or 403. A wall in front of every id (any id,
// made up or not, is refused) still says the route is there; a 404, a 500
// or the catch-all page does not.
func (e *Engine) restItemDone(r *output.Record) {
	u, err := urlx.Parse(r.URL)
	if err != nil {
		return
	}
	k := urlx.Canonical(u, e.canon)
	e.mu.Lock()
	t, ok := e.restTmpl[k]
	delete(e.restTmpl, k)
	e.mu.Unlock()
	if !ok {
		return
	}
	// An item the budget left unrequested proves nothing either way; the
	// template is listed on the strength of the collection, as an
	// inference.
	unchecked := r.Disposition == output.Budget
	walled := r.Status == 401 || r.Status == 403
	if !unchecked && (r.Soft404 && !walled || r.Status == 0 || r.Status == 404 || r.Status == 410 || r.Status >= 500) {
		return
	}
	if e.strs.Add("t||" + t.url) {
		e.emit(&output.Record{Type: "url", URL: t.url, Kind: string(discover.KindAPI), Source: "rest", Tag: "item-template",
			Confidence: discover.Inferred.String(), Parent: t.parent, Depth: t.depth, Disposition: output.Template})
	}
}

func isNumber(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Configuration values. Applications keep their API base in a place a
// crawler can read: a JSON file loaded at run time, a global set by an
// inline script, a <meta> tag. Code then writes fetch(cfg.apiBase + "/x"),
// which static analysis can only report as the template {apiBase}/x. The
// values seen are collected per host under their key, and a template whose
// placeholder names one of the keys is completed with the value.

var (
	cfgPairRe = regexp.MustCompile(`["']?([A-Za-z_$][\w$]{2,40})["']?\s*[:=]\s*["'](https?://[^"'\s<>]{3,300}|/[^"'\s<>]{1,300})["']`)
	metaRe    = regexp.MustCompile(`(?i)<meta\s+[^>]*?(?:name|property)\s*=\s*["']([^"']{3,60})["'][^>]*?content\s*=\s*["'](https?://[^"'\s<>]{3,300}|/[^"'\s<>]{1,300})["']`)
	holeRe    = regexp.MustCompile(`\{([A-Za-z_$][\w$]*)\}`)
)

const (
	maxCfgValues     = 4000
	maxCfgPending    = 4000
	minCfgKeyLen     = 3
	maxValuesPerKey  = 4
	maxResolveVisits = 8 // completions tried per template
)

// genericKeys name what a value is, not which service it is: a route
// table's "path", an image's "src". A placeholder with such a name cannot
// be completed from a configuration value.
var genericKeys = map[string]bool{"path": true, "url": true, "href": true, "src": true, "link": true, "route": true, "to": true,
	"from": true, "redirect": true, "image": true, "img": true, "icon": true, "file": true, "name": true, "title": true, "logo": true,
	"avatar": true, "thumbnail": true, "uri": true, "next": true, "prev": true, "self": true, "action": true, "target": true,
	"component": true, "template": true, "templateurl": true, "loadchildren": true, "page": true, "location": true, "value": true}

// normKey reduces a key to lower-case letters and digits: API_URL, apiUrl
// and api-url are one key.
func normKey(k string) string {
	var b strings.Builder
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteByte(c)
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + 32)
		}
	}
	return b.String()
}

// noteConfig records key/value pairs found in a document of host. ctype is
// "json", "html" or "js".
func (e *Engine) noteConfig(j *job, body []byte, ctype string) {
	if len(body) == 0 || len(body) > 4<<20 {
		return
	}
	host := urlx.HostKey(j.u)
	var pairs [][2]string
	switch ctype {
	case "json":
		var v any
		if json.Unmarshal(body, &v) == nil {
			walkConfig(v, "", 0, &pairs)
		}
	case "html":
		// Only the head holds <meta>; scan no further than its end.
		head := body
		if i := bytes.Index(head, []byte("</head")); i >= 0 {
			head = head[:i]
		} else if len(head) > 16<<10 {
			head = head[:16<<10]
		}
		// Each <meta> tag is matched on its own: the expression across the
		// whole head backtracked over every tag and took most of
		// noteConfig's time. A match lies within one tag ([^>] and the
		// value's class exclude '>'), so nothing is lost.
		for rest, n := head, 0; n < 50; {
			i := indexFold(rest, "<meta")
			if i < 0 {
				break
			}
			rest = rest[i:]
			end := bytes.IndexByte(rest, '>')
			if end < 0 {
				end = len(rest) - 1
			}
			if m := metaRe.FindSubmatch(rest[:end+1]); m != nil {
				pairs = append(pairs, [2]string{string(m[1]), string(m[2])})
				n++
			}
			rest = rest[end+1:]
		}
	case "js":
		for _, m := range cfgPairRe.FindAllSubmatch(body, 400) {
			pairs = append(pairs, [2]string{string(m[1]), string(m[2])})
		}
	}
	if len(pairs) == 0 {
		return
	}
	var wake []pendingTmpl
	e.mu.Lock()
	vals := e.cfgVals[host]
	if vals == nil {
		vals = map[string][]string{}
		e.cfgVals[host] = vals
	}
	for _, p := range pairs {
		k := normKey(p[0])
		if len(k) < minCfgKeyLen || genericKeys[k] || e.cfgCount >= maxCfgValues {
			continue
		}
		v := strings.TrimRight(p[1], "/")
		if v == "" || strings.Contains(v, "{") {
			continue
		}
		dup := false
		for _, x := range vals[k] {
			dup = dup || x == v
		}
		if dup || len(vals[k]) >= maxValuesPerKey {
			continue
		}
		vals[k] = append(vals[k], v)
		e.cfgCount++
		// Templates that waited for this key.
		keep := e.cfgPending[host][:0]
		for _, pt := range e.cfgPending[host] {
			if keyMatches(pt.key, k) {
				wake = append(wake, pt)
			} else {
				keep = append(keep, pt)
			}
		}
		e.cfgPending[host] = keep
	}
	e.mu.Unlock()
	for _, pt := range wake {
		e.resolveTemplate(pt.c, pt.parent)
	}
}

// walkConfig collects the URL-valued string members of a JSON document,
// keyed by their member name (or the parent's, for a bare string in an
// array).
func walkConfig(v any, key string, depth int, out *[][2]string) {
	if depth > 8 || len(*out) > 500 {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		for k, y := range x {
			walkConfig(y, k, depth+1, out)
		}
	case []any:
		for i, y := range x {
			if i > 50 {
				break
			}
			walkConfig(y, key, depth+1, out)
		}
	case string:
		if key != "" && (strings.HasPrefix(x, "http://") || strings.HasPrefix(x, "https://") || strings.HasPrefix(x, "/") && !strings.HasPrefix(x, "//")) && len(x) <= 300 && !strings.ContainsAny(x, " \n<>") {
			*out = append(*out, [2]string{key, x})
		}
	}
}

// keyMatches reports whether a placeholder name and a configuration key
// name the same thing: equal once normalised, or one ending with the other
// (window.__ENV__.API_URL is the placeholder {API_URL}; a config file may
// call it apiUrl or REACT_APP_API_URL).
func keyMatches(hole, key string) bool {
	if hole == key {
		return true
	}
	if len(hole) >= 5 && len(key) >= 5 {
		return strings.HasSuffix(hole, key) || strings.HasSuffix(key, hole)
	}
	return false
}

type pendingTmpl struct {
	key    string
	c      discover.Candidate
	parent *job
}

// resolveTemplate completes a template whose leading placeholder names a
// known configuration value, and gates the result as a guess. A template no
// value fits yet waits for one.
func (e *Engine) resolveTemplate(c discover.Candidate, parent *job) {
	m := holeRe.FindStringSubmatchIndex(c.URL)
	if m == nil || m[0] != 0 {
		return // only a leading placeholder is a base
	}
	key := normKey(c.URL[m[2]:m[3]])
	if len(key) < minCfgKeyLen || genericKeys[key] || parent.u == nil {
		return
	}
	host := urlx.HostKey(parent.u)
	rest := c.URL[m[1]:]
	e.mu.Lock()
	var bases []string
	for k, vs := range e.cfgVals[host] {
		if keyMatches(key, k) {
			bases = append(bases, vs...)
		}
	}
	if len(bases) == 0 {
		if len(e.cfgPending[host]) < maxCfgPending {
			// The template is resolved later, by whichever worker reads the
			// value; it gets a copy of the job that found it, taken here by
			// the worker that owns the job, so that the two never share
			// what gate writes to a parent.
			snap := *parent
			e.cfgPending[host] = append(e.cfgPending[host], pendingTmpl{key: key, c: c, parent: &snap})
		}
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()
	for i, b := range bases {
		if i >= maxResolveVisits {
			break
		}
		full := b + rest
		if strings.Contains(full, "{") {
			continue // other placeholders remain; the template is already reported
		}
		u, err := parent.u.Parse(full)
		if err != nil {
			continue
		}
		u.Fragment = ""
		e.gate(discover.Candidate{URL: u.String(), Method: c.Method, Kind: c.Kind, Source: "config", Tag: c.Tag,
			Conf: discover.Inferred, HeaderNames: c.HeaderNames, BodyKeys: c.BodyKeys, QueryKeys: c.QueryKeys}, parent)
	}
}

// allowMethods reports the methods a 405 answer's Allow header names for
// the URL, as endpoints of those methods. They are not sent.
func (e *Engine) allowMethods(j *job, h http.Header, status int) {
	if status != http.StatusMethodNotAllowed && h.Get("Allow") == "" {
		return
	}
	for _, f := range strings.Split(h.Get("Allow"), ",") {
		m := strings.ToUpper(strings.TrimSpace(f))
		switch m {
		case "", "GET", "HEAD", "OPTIONS", "TRACE", "CONNECT":
			continue
		}
		if len(m) > 12 {
			continue
		}
		e.gate(discover.Candidate{URL: j.u.String(), Method: m, Kind: discover.KindAPI, Source: "header", Tag: "Allow", Conf: discover.Observed}, j)
	}
}

// wasmStrings returns the printable runs of a WebAssembly module that look
// like paths or URLs, quoted, so that the JavaScript string scan reads them.
func wasmStrings(body []byte) []byte {
	if len(body) < 8 || !bytes.Equal(body[:4], []byte("\x00asm")) {
		return nil
	}
	var out bytes.Buffer
	start := -1
	flush := func(end int) {
		if start >= 0 && end-start >= 4 && end-start <= 512 {
			s := body[start:end]
			// A length byte or other data often runs into the string: start
			// at the first slash or scheme.
			if i := bytes.Index(s, []byte("http")); i > 0 && (bytes.IndexByte(s, '/') < 0 || i < bytes.IndexByte(s, '/')) {
				s = s[i:]
			} else if i := bytes.IndexByte(s, '/'); i > 0 {
				s = s[i:]
			}
			if len(s) >= 4 && (bytes.IndexByte(s, '/') >= 0 || bytes.IndexByte(s, '.') >= 0) {
				out.WriteByte('"')
				out.Write(bytes.ReplaceAll(s, []byte(`"`), nil))
				out.WriteString("\";\n")
			}
		}
		start = -1
	}
	for i, c := range body {
		if c >= 0x21 && c <= 0x7e {
			if start < 0 {
				start = i
			}
			continue
		}
		flush(i)
		if out.Len() > 1<<20 {
			break
		}
	}
	flush(len(body))
	return out.Bytes()
}

// processWS listens to a WebSocket endpoint for what the server sends on
// connect, and gates the URLs in it.
func (e *Engine) processWS(ctx context.Context, j *job) sched.Outcome {
	level := fetch.PlainHeaders
	if e.credsFor(ctx, j.u) {
		level = fetch.AllHeaders
	}
	body, status, err := e.client.Listen(ctx, j.u, level, fetch.StreamWait, 256<<10)
	e.requests.Add(1)
	if err != nil {
		e.count(e.errs, string(fetch.Classify(err)))
		return sched.Outcome{Result: sched.OK}
	}
	e.bytes.Add(int64(len(body)))
	e.cmu.Lock()
	e.status[status]++
	e.cmu.Unlock()
	e.realtimeURLs(body, j, "websocket")
	return sched.Outcome{Result: sched.OK}
}

// realtimeURLs gates the URLs in messages a server pushed: JSON or text
// lines. They are what the server stated, not guesses.
func (e *Engine) realtimeURLs(body []byte, j *job, tag string) {
	if len(body) == 0 {
		return
	}
	seen := map[string]bool{}
	gate := func(c discover.Candidate) {
		if seen[c.URL] {
			return
		}
		seen[c.URL] = true
		c.Source, c.Tag = "realtime", tag
		if c.Conf == discover.Inferred && !c.Template {
			c.Conf = discover.Declared
		}
		e.gate(c, j)
	}
	// SSE frames: "data: ..." lines carry the payload.
	var payload bytes.Buffer
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			payload.Write(bytes.TrimSpace(d))
			payload.WriteByte('\n')
		} else if !bytes.HasPrefix(line, []byte("event:")) && !bytes.HasPrefix(line, []byte("id:")) && !bytes.HasPrefix(line, []byte("retry:")) {
			payload.Write(line)
			payload.WriteByte('\n')
		}
	}
	res := jsx.Analyze(payload.Bytes(), j.u, j.u, jsx.Options{NoAST: true})
	for _, c := range res.Candidates {
		gate(c)
	}
	for _, c := range meta.TextURLs(payload.Bytes(), j.u, 500) {
		gate(c)
	}
}

// indexFold returns the index of the lower-case ASCII marker m in b,
// ignoring the case of b, or -1.
func indexFold(b []byte, m string) int {
	for i := 0; i+len(m) <= len(b); i++ {
		if b[i]|0x20 == m[0] && strings.EqualFold(string(b[i:i+len(m)]), m) {
			return i
		}
	}
	return -1
}
