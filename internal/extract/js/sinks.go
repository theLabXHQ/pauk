package jsx

import (
	"regexp"
	"strings"

	"github.com/tdewolff/parse/v2/js"

	"github.com/theLabXHQ/pauk/internal/discover"
)

var axiosMethods = map[string]int{ // method -> index of the data argument, -1 = none
	"get": -1, "delete": -1, "head": -1, "options": -1,
	"post": 1, "put": 1, "patch": 1, "postForm": 1, "putForm": 1, "patchForm": 1,
	"request": -1,
}

var jqueryMethods = map[string]bool{"ajax": true, "get": true, "post": true, "getJSON": true, "getScript": true}

// genericMethods are member names that, on an unknown receiver, usually mean
// an HTTP client wrapper. The value is the HTTP method.
var genericMethods = map[string]string{
	"get": "", "post": "POST", "put": "PUT", "patch": "PATCH", "delete": "DELETE", "request": "", "fetch": "",
}

func normMethod(m string) (string, bool) {
	if len(m) < 3 || len(m) > 7 {
		return "", false
	}
	m = strings.ToUpper(m)
	switch m {
	case "GET":
		return "", true // "" means GET
	case "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		return m, true
	}
	return "", false
}

// methods evaluates a method expression to the HTTP methods it can take.
func (a *analyzer) methods(e js.IExpr) []string {
	if e == nil {
		return one("")
	}
	var out []string
	for _, v := range a.evalTop(e) {
		if m, ok := normMethod(v); ok {
			out = union(out, []string{m})
		}
	}
	if len(out) == 0 {
		return one("")
	}
	if len(out) > 4 {
		out = out[:4]
	}
	return out
}

func argAt(args []js.Arg, i int) js.IExpr {
	if i < len(args) && !args[i].Rest {
		return args[i].Value
	}
	return nil
}

func (a *analyzer) obj(e js.IExpr) *js.ObjectExpr {
	if e == nil {
		return nil
	}
	a.steps = 0
	return a.object(e, 0)
}

// headerNames returns the header names of a headers option: an object
// literal or new Headers({...}).
func (a *analyzer) headerNames(e js.IExpr) []string {
	if e == nil {
		return nil
	}
	if ne, ok := ungroup(e).(*js.NewExpr); ok && ne.Args != nil && len(ne.Args.List) > 0 {
		e = ne.Args.List[0].Value
	}
	return objKeys(a.obj(e))
}

// bodyKeys returns the top-level keys of a request body: an object literal,
// JSON.stringify({...}), qs.stringify({...}), new URLSearchParams({...}).
func (a *analyzer) bodyKeys(e js.IExpr) []string {
	for i := 0; i < 4 && e != nil; i++ {
		e = ungroup(e)
		switch n := e.(type) {
		case *js.CallExpr:
			p := a.path(n.X)
			if len(n.Args.List) == 0 || len(p) == 0 {
				return nil
			}
			switch p[len(p)-1] {
			case "stringify", "param":
				e = n.Args.List[0].Value
				continue
			}
			return nil
		case *js.NewExpr:
			if v, ok := n.X.(*js.Var); ok && string(v.Data) == "URLSearchParams" && n.Args != nil && len(n.Args.List) > 0 {
				e = n.Args.List[0].Value
				continue
			}
			return nil
		case *js.Var:
			v := canon(n)
			if init, ok := a.constInit(v); ok {
				if _, isObj := ungroup(init).(*js.ObjectExpr); !isObj {
					e = init
					continue
				}
			}
		}
		break
	}
	return objKeys(a.obj(e))
}

