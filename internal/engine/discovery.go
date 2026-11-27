package engine

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

var (
	gqlPathRe = regexp.MustCompile(`(?i)(^|/)(graphql|gql)(/|$)`)
	nextIDRe  = regexp.MustCompile(`"buildId"\s*:\s*"([A-Za-z0-9_.-]{4,64})"`)
	// nextRSCIDRe finds the build id in the first row of the app router's
	// payload, escaped inside self.__next_f.push([1,"..."]) in the HTML or
	// plain in an RSC response: 0:{"P":null,"b":"<id>",...} (Next.js 15),
	// 0:["<id>",[[...]]] (13 and 14).
	nextRSCIDRe = regexp.MustCompile(`(?:^|[\n"])0:(?:\{(?:\\?"P\\?":[^,]{1,40},)?\\?"b\\?":|\[)\\?"([A-Za-z0-9_-]{4,64})\\?"`)
	socketIORe  = regexp.MustCompile(`(?i)/socket\.io(/|/socket\.io(\.min|\.slim)?\.js)?$`)
)

// introspectionQuery asks a GraphQL endpoint for the names and arguments of
// its top-level operations. It reads; it changes nothing.
const introspectionQuery = `{"query":"query IntrospectionQuery { __schema { queryType { name fields { name args { name } } } mutationType { name fields { name args { name } } } subscriptionType { name fields { name args { name } } } } }"}`

// introspectionGET is the introspection query sent over GET: field names,
// descriptions (which sometimes name REST paths) and argument names.
const introspectionGET = `{__schema{queryType{name fields{name description args{name}}} mutationType{name fields{name description args{name}}} subscriptionType{name fields{name description args{name}}} types{name fields{name description}}}}`

// gateGraphQL reports one GraphQL operation found in code.
func (e *Engine) gateGraphQL(c discover.Candidate, parent *job) bool {
	if !e.strs.Add("g|" + c.URL) {
		return false
	}
	parentURL, host := "", ""
	if parent.u != nil {
		parentURL = parent.u.String()
		host = urlx.HostKey(parent.u)
	}
	r := &output.Record{Type: "graphql", Method: http.MethodPost, Kind: string(discover.KindGraphQL), Source: c.Source,
		Tag: c.Tag, Attr: c.Attr, Confidence: c.Conf.String(), Parent: parentURL, Depth: parent.depth + 1,
		Disposition: "reported", BodyKeys: c.BodyKeys, HeaderNames: c.HeaderNames}
	e.mu.Lock()
	r.URL = e.gqlEndpoint[host]
	if r.URL == "" {
		for _, ep := range e.gqlEndpoint {
			r.URL = ep // the endpoint of another host of the target is the better guess
			break
		}
	}
	if r.URL == "" {
		// The operation is often read before the request that names the
		// endpoint: wait for it.
		r.URL, r.Reason = parentURL, "endpoint-unknown"
		e.gqlWait = append(e.gqlWait, r)
		r = nil
	}
	e.mu.Unlock()
	if r != nil {
		e.emit(r)
	}
	return true
}

// flushGraphQL writes the operations that waited for an endpoint. With ep
// set they are attributed to it; at the end of the run they are written as
// they are.
func (e *Engine) flushGraphQL(ep string) {
	e.mu.Lock()
	wait := e.gqlWait
	e.gqlWait = nil
	e.mu.Unlock()
	for _, r := range wait {
		if ep != "" {
			r.URL, r.Reason = ep, ""
		}
		e.emit(r)
	}
}