func (a *analyzer) call(n *js.CallExpr) {
	args := n.Args.List
	// What a function defined here does with the arguments is analysed
	// by following the call; the guess that an unknown function taking a
	// path is an HTTP client is then not needed.
	inlined := a.inlineCall(n)
	if l, ok := asLit(n.X); ok && l.TokenType == js.ImportToken {
		if e := argAt(args, 0); e != nil {
			a.emit(a.evalTop(e), sink{kind: discover.KindScript, tag: "import", conf: discover.Declared, script: true, module: true})
		}
		return
	}
	if d, ok := n.X.(*js.DotExpr); ok && isName(d.Y, "withUrl") {
		// SignalR: new HubConnectionBuilder().withUrl("/hub"). The hub is
		// reached by a negotiate request and then a socket.
		if e := argAt(args, 0); e != nil {
			vals := a.evalTop(e)
			a.emit(vals, sink{kind: discover.KindWebSocket, tag: "signalr", conf: discover.Declared, ws: true})
			var neg []string
			for _, v := range vals {
				if v != "" && !hasHole(v) && !strings.ContainsAny(v, "?#") {
					neg = append(neg, strings.TrimSuffix(v, "/")+"/negotiate?negotiateVersion=1")
				}
			}
			a.emit(neg, sink{kind: discover.KindAPI, tag: "signalr", method: "POST", conf: discover.Inferred})
		}
		return
	}
	if d, ok := n.X.(*js.DotExpr); ok {
		if l, ok := asLit(d.Y); ok && patternMethods[string(l.Data)] {
			// url.indexOf("/negotiate?"): a piece looked for in a string,
			// not a URL. SignalR's client has that line; its string had been
			// requested as /negotiate? and answered 404.
			if sl, ok := asLit(argAt(args, 0)); ok && sl.TokenType == js.StringToken && len(a.suppress) < maxCandidates {
				a.suppress[strLit(sl.Data)] = struct{}{}
			}
		}
	}
	// $fetch(leaf, {baseURL}), ky(leaf, {prefixUrl}), got(leaf, {prefixUrl}):
	// a base given with the request.
	if len(args) >= 2 {
		if o := a.obj(argAt(args, 1)); o != nil {
			for _, k := range []string{"baseURL", "baseUrl", "prefixUrl", "prefixURL"} {
				if b := objProp(o, k); b != nil {
					a.emit(combineBase(a.evalTop(b), a.evalTop(argAt(args, 0))), sink{kind: discover.KindAPI, tag: "baseURL", conf: discover.Declared, method: a.methodOf(o)})
					break
				}
			}
		}
	}
	// Router definitions are often chained: $routeProvider.when(...).when(...)
	if d, ok := n.X.(*js.DotExpr); ok {
		if l, ok := asLit(d.Y); ok && (string(l.Data) == "when" || string(l.Data) == "state") {
			if a.angularJSRoute([]string{string(l.Data)}, args) {
				return
			}
		}
	}
	full := a.path(n.X)
	if len(full) == 0 {
		return
	}
	a.trpc(full, args)
	p := stripGlobals(full)
	global := len(p) != len(full)
	last := p[len(p)-1]

	if len(p) == 1 {
		switch last {
		case "require", "requirejs", "define":
			a.amdDeps(last, args)
		case "fetch":
			a.fetchSink(argAt(args, 0), argAt(args, 1), "fetch")
		case "importScripts":
			for i := range args {
				if e := argAt(args, i); e != nil {
					a.emit(a.evalTop(e), sink{kind: discover.KindScript, tag: "importScripts", conf: discover.Declared, script: true})
				}
			}
		case "axios":
			a.axiosSink("axios", a.axiosBases(nil), argAt(args, 0), argAt(args, 1), "", nil, discover.Declared)
		case "open":
			if global && len(args) >= 1 {
				a.emit(a.evalTop(args[0].Value), sink{kind: discover.KindLink, tag: "window.open", conf: discover.Declared})
			}
		default:
			if bases, ok := a.axiosInstance(n.X, p); ok {
				a.axiosSink("axios", bases, argAt(args, 0), argAt(args, 1), "", nil, discover.Declared)
			}
		}
		return
	}

	recv := p[len(p)-2]
	switch {
	case recv == "navigator" && last == "sendBeacon":
		if e := argAt(args, 0); e != nil {
			a.emit(a.evalTop(e), sink{kind: discover.KindAPI, tag: "sendBeacon", method: "POST", conf: discover.Declared,
				body: a.bodyKeys(argAt(args, 1))})
		}
		return
	case recv == "serviceWorker" && last == "register":
		if e := argAt(args, 0); e != nil {
			// Resolved against the document, as the browser does.
			a.emit(a.evalTop(e), sink{kind: discover.KindScript, tag: "serviceWorker.register", conf: discover.Declared})
		}
		return
	case recv == "location" && (last == "assign" || last == "replace"):
		if e := argAt(args, 0); e != nil {
			a.emit(a.evalTop(e), sink{kind: discover.KindLink, tag: "location." + last, conf: discover.Declared})
		}
		return
	case recv == "history" && (last == "pushState" || last == "replaceState"):
		if e := argAt(args, 2); e != nil {
			a.emit(a.evalTop(e), sink{kind: discover.KindLink, tag: "history." + last, conf: discover.Declared})
		}
		return
	case (recv == "$" || recv == "jQuery") && len(p) == 2 && jqueryMethods[last]:
		// Minifiers use $ as an ordinary local name ($.get("key") on a Map),
		// so unless $ is the undeclared global, the short helpers must be
		// given something that looks like a URL.
		var guess uint8
		if recv == "$" && (last == "get" || last == "post") {
			if v, ok := recvExpr(n.X).(*js.Var); !ok || canon(v).Decl != js.NoDecl {
				guess = guessAny
			}
		}
		a.jquerySink(last, args, guess)
		return
	case last == "ajax":
		if o := a.obj(argAt(args, 0)); o != nil && objProp(o, "url") != nil {
			a.jquerySink(last, args, 0)
		}
		return
	}

	switch {
	case last == "addModule":
		// Worklets (paint, audio, animation, layout) load a module that
		// resolves against the document.
		if e := argAt(args, 0); e != nil {
			a.emit(a.evalTop(e), sink{kind: discover.KindScript, tag: recv + ".addModule", conf: discover.Declared, guess: guessAny})
		}
		return
	case recv == "import.meta" && last == "resolve":
		if e := argAt(args, 0); e != nil {
			a.emit(a.evalTop(e), sink{kind: discover.KindResource, tag: "import.meta.resolve", conf: discover.Declared, script: true, module: true})
		}
		return
	case recv == "document" && (last == "write" || last == "writeln"):
		a.documentWrite(args)
		return
	case (recv == "$" || recv == "jQuery") && last == "ajaxSetup":
		if o := a.obj(argAt(args, 0)); o != nil {
			if u := objProp(o, "url"); u != nil {
				a.emit(a.evalTop(u), sink{kind: discover.KindAPI, tag: "ajaxSetup", conf: discover.Declared})
			}
		}
		return
	case (recv == "require" || recv == "requirejs") && last == "config":
		a.amdConfig(a.obj(argAt(args, 0)))
		return
	}

	if dataIdx, ok := axiosMethods[last]; ok {
		var bases []string
		isAxios := false
		if recv == "axios" && len(p) == 2 {
			bases, isAxios = a.axiosBases(nil), true
		} else if rx := recvExpr(n.X); rx != nil {
			bases, isAxios = a.axiosInstance(rx, p[:len(p)-1])
		}
		if isAxios {
			if last == "request" {
				a.axiosSink("axios.request", bases, argAt(args, 0), nil, "", nil, discover.Declared)
				return
			}
			m, _ := normMethod(strings.TrimSuffix(last, "Form"))
			var data js.IExpr
			cfg := argAt(args, 1)
			if dataIdx >= 0 {
				data, cfg = argAt(args, dataIdx), argAt(args, dataIdx+1)
			}
			a.axiosSink("axios."+last, bases, argAt(args, 0), cfg, m, data, discover.Declared)
			return
		}
	}

	if last == "open" && len(args) >= 2 {
		// XMLHttpRequest: x.open("POST", url)
		if ms, ok := a.exact(args[0].Value); ok {
			if m, ok := normMethod(ms); ok {
				s := sink{kind: discover.KindAPI, tag: "xhr", method: m, conf: discover.Declared}
				if rx := recvExpr(n.X); rx != nil {
					if key := a.recvKey(rx); key != nil {
						s.headers = a.xhrHeaders[key]
					}
				}
				a.emit(a.evalTop(args[1].Value), s)
				return
			}
		}
	}

	if m, ok := genericMethods[last]; ok && len(args) >= 1 && !args[0].Rest && !inlined {
		a.genericSink(last, m, args)
	}
}

// recvExpr returns the receiver of a method call callee.
func recvExpr(callee js.IExpr) js.IExpr {
	switch c := ungroup(callee).(type) {
	case *js.DotExpr:
		return c.X
	case *js.IndexExpr:
		return c.X
	}
	return nil
}

func (a *analyzer) fetchSink(urlExpr, optsExpr js.IExpr, tag string) {
	if urlExpr == nil {
		return
	}
	if ne, ok := ungroup(urlExpr).(*js.NewExpr); ok && tag == "fetch" {
		if v, ok := ne.X.(*js.Var); ok && string(v.Data) == "Request" {
			return // reported by the Request sink
		}
	}
	s := sink{kind: discover.KindAPI, tag: tag, conf: discover.Declared}
	methods := one("")
	if opts := a.obj(optsExpr); opts != nil {
		methods = a.methods(objProp(opts, "method"))
		s.headers = a.headerNames(objProp(opts, "headers"))
		s.body = a.bodyKeys(objProp(opts, "body"))
	}
	vals := a.evalTop(urlExpr)
	for _, m := range methods {
		s.method = m
		a.emit(vals, s)
	}
}

// axiosBases returns the baseURL alternatives for a create() config, falling
// back to axios.defaults.baseURL.
func (a *analyzer) axiosBases(cfg *js.ObjectExpr) []string {
	if b := objProp(cfg, "baseURL"); b != nil {
		return a.evalTop(b)
	}
	if a.axiosDefault != nil {
		return a.evalTop(a.axiosDefault)
	}
	return nil
}

// axiosInstance reports whether e (with member path p) is an axios instance:
// a variable or member assigned from axios.create(...) or from any
// X.create({baseURL: ...}).
func (a *analyzer) axiosInstance(e js.IExpr, p []string) ([]string, bool) {
	var init js.IExpr
	if v, ok := ungroup(e).(*js.Var); ok && v != nil {
		i, ok := a.constInit(canon(v))
		if !ok {
			return nil, false
		}
		init = i
	} else if i, ok := a.instPaths[strings.Join(p, ".")]; ok {
		init = i
	} else {
		return nil, false
	}
	c, ok := ungroup(init).(*js.CallExpr)
	if !ok {
		return nil, false
	}
	cp := stripGlobals(a.path(c.X))
	if len(cp) < 2 || cp[len(cp)-1] != "create" {
		return nil, false
	}
	cfg := a.obj(argAt(c.Args.List, 0))
	if cp[len(cp)-2] != "axios" && objProp(cfg, "baseURL") == nil {
		return nil, false
	}
	return a.axiosBases(cfg), true
}

// axiosSink handles axios(config), axios(url, config) and the method
// helpers. first is the URL or, when it is an object, the config.
func (a *analyzer) axiosSink(tag string, bases []string, first, cfgExpr js.IExpr, method string, data js.IExpr, conf discover.Confidence) {
	if first == nil {
		return
	}
	s := sink{kind: discover.KindAPI, tag: tag, conf: conf}
	var urls []string
	cfg := a.obj(cfgExpr)
	if o, isObj := ungroup(first).(*js.ObjectExpr); isObj {
		cfg = o
	} else if o := a.obj(first); o != nil && objProp(o, "url") != nil {
		cfg = o
	} else {
		urls = a.evalTop(first)
	}
	methods := one(method)
	if cfg != nil {
		if urls == nil {
			u := objProp(cfg, "url")
			if u == nil {
				return
			}
			urls = a.evalTop(u)
		}
		if method == "" {
			methods = a.methods(objProp(cfg, "method"))
		}
		if b := objProp(cfg, "baseURL"); b != nil {
			bases = a.evalTop(b)
		}
		s.headers = a.headerNames(objProp(cfg, "headers"))
		if data == nil {
			data = objProp(cfg, "data")
		}
		s.query = a.queryKeys(objProp(cfg, "params"))
	}
	s.body = a.bodyKeys(data)
	vals := combineBase(bases, urls)
	for _, m := range methods {
		s.method = m
		a.emit(vals, s)
	}
}