// derive adds what an in-scope URL implies: the handshake of a socket.io
// path, and the introspection of a GraphQL endpoint.
func (e *Engine) derive(u *url.URL, c *discover.Candidate, parent *job) {
	if len(u.Path) < 4 || c.Source == "wordlist" {
		return
	}
	switch {
	case u.RawQuery == "" && (c.Method == "" || c.Method == "GET") && socketIORe.MatchString(u.Path):
		hu := *u
		hu.Path = u.Path[:strings.Index(strings.ToLower(u.Path), "/socket.io")] + "/socket.io/"
		hu.RawPath, hu.RawQuery = "", "EIO=4&transport=polling"
		e.gate(discover.Candidate{URL: hu.String(), Kind: discover.KindAPI, Source: c.Source, Tag: "socket.io", Conf: discover.Inferred}, parent)
	case gqlPathRe.MatchString(u.Path):
		host := urlx.HostKey(u)
		ep := *u
		ep.RawQuery, ep.Fragment = "", ""
		e.mu.Lock()
		_, known := e.gqlEndpoint[host]
		if !known {
			e.gqlEndpoint[host] = ep.String()
		}
		e.mu.Unlock()
		if !known {
			e.flushGraphQL(ep.String())
		}
		if !e.cfg.NoMethodProbe && e.strs.Add("gq|"+ep.String()) {
			// The introspection query is a read; over GET it is sent by
			// default. Over POST only with GraphQLIntrospect.
			gu := ep
			gu.RawQuery = "query=" + url.QueryEscape(introspectionGET)
			c := discover.Candidate{URL: gu.String(), Kind: discover.KindAPI, Source: "graphql", Tag: "introspection", Conf: discover.Inferred}
			e.sch.Push(&sched.Item{Host: urlx.HostKey(&gu), Prio: (parent.depth+1)*3 + 2, V: &job{u: &gu, depth: parent.depth + 1, parent: ep.String(), cand: c}})
		}
		if e.cfg.GraphQLIntrospect && e.strs.Add("gi|"+ep.String()) {
			ic := discover.Candidate{URL: ep.String(), Method: http.MethodPost, Kind: discover.KindAPI, Source: "graphql", Tag: "introspection", Conf: discover.Inferred}
			e.submit(&ep, &formBody{Method: http.MethodPost, Type: "application/json", Data: introspectionQuery}, ic, parent)
		}
	}
}

// submit queues a request that carries a body. Such requests are made only
// for what the user turned on: form submission and GraphQL introspection.
// It reports whether the request was queued.
func (e *Engine) submit(u *url.URL, body *formBody, c discover.Candidate, parent *job) bool {
	key := e.hasher.Sum(body.Method, urlx.Canonical(u, e.canon), []byte(body.Data))
	if !e.seen.Add(key) {
		return false
	}
	e.jr.Seen(key)
	parentURL := ""
	if parent.u != nil {
		parentURL = parent.u.String()
	}
	depth := parent.depth + 1
	r := recordFor(&c, u.String(), depth, parentURL)
	if ok, rule := e.scope.Decide(u); !ok {
		r.Disposition, r.Reason = output.OutOfScope, rule
		e.emit(r)
		return false
	}
	if depth > e.cfg.MaxDepth+1 {
		r.Disposition = output.DepthLimit
		e.emit(r)
		return false
	}
	j := &job{u: u, key: key, depth: depth, hops: parent.hops, parent: parentURL, cand: c, body: body}
	if e.jr != nil {
		sj := saveJob(j)
		sj.K = 0
		if b, err := json.Marshal(sj); err == nil {
			j.jseq = e.jr.Enqueued(key, b)
		}
	}
	if !e.sch.Push(&sched.Item{Host: urlx.HostKey(u), Prio: depth*3 + 2, V: j}) {
		r.Disposition, r.Error = output.Error, "cancelled"
		e.emit(r)
		return false
	}
	return true
}