// combineBase applies axios' baseURL rule: an absolute URL ignores the base,
// anything else is joined with exactly one slash.
func combineBase(bases, urls []string) []string {
	if len(bases) == 0 {
		return urls
	}
	var out []string
	for _, u := range urls {
		if isAbsOrProtoRel(probe(u)) {
			out = append(out, u)
			continue
		}
		for _, b := range bases {
			if len(out) >= maxAlts {
				return out
			}
			switch {
			case b == "":
				out = append(out, u)
			case u == "":
				out = append(out, b)
			default:
				out = append(out, strings.TrimRight(b, "/")+"/"+strings.TrimLeft(u, "/"))
			}
		}
	}
	return out
}

func (a *analyzer) jquerySink(name string, args []js.Arg, guess uint8) {
	first := argAt(args, 0)
	if first == nil {
		return
	}
	s := sink{kind: discover.KindAPI, tag: "$." + name, conf: discover.Declared, guess: guess}
	var cfg *js.ObjectExpr
	var urls []string
	if o, ok := ungroup(first).(*js.ObjectExpr); ok {
		cfg = o
	} else if o := a.obj(first); o != nil && objProp(o, "url") != nil {
		cfg = o
	} else {
		urls = a.evalTop(first)
		if name == "ajax" {
			cfg = a.obj(argAt(args, 1))
		}
	}
	methods := one("")
	switch name {
	case "post":
		methods = one("POST")
	case "getScript":
		s.kind = discover.KindScript
	}
	var data js.IExpr
	if name != "ajax" && cfg == nil {
		data = argAt(args, 1)
	}
	if cfg != nil {
		if urls == nil {
			u := objProp(cfg, "url")
			if u == nil {
				return
			}
			urls = a.evalTop(u)
		}
		if name == "ajax" {
			m := objProp(cfg, "type")
			if m == nil {
				m = objProp(cfg, "method")
			}
			methods = a.methods(m)
		}
		s.headers = a.headerNames(objProp(cfg, "headers"))
		data = objProp(cfg, "data")
	}
	keys := a.bodyKeys(data)
	for _, m := range methods {
		s.method = m
		// jQuery sends the data of a GET as the query string.
		s.body, s.query = keys, nil
		if m == "" {
			s.body, s.query = nil, keys
		}
		a.emit(urls, s)
	}
}

// genericSink handles x.get("/path"), this.http.post(url, body) and similar
// calls on receivers that are not known HTTP clients. The first argument
// must look like a URL or path on its own.
func (a *analyzer) genericSink(name, method string, args []js.Arg) {
	s := sink{kind: discover.KindAPI, tag: "call." + name, method: method, conf: discover.Inferred, guess: guessStrict}
	first := args[0].Value
	if o, ok := ungroup(first).(*js.ObjectExpr); ok {
		if name != "request" && name != "fetch" {
			return
		}
		u := objProp(o, "url")
		if u == nil {
			return
		}
		ms := a.methods(objProp(o, "method"))
		s.headers = a.headerNames(objProp(o, "headers"))
		d := objProp(o, "data")
		if d == nil {
			d = objProp(o, "body")
		}
		s.body = a.bodyKeys(d)
		vals := a.evalTop(u)
		for _, m := range ms {
			s.method = m
			a.emit(vals, s)
		}
		return
	}
	vals := a.evalTop(first)
	useful := false
	for _, v := range vals {
		if !isPureHole(v) {
			useful = true
		}
	}
	if !useful {
		return
	}
	optIdx := 1
	if method == "POST" || method == "PUT" || method == "PATCH" {
		s.body = a.bodyKeys(argAt(args, 1))
		optIdx = 2
	}
	if o := a.obj(argAt(args, optIdx)); o != nil {
		s.headers = a.headerNames(objProp(o, "headers"))
		// Angular's HttpClient and similar: http.get(url, {params}).
		s.query = a.queryKeys(objProp(o, "params"))
	}
	if ps := a.interceptorPrefixes(); len(ps) > 0 {
		// The bundle's interceptor puts a base before every request's
		// URL; the paths written at the calls are relative to it.
		vals = combineBase(ps, vals)
	}
	a.emit(vals, s)
}

// interceptorPrefixes returns what the application's request interceptor
// puts before every URL (req.clone({url: `/api${req.url}`}) gives "/api"):
// this script's own, or one found in another script of the application.
func (a *analyzer) interceptorPrefixes() []string {
	if own := a.ownInterceptorPrefixes(); len(own) > 0 {
		return own
	}
	return a.e.requestBase
}

// ownInterceptorPrefixes is interceptorPrefixes for this script alone.
func (a *analyzer) ownInterceptorPrefixes() []string {
	if a.reqPrefix == nil {
		return nil
	}
	var out []string
	for _, v := range a.evalTop(a.reqPrefix) {
		i := strings.LastIndex(v, holeMark+"url"+holeMark)
		if i < 0 || i+len(holeMark)*2+3 != len(v) {
			continue
		}
		if p := v[:i]; p != "" && !strings.Contains(p, holeMark) {
			out = append(out, p)
		}
	}
	return out
}

// endsWithURLOf reports whether e ends with x.url: a template literal whose
// last part is ${x.url}, or a concatenation ending in + x.url.
func endsWithURLOf(e js.IExpr) bool {
	isURL := func(x js.IExpr) bool {
		d, ok := ungroup(x).(*js.DotExpr)
		if !ok {
			return false
		}
		l, ok := asLit(d.Y)
		return ok && string(l.Data) == "url"
	}
	switch n := ungroup(e).(type) {
	case *js.TemplateExpr:
		return n.Tag == nil && len(n.List) > 0 && isURL(n.List[len(n.List)-1].Expr) && string(n.Tail) == "}`"
	case *js.BinaryExpr:
		return n.Op == js.AddToken && isURL(n.Y)
	}
	return false
}

// queryKeys returns the parameter names of a params value: an object
// literal, new URLSearchParams({...}) or "a=1&b=2", or a chain such as
// new HttpParams().set("a", x).append("b", y).
func (a *analyzer) queryKeys(e js.IExpr) []string {
	for i := 0; i < 6 && e != nil; i++ {
		e = ungroup(e)
		switch n := e.(type) {
		case *js.ObjectExpr:
			return objKeys(n)
		case *js.Var:
			init, ok := a.constInit(canon(n))
			if !ok {
				return nil
			}
			e = init
			continue
		case *js.NewExpr:
			if v, ok := n.X.(*js.Var); ok && string(v.Data) == "URLSearchParams" && n.Args != nil && len(n.Args.List) > 0 {
				arg := n.Args.List[0].Value
				if s, ok := a.exact(arg); ok {
					return keysOfQuery(s)
				}
				e = arg
				continue
			}
			return nil
		case *js.CallExpr:
			// x.set("a", ..).append("b", ..): the names, from the last call
			// back to the start of the chain.
			var names []string
			cur := js.IExpr(n)
			for j := 0; j < 32; j++ {
				c, ok := ungroup(cur).(*js.CallExpr)
				if !ok {
					break
				}
				d, ok := ungroup(c.X).(*js.DotExpr)
				if !ok {
					break
				}
				if l, ok := asLit(d.Y); ok && (string(l.Data) == "set" || string(l.Data) == "append") && len(c.Args.List) > 0 {
					if k, ok := a.exact(c.Args.List[0].Value); ok && k != "" {
						names = append([]string{k}, names...)
					}
				}
				cur = d.X
			}
			return names
		}
		return nil
	}
	return nil
}

// keysOfQuery returns the names in "a=1&b=2".
func keysOfQuery(s string) []string {
	var out []string
	for _, kv := range strings.Split(strings.TrimPrefix(s, "?"), "&") {
		if k, _, _ := strings.Cut(kv, "="); k != "" {
			out = append(out, k)
		}
	}
	return out
}

func (a *analyzer) newExpr(n *js.NewExpr) {
	if n.Args == nil || len(n.Args.List) == 0 {
		return
	}
	p := stripGlobals(a.path(n.X))
	if len(p) != 1 {
		return
	}
	args := n.Args.List
	first := argAt(args, 0)
	if first == nil {
		return
	}
	for i := 0; i < 2 && i < len(args); i++ {
		if o := a.obj(argAt(args, i)); o != nil {
			a.optionsURL(p[0], o)
			break
		}
	}
	switch p[0] {
	case "Request":
		a.fetchSink(first, argAt(args, 1), "Request")
	case "WebSocket":
		a.emit(a.evalTop(first), sink{kind: discover.KindWebSocket, tag: "WebSocket", conf: discover.Declared, ws: true})
	case "EventSource":
		a.emit(a.evalTop(first), sink{kind: discover.KindWebSocket, tag: "EventSource", conf: discover.Declared})
	case "Worker", "SharedWorker":
		// Resolved against the document, as the browser does for a worker
		// created from a window.
		a.emit(a.evalTop(first), sink{kind: discover.KindScript, tag: p[0], conf: discover.Declared})
	}
}

var locationOwners = map[string]bool{"document": true, "this": true}