// formFields picks the value each field of a form is submitted with: its
// default, or a neutral value for an empty text field. ok is false for a
// form that must not be submitted unattended.
func formFields(f *discover.Form, post bool, values map[string]string) (q url.Values, ok bool) {
	q = url.Values{}
	if post && riskyWords(strings.Join(f.Labels, " ")) { // "<span>Log</span> out"
		return nil, false
	}
	for _, fl := range f.Fields {
		t := strings.ToLower(fl.Type)
		if post {
			// A password field makes it a sign-in or account form: a guess
			// there is a failed login, and enough of them lock an account.
			if t == "password" || t == "file" {
				return nil, false
			}
			if riskyWords(fl.Name) || (t == "submit" || t == "button") && riskyWords(fl.Value) {
				return nil, false
			}
		}
		if fl.Name == "" {
			continue
		}
		if (t == "checkbox" || t == "radio") && q.Has(fl.Name) {
			continue // one choice per group
		}
		v, ok := fieldValue(fl, values)
		if !ok {
			continue
		}
		q.Add(fl.Name, v)
	}
	return q, len(q) > 0
}

// submitForm sends a form whose method is not GET, once, with its default
// values. Only with Config.SubmitPOST.
func (e *Engine) submitForm(f *discover.Form, j *job) {
	u, err := urlx.Parse(f.Action)
	if err != nil || riskyWords(u.Path) || riskyWords(u.RawQuery) {
		e.count(e.disp, "form-not-submitted")
		return
	}
	switch f.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return // DELETE and the like are never sent
	}
	q, ok := formFields(f, true, e.cfg.FormValues)
	if !ok {
		e.count(e.disp, "form-not-submitted")
		return
	}
	// One submission per method and action: forms of several shapes post
	// there (a field more on one page), and each submission writes.
	if !e.strs.Add("fs|" + f.Method + "|" + f.Action) {
		return
	}
	body := &formBody{Method: f.Method, Type: "application/x-www-form-urlencoded", Data: q.Encode()}
	if strings.HasPrefix(strings.ToLower(f.Enctype), "multipart/") {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		for k, vs := range q {
			for _, v := range vs {
				mw.WriteField(k, v)
			}
		}
		mw.Close()
		body.Type, body.Data = mw.FormDataContentType(), b.String()
	}
	c := discover.Candidate{URL: u.String(), Method: f.Method, Kind: discover.KindForm, Source: "form", Tag: "submit", Conf: discover.Declared}
	for k := range q {
		c.BodyKeys = append(c.BodyKeys, k)
	}
	e.submit(u, body, c, j)
}

// introspected reads the answer to the introspection query and reports the
// operations of the schema.
func (e *Engine) introspected(j *job, resp *fetch.Response) int {
	type field struct {
		Name string
		Args []struct{ Name string }
	}
	type typ struct{ Fields []field }
	var doc struct {
		Data struct {
			Schema struct {
				QueryType, MutationType, SubscriptionType *struct {
					Name   string
					Fields []field
				}
				Types []struct {
					Name   string
					Fields []field
				}
			} `json:"__schema"`
		}
	}
	if json.Unmarshal(resp.Body, &doc) != nil {
		return 0
	}
	byName := map[string][]field{}
	for _, t := range doc.Data.Schema.Types {
		byName[t.Name] = t.Fields
	}
	root := func(t *struct {
		Name   string
		Fields []field
	}) *typ {
		if t == nil {
			return nil
		}
		if len(t.Fields) == 0 {
			// The fields are given with the type list, not with the root.
			return &typ{Fields: byName[t.Name]}
		}
		return &typ{Fields: t.Fields}
	}
	n := 0
	add := func(kind string, t *typ) {
		if t == nil {
			return
		}
		for i, f := range t.Fields {
			if i >= 2000 {
				break
			}
			c := discover.Candidate{URL: "graphql:" + kind + ":" + f.Name, Kind: discover.KindGraphQL, Source: "introspection",
				Tag: kind, Attr: f.Name, Conf: discover.Observed, BodyKeys: []string{f.Name}}
			for _, a := range f.Args {
				c.HeaderNames = append(c.HeaderNames, a.Name)
			}
			if e.gateGraphQL(c, j) {
				n++
			}
		}
	}
	s := doc.Data.Schema
	add("query", root(s.QueryType))
	add("mutation", root(s.MutationType))
	add("subscription", root(s.SubscriptionType))
	return n
}