// assign handles location = url, location.href = url, the Next.js manifest
// globals and X.u = function(chunkId){...}.
func (a *analyzer) assign(n *js.BinaryExpr) {
	switch n.X.(type) {
	case *js.Var, *js.DotExpr, *js.IndexExpr:
	default:
		return
	}
	p := stripGlobals(a.path(n.X))
	if len(p) == 0 {
		return
	}
	last := p[len(p)-1]
	switch last {
	case "__BUILD_MANIFEST":
		a.nextBuildManifest(n.Y)
		return
	case "__SSG_MANIFEST":
		a.nextSSGManifest(n.Y)
		return
	}
	switch fn := ungroup(n.Y).(type) {
	case *js.FuncDecl:
		a.doneFn[fn] = true
		a.webpackChunkFn(&fn.Params, &fn.Body, recvVar(n.X))
		return
	case *js.ArrowFunc:
		a.doneFn[fn] = true
		a.webpackChunkFn(&fn.Params, &fn.Body, recvVar(n.X))
		return
	}
	q := p
	if last == "href" && len(q) > 1 {
		q = q[:len(q)-1]
	}
	if q[len(q)-1] != "location" {
		// el.src = ... on a created script, image or frame; a.href = ...
		if (last == "src" || last == "href") && len(p) >= 2 {
			vals := a.evalTop(n.Y)
			kind := discover.KindResource
			if last == "href" {
				kind = discover.KindLink
			}
			for _, v := range vals {
				if strings.HasSuffix(probe(v), ".js") || strings.HasSuffix(probe(v), ".mjs") {
					kind = discover.KindScript
				}
			}
			a.emit(vals, sink{kind: kind, tag: "assign." + last, conf: discover.Declared, guess: guessStrict})
		}
		return
	}
	for _, owner := range q[:len(q)-1] {
		if !locationOwners[owner] && !globalObj[owner] {
			return
		}
	}
	if v, ok := n.X.(*js.Var); ok && canon(v).Decl != js.NoDecl {
		return // a local variable that happens to be called location
	}
	a.emit(a.evalTop(n.Y), sink{kind: discover.KindLink, tag: "location", conf: discover.Declared})
}

// recvVar returns the variable X of an X.prop assignment target.
func recvVar(e js.IExpr) *js.Var {
	if d, ok := e.(*js.DotExpr); ok {
		if v, ok := d.X.(*js.Var); ok && v != nil {
			return canon(v)
		}
	}
	return nil
}

// Route tables.

var routeHintKeys = map[string]bool{
	"component": true, "components": true, "element": true, "Component": true, "children": true,
	"loadChildren": true, "loadComponent": true, "redirectTo": true, "redirect": true, "lazy": true,
	"loader": true, "exact": true, "meta": true, "canActivate": true,
}

// routeArray reports the path properties of the objects in an array: the
// shape of every client-side route table.
func (a *analyzer) routeArray(n *js.ArrayExpr) {
	defer a.guard()
	if a.doneArr[n] {
		return
	}
	a.routes(n, a.e.routePrefix, 0)
}

func (a *analyzer) routes(n *js.ArrayExpr, parent string, depth int) {
	if depth > 12 || len(n.List) > 5000 {
		return
	}
	if depth > 0 {
		a.doneArr[n] = true
	}
	for i := range n.List {
		o, ok := ungroup(n.List[i].Value).(*js.ObjectExpr)
		if !ok {
			continue
		}
		a.route(o, parent, depth)
	}
}

func hasRouteHint(o *js.ObjectExpr) bool {
	for i := range o.List {
		if k, ok := propKey(&o.List[i]); ok && routeHintKeys[k] {
			return true
		}
	}
	return false
}

func (a *analyzer) route(o *js.ObjectExpr, parent string, depth int) {
	if depth > 0 || parent != "" {
		a.doneObj[o] = true
	}
	pe := objProp(o, "path")
	full := parent
	if pe != nil {
		if s, ok := a.exact(pe); ok {
			// A relative path with no parent is only believable in a record
			// that otherwise looks like a route ({path: "email", message}
			// is a validation error, not a route).
			if strings.HasPrefix(s, "/") || depth > 0 || parent != "" || hasRouteHint(o) {
				if rp, ok := routePath(s, parent); ok {
					full = rp
					a.emitRoute(rp)
				}
			}
		}
	}
	if ch := objProp(o, "children"); ch != nil {
		if arr, ok := ungroup(ch).(*js.ArrayExpr); ok {
			a.routes(arr, full, depth+1)
		}
	}
	// loadChildren / lazy: the routes of the module loaded here are mounted
	// under this route's path.
	for _, k := range []string{"loadChildren", "lazy", "loadComponent"} {
		if lc := objProp(o, k); lc != nil && full != "" {
			if spec := a.importIn(lc, 0); spec != "" {
				a.emit([]string{spec}, sink{kind: discover.KindScript, tag: "import", conf: discover.Declared, script: true, module: true, attr: "route-prefix:" + full})
			}
		}
	}
}

// importIn finds the module specifier of an import() call inside a lazy
// loader such as () => import("./x.js").then(m => m.routes).
func (a *analyzer) importIn(e js.IExpr, d int) string {
	if d > 6 || e == nil {
		return ""
	}
	switch n := ungroup(e).(type) {
	case *js.ArrowFunc:
		if len(n.Body.List) == 1 {
			if r, ok := n.Body.List[0].(*js.ReturnStmt); ok {
				return a.importIn(r.Value, d+1)
			}
			if x, ok := n.Body.List[0].(*js.ExprStmt); ok {
				return a.importIn(x.Value, d+1)
			}
		}
	case *js.CallExpr:
		if l, ok := asLit(n.X); ok && l.TokenType == js.ImportToken && len(n.Args.List) > 0 {
			if s, ok := a.exact(n.Args.List[0].Value); ok {
				return s
			}
		}
		return a.importIn(n.X, d+1)
	case *js.DotExpr:
		return a.importIn(n.X, d+1)
	}
	return ""
}

// routeObject catches route records outside arrays, e.g. the compiled JSX
// form jsx(Route, {path: "/x", element: ...}).
func (a *analyzer) routeObject(o *js.ObjectExpr) {
	defer a.guard()
	if a.doneObj[o] || len(o.List) < 2 || len(o.List) > 32 {
		return
	}
	hasPath, hint := false, false
	for i := range o.List {
		k, ok := propKey(&o.List[i])
		if !ok {
			continue
		}
		if k == "path" {
			hasPath = true
		} else if routeHintKeys[k] {
			hint = true
		}
	}
	if hasPath && hint {
		a.route(o, "", 0)
	}
}

// routePath validates a route pattern and joins it to its parent.
func routePath(s, parent string) (string, bool) {
	if len(s) > 512 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case strings.IndexByte("/-._~:*?()[]@", c) >= 0:
		default:
			return "", false
		}
	}
	if s == "" || s == "*" || s == "**" || s == "/*" {
		return "", false
	}
	if strings.HasPrefix(s, "//") {
		return "", false
	}
	if !strings.HasPrefix(s, "/") {
		if !hasLetter(s) {
			return "", false
		}
		s = strings.TrimRight(parent, "/") + "/" + s
	}
	return s, true
}

// emitRoute converts :param, [param] and * segments to placeholders.
func (a *analyzer) emitRoute(p string) {
	segs := strings.Split(p, "/")
	tmpl := false
	for i, sg := range segs {
		name := ""
		switch {
		case strings.HasPrefix(sg, ":"):
			name = strings.TrimRight(sg[1:], "?*+")
			if j := strings.IndexByte(name, '('); j >= 0 {
				name = name[:j]
			}
		case strings.HasPrefix(sg, "[") && strings.HasSuffix(sg, "]"):
			name = strings.Trim(sg, "[].")
		case sg == "*" || sg == "**" || strings.HasPrefix(sg, "(") || strings.HasPrefix(sg, "*"):
			name = "wildcard"
		case strings.ContainsAny(sg, "()*?[]"):
			name = "expr"
		}
		if name != "" || strings.HasPrefix(sg, ":") {
			segs[i] = hole(name)
			tmpl = true
		}
	}
	v := strings.Join(segs, "/")
	base, attr := a.e.page, ""
	if rb := a.e.routeBase; rb != nil {
		// Under a declared base, "/x" means base + "x" to the router; a
		// declared base is also what path-based client routing needs.
		base, v, attr = rb, strings.TrimPrefix(v, "/"), "base-route"
	}
	u, ok := resolve(base, v)
	if !ok {
		return
	}
	a.c.add(cand{Candidate: discover.Candidate{
		URL: u, Kind: discover.KindLink, Tag: "route", Attr: attr, Conf: discover.Inferred, Template: tmpl,
	}})
}

// angularJSRoute handles $routeProvider.when("/path", {template...}) and
// $stateProvider.state("name", {url: "/path"}) of AngularJS.
func (a *analyzer) angularJSRoute(full []string, args []js.Arg) bool {
	name := full[len(full)-1]
	switch name {
	case "when":
		if len(args) < 2 {
			return false
		}
		o := a.obj(argAt(args, 1))
		if o == nil || objProp(o, "template") == nil && objProp(o, "templateUrl") == nil && objProp(o, "controller") == nil && objProp(o, "component") == nil && objProp(o, "redirectTo") == nil {
			return false
		}
		if p, ok := a.exact(argAt(args, 0)); ok && strings.HasPrefix(p, "/") && len(p) > 1 {
			a.emitRoute(p)
			return true
		}
	case "state":
		if len(args) < 2 {
			return false
		}
		if o := a.obj(argAt(args, 1)); o != nil {
			if u := objProp(o, "url"); u != nil {
				if p, ok := a.exact(u); ok && strings.HasPrefix(p, "/") && len(p) > 1 {
					a.emitRoute(p)
					return true
				}
			}
		}
	}
	return false
}

// isName reports whether a property expression is the given name.
func isName(e js.IExpr, name string) bool {
	l, ok := asLit(e)
	return ok && string(l.Data) == name
}

// methodOf returns the method an options object names, or "".
func (a *analyzer) methodOf(o *js.ObjectExpr) string {
	if m := objProp(o, "method"); m != nil {
		if v, ok := a.exact(m); ok {
			if mm, ok := normMethod(v); ok && mm != "GET" {
				return mm
			}
		}
	}
	return ""
}

// trpc follows tRPC clients: a client made with a url (directly or through
// an http link) turns client.ns.proc.query(...) into a request to
// url + "/ns.proc".
func (a *analyzer) trpc(full []string, args []js.Arg) {
	name := full[len(full)-1]
	switch name {
	case "createTRPCClient", "createTRPCProxyClient", "httpLink", "httpBatchLink", "httpBatchStreamLink", "createTRPCReact", "createTRPCNext", "unstable_httpBatchStreamLink":
		if o := a.obj(argAt(args, 0)); o != nil {
			if u := objProp(o, "url"); u != nil {
				for _, v := range a.evalTop(u) {
					if v != "" && len(a.trpcURLs) < 8 {
						a.trpcURLs = append(a.trpcURLs, strings.TrimRight(v, "/"))
					}
				}
			}
		}
		return
	case "query", "mutate", "subscribe", "useQuery", "useMutation", "useSuspenseQuery", "useInfiniteQuery", "fetch", "prefetch":
	default:
		return
	}
	if len(a.trpcURLs) == 0 || len(full) < 4 {
		return
	}
	proc := strings.Join(full[1:len(full)-1], ".")
	var vals []string
	for _, u := range a.trpcURLs {
		vals = append(vals, u+"/"+proc)
	}
	method := ""
	if name == "mutate" || name == "useMutation" {
		method = "POST"
	}
	a.emit(vals, sink{kind: discover.KindAPI, tag: "trpc", conf: discover.Declared, method: method})
}