// nextManifests queues the build manifests of a Next.js application, whose
// URLs contain a build id that only the page's data states.
func (e *Engine) nextManifests(body []byte, res *discover.Result, j *job) {
	if !bytes.Contains(body, []byte("/_next/")) {
		return
	}
	m := nextIDRe.FindSubmatch(body)
	if m == nil {
		// The app router states the build id only in its payload; the
		// manifest still lists the pages router's routes beside it.
		if m = nextRSCIDRe.FindSubmatch(body); m == nil {
			return
		}
	}
	// Chunks may be served from another host (assetPrefix): take the base
	// from a script the page loads.
	base := urlx.HostKey(j.u) + "/_next/"
	for i := range res.Candidates {
		if c := &res.Candidates[i]; c.Kind == discover.KindScript {
			if k := strings.Index(c.URL, "/_next/static/"); k > 0 {
				base = c.URL[:k+len("/_next/")]
				break
			}
		}
	}
	for _, name := range []string{"_buildManifest.js", "_ssgManifest.js"} {
		e.gate(discover.Candidate{URL: base + "static/" + string(m[1]) + "/" + name, Kind: discover.KindScript, Source: "next", Tag: "build-id", Conf: discover.Inferred}, j)
	}
}

var (
	surfaceHigh = regexp.MustCompile(`(?i)(^|/)(api|rest|graphql|gql|rpc|ajax|v[0-9]+|admin|manage|console|dashboard|internal|private|debug|actuator|config|settings|account|user|users|auth|login|oauth|sso|token|session|upload|import|export|backup|download|file|files|report|search|query|proxy|redirect|callback|webhook)(/|$|\.)`)
	surfaceLow  = regexp.MustCompile(`(?i)(^|/)(blog|news|article|articles|post|posts|press|docs|doc|help|faq|about|legal|terms|privacy|tag|tags|category|categories|archive|page|product|products|item|items)(/|$)`)
)

// prio places a job in the frontier. Lower is served first within a host.
//
//	bfs      depth first, then: new URL shape, known shape, guess
//	dfs      the same with depth reversed
//	random   as bfs; the scheduler picks at random within a tier
//	novelty  new URL shape or new parameter name first, at any depth
//	surface  what a tester looks at first: parameters, API-like and
//	         privileged-looking paths, form targets; content pages last
func (e *Engine) prio(depth, class int, u *url.URL, c *discover.Candidate) int {
	span := e.cfg.MaxDepth + 2
	if depth >= span {
		depth = span - 1
	}
	switch e.cfg.Strategy {
	case "dfs":
		return (e.cfg.MaxDepth-depth)*3 + class
	case "novelty":
		if class == 1 && u.RawQuery != "" {
			host := urlx.HostKey(u)
			for name := range u.Query() {
				if e.paramNames.Add(host + "|" + name) {
					class = 0
				}
			}
		}
		return class*span + depth
	case "surface":
		tier := 1
		switch {
		case class == 2:
			tier = 3
		case u.RawQuery != "" || c.Kind == discover.KindAPI || c.Kind == discover.KindForm || surfaceHigh.MatchString(u.Path):
			tier = 0
		case class == 1 && surfaceLow.MatchString(u.Path):
			tier = 2
		}
		return tier*span + depth
	}
	return depth*3 + class
}

// risky are the words that make a form, or one of its fields or buttons, one
// that is not submitted unattended.
var risky = map[string]bool{
	"logout": true, "logoff": true, "signout": true, "signoff": true,
	"delete": true, "remove": true, "destroy": true, "drop": true, "purge": true, "wipe": true, "erase": true, "reset": true,
	"unsubscribe": true, "deactivate": true, "cancel": true, "terminate": true, "revoke": true, "uninstall": true,
	"pay": true, "payment": true, "checkout": true, "purchase": true, "buy": true, "transfer": true, "withdraw": true, "donate": true,
	"upload": true, "import": true, "install": true, "shutdown": true, "reboot": true, "restart": true,
	// Password recovery mails the account's owner: WordPress's
	// wp-login.php?action=lostpassword was submitted by --forms all.
	"lostpassword": true, "forgot": true, "forgotten": true, "forgotpassword": true, "resetpassword": true,
	"passwordreset": true, "recover": true, "recovery": true,
}

// riskyWords reports whether s holds one of the risky words as a whole word.
// Words are split at anything that is not a letter and at camelCase humps,
// so "deleteUser" and "account/delete" match and "payload" does not.
func riskyWords(s string) bool {
	prev := ""
	start := -1
	flush := func(end int) bool {
		if start < 0 {
			return false
		}
		w := strings.ToLower(s[start:end])
		start = -1
		if risky[w] || risky[prev+w] { // "log" + "out", "sign" + "off"
			return true
		}
		prev = w
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		switch {
		case !letter:
			if flush(i) {
				return true
			}
		case start < 0:
			start = i
		case c >= 'A' && c <= 'Z' && s[i-1] >= 'a' && s[i-1] <= 'z':
			if flush(i) {
				return true
			}
			start = i
		}
	}
	return flush(len(s))
}

// engineIOURL removes the per-connection parameters from an engine.io
// (socket.io) request: t, a cache-busting value made anew for every
// request, and sid, the session the server handed out. Every page a browser
// loads opens its own connection, so without this each render lists the
// same endpoint again. Other parameters keep their order. A URL that is not
// an engine.io request (EIO and transport both present) is returned as is.
func engineIOURL(raw string) string {
	q := strings.IndexByte(raw, '?')
	if q < 0 || !strings.Contains(raw[q:], "EIO=") || !strings.Contains(raw[q:], "transport=") {
		return raw
	}
	query, frag := raw[q+1:], ""
	if h := strings.IndexByte(query, '#'); h >= 0 {
		query, frag = query[:h], query[h:]
	}
	var keep []string
	eio, transport, dropped := false, false, false
	for _, p := range strings.Split(query, "&") {
		name, _, _ := strings.Cut(p, "=")
		switch name {
		case "EIO":
			eio = true
		case "transport":
			transport = true
		case "t", "sid":
			dropped = true
			continue
		}
		keep = append(keep, p)
	}
	if !eio || !transport || !dropped {
		return raw
	}
	return raw[:q+1] + strings.Join(keep, "&") + frag
}

// routePattern turns the dynamic segments of a file-system router's route
// (Next.js, Nuxt, SvelteKit, Astro, Qwik), [id], [...slug] and [[...rest]],
// into the holes of a template: /users/{id}. It reports false when the path
// has none. A segment that only starts so is a file name
// (pages/[id]-0f93.js, [slug].js), not a route. On the 124 public sites
// routes named so came from page data ("page":"/users/[id]"), response
// headers, markup and scripts; requested as written they answered 404 and
// 500.
func routePattern(raw string) (string, bool) {
	i := strings.Index(raw, "/[")
	if i < 0 {
		return "", false
	}
	start := 0
	if k := strings.Index(raw, "://"); k >= 0 {
		start = k + 3
		if j := strings.IndexByte(raw[start:], '/'); j >= 0 {
			start += j
		} else {
			return "", false
		}
	}
	end := len(raw)
	if j := strings.IndexAny(raw[start:], "?#"); j >= 0 {
		end = start + j
	}
	if i < start || i >= end {
		return "", false
	}
	segs := strings.Split(raw[start:end], "/")
	found := false
	for n, sg := range segs {
		name, ok := dynSegment(sg)
		if !ok {
			continue
		}
		segs[n] = "{" + name + "}"
		found = true
	}
	if !found {
		return "", false
	}
	return raw[:start] + strings.Join(segs, "/") + raw[end:], true
}