var writtenRefRe = regexp.MustCompile(`(?i)\b(?:src|href)\s*=\s*["']?([^"'\s>]+)`)

// documentWrite reads the src and href attributes of markup written with
// document.write: the old way of loading a script.
func (a *analyzer) documentWrite(args []js.Arg) {
	for i := range args {
		e := argAt(args, i)
		if e == nil {
			continue
		}
		for _, v := range a.evalTop(e) {
			for _, m := range writtenRefRe.FindAllStringSubmatch(v, 8) {
				a.emit([]string{m[1]}, sink{kind: discover.KindScript, tag: "document.write", conf: discover.Declared, guess: guessAny})
			}
		}
	}
}

// amdConfig records RequireJS's baseUrl and paths.
func (a *analyzer) amdConfig(o *js.ObjectExpr) {
	if o == nil {
		return
	}
	if b := objProp(o, "baseUrl"); b != nil {
		a.amdBase = nil
		for _, v := range a.evalTop(b) {
			if v != "" && !hasHole(v) {
				a.amdBase = append(a.amdBase, strings.TrimSuffix(v, "/")+"/")
			}
		}
	}
	if po := a.obj(objProp(o, "paths")); po != nil {
		if a.amdPaths == nil {
			a.amdPaths = map[string][]string{}
		}
		for _, k := range objKeys(po) {
			if v := objProp(po, k); v != nil {
				a.amdPaths[k] = a.evalTop(v)
			}
		}
	}
}

// amdDeps reports the modules named by require([...]) and define([...]):
// a mapped path or a name under baseUrl gets .js; a relative name in
// define resolves against the defining script.
func (a *analyzer) amdDeps(fn string, args []js.Arg) {
	var list *js.ArrayExpr
	for i := 0; i < len(args) && i < 2; i++ {
		if l, ok := ungroup(args[i].Value).(*js.ArrayExpr); ok {
			list = l
			break
		}
	}
	if list == nil {
		return
	}
	for _, el := range list.List {
		if el.Value == nil {
			continue
		}
		for _, name := range a.evalTop(el.Value) {
			if name == "" || hasHole(name) || name == "require" || name == "exports" || name == "module" || strings.ContainsAny(name, "!?") {
				continue
			}
			add := func(v string) {
				if !strings.HasSuffix(v, ".js") {
					v += ".js"
				}
				a.emit([]string{v}, sink{kind: discover.KindScript, tag: fn, conf: discover.Inferred, script: strings.HasPrefix(v, ".")})
			}
			switch {
			case strings.HasPrefix(name, "./") || strings.HasPrefix(name, "../"):
				add(name)
			case len(a.amdPaths[name]) > 0:
				for _, p := range a.amdPaths[name] {
					if strings.HasPrefix(p, "/") || isAbsOrProtoRel(p) {
						add(p)
					} else {
						for _, b := range a.amdBase {
							add(b + p)
						}
					}
				}
			case strings.HasPrefix(name, "/") || isAbsOrProtoRel(name):
				add(name)
			default:
				for _, b := range a.amdBase {
					add(b + name)
				}
			}
		}
	}
}

// urlOptionKeys name the option that holds where a client object sends its
// requests: new FileUploader({url}), new Dropzone(el, {url}), Uppy's
// XHRUpload {endpoint}, a resumable uploader's {target}.
var urlOptionKeys = []string{"url", "endpoint", "uploadUrl", "uploadURL", "action", "target"}

// uploadKeys say that an options object configures a file upload, which
// is sent with POST.
var uploadKeys = []string{"allowedMimeType", "allowedFileType", "maxFileSize", "maxFilesize", "acceptedFiles", "autoUpload",
	"itemAlias", "paramName", "fieldName", "chunkSize", "maxFiles", "parallelUploads"}

// optionsURL reports the URL an options object passed to a constructor
// names. Only values that look like an endpoint count: "target" and
// "action" are also ordinary words.
func (a *analyzer) optionsURL(class string, o *js.ObjectExpr) {
	for _, k := range urlOptionKeys {
		v := objProp(o, k)
		if v == nil {
			continue
		}
		method := ""
		lc := strings.ToLower(class)
		if strings.Contains(lc, "upload") || strings.Contains(lc, "dropzone") {
			method = "POST"
		}
		for _, uk := range uploadKeys {
			if objProp(o, uk) != nil {
				method = "POST"
			}
		}
		a.emit(a.evalTop(v), sink{kind: discover.KindAPI, tag: "new." + k, method: method, conf: discover.Inferred, guess: guessStrict})
		return
	}
}

// patternMethods are the string methods whose first argument is a piece
// looked for, not a value used.
var patternMethods = map[string]bool{"indexOf": true, "lastIndexOf": true, "includes": true, "startsWith": true,
	"endsWith": true, "split": true, "search": true, "replace": true, "replaceAll": true}