// dynSegment returns the parameter name of one path segment written
// [name], [...name] or [[...name]].
func dynSegment(sg string) (string, bool) {
	if len(sg) < 3 || sg[0] != '[' || sg[len(sg)-1] != ']' {
		return "", false
	}
	inner := sg
	for k := 0; k < 2 && strings.HasPrefix(inner, "[") && strings.HasSuffix(inner, "]"); k++ {
		inner = inner[1 : len(inner)-1]
	}
	inner = strings.TrimPrefix(inner, "...")
	if inner == "" || len(inner) > 40 || inner[0] >= '0' && inner[0] <= '9' {
		return "", false
	}
	for k := 0; k < len(inner); k++ {
		if c := inner[k]; !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return "", false
		}
	}
	return inner, true
}

// fieldValue picks the value a form field is submitted with. A value the
// user gave for the field's name (Config.FormValues) comes first: the exact
// name, else the longest given name the field's name contains ("email" for
// user_email); a hidden field keeps its own value unless named exactly.
// Then the field's default, then a neutral value its type and HTML5
// constraints (min, max, maxlength) accept. ok is false for a control that
// is not sent.
func fieldValue(fl discover.Field, values map[string]string) (string, bool) {
	t := strings.ToLower(fl.Type)
	switch t {
	case "submit", "button", "image", "reset", "file", "password":
		return "", false
	}
	if v, how := userValue(fl.Name, values); how == 2 || how == 1 && t != "hidden" && t != "checkbox" && t != "radio" {
		return v, true
	}
	v := fl.Value
	if v != "" || t == "hidden" || t == "select" {
		return v, true
	}
	switch t {
	case "email":
		v = "test@example.com"
	case "number", "range":
		v = "1"
		if lo, err := strconv.ParseFloat(fl.Min, 64); err == nil && lo > 1 {
			v = fl.Min
		} else if hi, err := strconv.ParseFloat(fl.Max, 64); err == nil && hi < 1 {
			v = fl.Max
		}
	case "url":
		v = "https://example.com/"
	case "tel":
		v = "5550100"
	case "date":
		v = "2020-01-01"
		if len(fl.Min) == 10 && fl.Min > v {
			v = fl.Min
		} else if len(fl.Max) == 10 && fl.Max < v {
			v = fl.Max
		}
	case "checkbox", "radio":
		v = "on"
	default:
		v = "test"
	}
	if fl.MaxLen > 0 && len(v) > fl.MaxLen {
		v = v[:fl.MaxLen]
	}
	return v, true
}

// userValue looks name up in values: 2 for the exact name, 1 for a given
// name that is one or more whole words of it (user_email and userEmail hold
// "email"; qty does not hold "q"), 0 for none. Names are compared in lower
// case; the longest match wins.
func userValue(name string, values map[string]string) (string, int) {
	if len(values) == 0 || name == "" {
		return "", 0
	}
	if v, ok := values[strings.ToLower(name)]; ok {
		return v, 2
	}
	n := "_" + nameWords(name) + "_"
	best, bv := "", ""
	for k, v := range values {
		w := nameWords(k)
		if w != "" && len(w) > len(best) && strings.Contains(n, "_"+w+"_") {
			best, bv = w, v
		}
	}
	if best == "" {
		return "", 0
	}
	return bv, 1
}

// nameWords writes a field name as lower-case words joined by "_":
// "billing[userEmail]" -> "billing_user_email".
func nameWords(s string) string {
	var b strings.Builder
	prevLower := false
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			if prevLower {
				b.WriteByte('_')
			}
			b.WriteRune(r + 'a' - 'A')
			prevLower = false
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r > 127:
			b.WriteRune(r)
			prevLower = true
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "_") {
				b.WriteByte('_')
			}
			prevLower = false
		}
	}
	return strings.Trim(b.String(), "_")
}
