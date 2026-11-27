package jsx

import (
	"net/url"
	"strings"

	"github.com/tdewolff/parse/v2/js"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// Bundler recognisers. Each one defers a.guard, so a failure is recorded and
// the others still run.

const maxChunks = 20000

// unknownBase marks a chunk name whose public path is not statically known.
const unknownBase = "\x01"

// webpackChunkFn recognises webpack's chunk-filename function by shape, in
// any of its forms (X.u = function(e){...}, arrow, webpack 4's
// jsonpScriptSrc, mini-css-extract's X.miniCssF):
//
//	function(e){ return X.p + "" + ({1:"a"}[e]||e) + "." + {1:"hash"}[e] + ".js" }
//
// The function takes one parameter and returns a concatenation that indexes
// at least one object literal with it. The chunk ids are the keys of those
// literals; evaluating the body for each id yields every chunk URL.
func (a *analyzer) webpackChunkFn(params *js.Params, body *js.BlockStmt, recv *js.Var) {
	defer a.guard()
	if len(params.List) != 1 || params.Rest != nil || len(body.List) != 1 {
		return
	}
	pv, ok := params.List[0].Binding.(*js.Var)
	if !ok || pv == nil {
		return
	}
	ret, ok := body.List[0].(*js.ReturnStmt)
	if !ok || ret.Value == nil {
		return
	}
	w := &chunkFn{a: a, param: canon(pv), recv: recv, ids: map[string]struct{}{}}
	w.scan(ret.Value, 0)
	if !w.hasMap || len(w.order) == 0 {
		return
	}
	for _, id := range w.order {
		a.steps = 0
		w.usedPub = false
		name, ok := w.eval(ret.Value, id, 0)
		if !ok || name == "" || len(name) > maxURLLen {
			continue
		}
		if !w.usedPub {
			// webpack 5: the function returns the bare file name and the
			// runtime prepends X.p elsewhere.
			name = w.publicPath(recv) + name
		}
		var u string
		if strings.HasPrefix(name, unknownBase) {
			// Automatic public path: webpack derives it from the script's
			// own URL, so the script's directory is the best guess.
			u, ok = resolveBare(a.e.script, strings.ReplaceAll(name, unknownBase, ""))
		} else if strings.Contains(name, unknownBase) {
			continue
		} else {
			u, ok = resolve(a.e.page, name)
		}
		if !ok {
			continue
		}
		kind := discover.KindScript
		if strings.HasSuffix(strings.ToLower(name), ".css") {
			kind = discover.KindResource
		}
		a.c.add(cand{Candidate: discover.Candidate{URL: u, Kind: kind, Tag: "webpack-chunk", Conf: discover.Inferred}})
	}
}

type chunkFn struct {
	a       *analyzer
	param   *js.Var
	recv    *js.Var
	ids     map[string]struct{}
	order   []string
	hasMap  bool
	pub     string
	pubSet  bool
	usedPub bool // the expression being evaluated referenced X.p itself
}

func (w *chunkFn) isParam(e js.IExpr) bool {
	v, ok := ungroup(e).(*js.Var)
	return ok && v != nil && canon(v) == w.param
}

func (w *chunkFn) addID(id string) {
	if _, dup := w.ids[id]; dup || len(w.order) >= maxChunks || id == "" || len(id) > 128 {
		return
	}
	w.ids[id] = struct{}{}
	w.order = append(w.order, id)
}

// chunkMap returns the object literal of a {…}[param] lookup.
func (w *chunkFn) chunkMap(e js.IExpr) *js.ObjectExpr {
	ix, ok := ungroup(e).(*js.IndexExpr)
	if !ok || !w.isParam(ix.Y) {
		return nil
	}
	o, _ := ungroup(ix.X).(*js.ObjectExpr)
	return o
}

// scan collects the chunk ids: map keys and the constants the parameter is
// compared with.
func (w *chunkFn) scan(e js.IExpr, d int) {
	if e == nil || d > 64 {
		return
	}
	e = ungroup(e)
	if o := w.chunkMap(e); o != nil {
		w.hasMap = true
		for i := range o.List {
			if k, ok := propKey(&o.List[i]); ok {
				w.addID(k)
			}
		}
		return
	}
	switch n := e.(type) {
	case *js.BinaryExpr:
		if id, ok := w.cmpID(n); ok {
			w.addID(id)
			return
		}
		// left-nested + chain
		var cur js.IExpr = n
		for i := 0; i < maxOperands; i++ {
			b, ok := cur.(*js.BinaryExpr)
			if !ok {
				break
			}
			w.scan(b.Y, d+1)
			cur = b.X
		}
		w.scan(cur, d+1)
	case *js.CondExpr:
		w.scan(n.Cond, d+1)
		w.scan(n.X, d+1)
		w.scan(n.Y, d+1)
	}
}

// cmpID matches 123 === e and e === "name".
func (w *chunkFn) cmpID(n *js.BinaryExpr) (string, bool) {
	if n.Op != js.EqEqEqToken && n.Op != js.EqEqToken {
		return "", false
	}
	x, y := ungroup(n.X), ungroup(n.Y)
	if w.isParam(x) {
		x, y = y, x
	} else if !w.isParam(y) {
		return "", false
	}
	l, ok := asLit(x)
	if !ok {
		return "", false
	}
	if l.TokenType == js.StringToken {
		return strLit(l.Data), true
	}
	if js.IsNumeric(l.TokenType) {
		return string(l.Data), true
	}
	return "", false
}

// eval computes the function's result for one chunk id.
func (w *chunkFn) eval(e js.IExpr, id string, d int) (string, bool) {
	if e == nil || d > 64 {
		return "", false
	}
	e = ungroup(e)
	if w.isParam(e) {
		return id, true
	}
	if ix, ok := e.(*js.IndexExpr); ok && w.isParam(ix.Y) {
		o := w.chunkMap(e)
		if o == nil {
			return "", false
		}
		v := objProp(o, id)
		if v == nil {
			return "", false
		}
		l, ok := asLit(ungroup(v))
		if !ok {
			return "", false
		}
		if l.TokenType == js.StringToken {
			return strLit(l.Data), true
		}
		if js.IsNumeric(l.TokenType) {
			return string(l.Data), true
		}
		return "", false
	}
	switch n := e.(type) {
	case *js.CondExpr:
		if b, ok := ungroup(n.Cond).(*js.BinaryExpr); ok {
			if cid, ok := w.cmpID(b); ok {
				if cid == id {
					return w.eval(n.X, id, d+1)
				}
				return w.eval(n.Y, id, d+1)
			}
		}
		return "", false
	case *js.BinaryExpr:
		switch n.Op {
		case js.AddToken:
			var ops []js.IExpr
			var cur js.IExpr = n
			for len(ops) < maxOperands {
				b, ok := cur.(*js.BinaryExpr)
				if !ok || b.Op != js.AddToken {
					break
				}
				ops = append(ops, b.Y)
				cur = b.X
			}
			out, ok := w.eval(cur, id, d+1)
			if !ok {
				return "", false
			}
			for i := len(ops) - 1; i >= 0; i-- {
				s, ok := w.eval(ops[i], id, d+1)
				if !ok {
					return "", false
				}
				out += s
				if len(out) > maxURLLen {
					return "", false
				}
			}
			return out, true
		case js.OrToken, js.NullishToken:
			if s, ok := w.eval(n.X, id, d+1); ok && s != "" {
				return s, true
			}
			return w.eval(n.Y, id, d+1)
		}
		return "", false
	case *js.DotExpr:
		if l, ok := asLit(n.Y); ok && string(l.Data) == "p" {
			v, _ := n.X.(*js.Var)
			if v != nil {
				v = canon(v)
			}
			w.usedPub = true
			return w.publicPath(v), true
		}
	}
	if s, ok := w.a.exactAt(e, d+1); ok {
		return s, true
	}
	return "", false
}

// publicPath returns the value assigned to v.p, or unknownBase.
func (w *chunkFn) publicPath(v *js.Var) string {
	if w.pubSet {
		return w.pub
	}
	w.pubSet, w.pub = true, unknownBase
	a := w.a
	if v != nil {
		if rhs, ok := a.pubPaths[v]; ok {
			if s, ok := a.exact(rhs); ok {
				w.pub = s
			}
			return w.pub
		}
	}
	// A different alias of the require function: accept the public path only
	// when the file assigns exactly one.
	if len(a.pubList) == 1 {
		if s, ok := a.exact(a.pubList[0]); ok {
			w.pub = s
		}
	}
	return w.pub
}

// Next.js.

// nextBase returns the URL of the /_next/ directory: taken from the script
// URL when the manifest was loaded from one (which honours assetPrefix),
// else the page origin.
func (a *analyzer) nextBase() *url.URL {
	if s := a.e.script; s != nil {
		if i := strings.Index(s.Path, "/_next/"); i >= 0 {
			b := *s
			b.Path, b.RawPath, b.RawQuery = s.Path[:i+len("/_next/")], "", ""
			return &b
		}
	}
	if a.e.page == nil {
		return nil
	}
	b := *a.e.page
	b.Path, b.RawPath, b.RawQuery = "/_next/", "", ""
	return &b
}

// unwrapIIFE handles function(a,b){return {...}}("x","y"): it binds the
// parameters to the arguments and returns the returned expression. The
// caller must clear a.sub afterwards.
func (a *analyzer) unwrapIIFE(e js.IExpr) js.IExpr {
	e = ungroup(e)
	c, ok := e.(*js.CallExpr)
	if !ok {
		return e
	}
	var params *js.Params
	var body *js.BlockStmt
	switch fn := ungroup(c.X).(type) {
	case *js.FuncDecl:
		params, body = &fn.Params, &fn.Body
	case *js.ArrowFunc:
		params, body = &fn.Params, &fn.Body
	default:
		return e
	}
	for i := range params.List {
		v, ok := params.List[i].Binding.(*js.Var)
		if !ok || v == nil || i >= len(c.Args.List) || c.Args.List[i].Rest {
			continue
		}
		a.sub[canon(v)] = c.Args.List[i].Value
	}
	for _, st := range body.List {
		if r, ok := st.(*js.ReturnStmt); ok && r.Value != nil {
			return ungroup(r.Value)
		}
	}
	return e
}

// nextBuildManifest reads self.__BUILD_MANIFEST = {...}: route keys become
// page paths, the listed files become chunk URLs under /_next/.
func (a *analyzer) nextBuildManifest(rhs js.IExpr) {
	defer a.guard()
	defer clear(a.sub)
	o := a.obj(a.unwrapIIFE(rhs))
	if o == nil {
		return
	}
	base := a.nextBase()
	for i := range o.List {
		if i > 20000 {
			break
		}
		p := &o.List[i]
		key, ok := propKey(p)
		if !ok {
			continue
		}
		switch {
		case key == "sortedPages":
			a.eachString(p.Value, func(s string) { a.nextRoute(s) })
		case key == "__rewrites":
			if ro := a.obj(p.Value); ro != nil {
				for j := range ro.List {
					if arr := a.arr(ro.List[j].Value); arr != nil {
						for k := range arr.List {
							if so := a.obj(arr.List[k].Value); so != nil {
								if s, ok := a.exact(objProp(so, "source")); ok {
									a.nextRoute(s)
								}
							}
						}
					}
				}
			}
		case strings.HasPrefix(key, "/"):
			a.nextRoute(key)
			a.eachString(p.Value, func(s string) { a.nextChunk(base, s) })
		}
	}
}

// nextSSGManifest reads self.__SSG_MANIFEST = new Set(["/a", "/b"]).
func (a *analyzer) nextSSGManifest(rhs js.IExpr) {
	defer a.guard()
	if ne, ok := ungroup(rhs).(*js.NewExpr); ok && ne.Args != nil && len(ne.Args.List) == 1 {
		a.eachString(ne.Args.List[0].Value, func(s string) { a.nextRoute(s) })
	}
}

func (a *analyzer) arr(e js.IExpr) *js.ArrayExpr {
	if e == nil {
		return nil
	}
	a.steps = 0
	return a.array(e, 0)
}

// eachString calls f for every statically known string element of an array.
func (a *analyzer) eachString(e js.IExpr, f func(string)) {
	arr := a.arr(e)
	if arr == nil {
		return
	}
	a.doneArr[arr], a.skipArr[arr] = true, true // not a route table, not a Vite dependency list
	for i := range arr.List {
		if i > 20000 {
			return
		}
		if el := arr.List[i]; el.Value != nil && !el.Spread {
			if s, ok := a.exact(el.Value); ok {
				f(s)
			}
		}
	}
}

func (a *analyzer) nextRoute(route string) {
	a.suppress[route] = struct{}{}
	if !strings.HasPrefix(route, "/") || len(route) > 512 || strings.ContainsAny(route, " \t\r\n<>\"`{}") {
		return
	}
	switch route {
	case "/_app", "/_error", "/_document":
		return
	}
	segs := strings.Split(route, "/")
	tmpl := false
	for i, sg := range segs {
		if strings.HasPrefix(sg, "[") && strings.HasSuffix(sg, "]") {
			segs[i] = hole(strings.Trim(sg, "[]."))
			tmpl = true
		} else if strings.HasPrefix(sg, ":") {
			name := sg[1:]
			if j := strings.IndexAny(name, "(*?+"); j >= 0 {
				name = name[:j]
			}
			segs[i] = hole(name)
			tmpl = true
		}
	}
	u, ok := resolve(a.e.page, strings.Join(segs, "/"))
	if !ok {
		return
	}
	a.c.add(cand{Candidate: discover.Candidate{
		URL: u, Kind: discover.KindLink, Tag: "next-route", Conf: discover.Inferred, Template: tmpl,
	}})
	// Each page of the pages router also has a data endpoint under the
	// build id, which the manifest's own URL carries.
	if id := a.nextBuildID(); id != "" {
		p := strings.Join(segs, "/")
		if p == "/" {
			p = "/index"
		}
		if base := a.nextBase(); base != nil {
			if du, ok := resolve(base, "data/"+id+p+".json"); ok {
				a.c.add(cand{Candidate: discover.Candidate{
					URL: du, Kind: discover.KindAPI, Tag: "next-data", Conf: discover.Inferred, Template: tmpl,
				}})
			}
		}
	}
}

// nextBuildID returns the build id from a manifest URL such as
// /_next/static/<id>/_buildManifest.js.
func (a *analyzer) nextBuildID() string {
	s := a.e.script
	if s == nil {
		return ""
	}
	const mark = "/_next/static/"
	i := strings.Index(s.Path, mark)
	if i < 0 {
		return ""
	}
	rest := s.Path[i+len(mark):]
	j := strings.IndexByte(rest, '/')
	if j <= 0 || !strings.HasSuffix(rest[j:], "Manifest.js") {
		return ""
	}
	return rest[:j]
}

func (a *analyzer) nextChunk(base *url.URL, file string) {
	a.suppress[file] = struct{}{}
	kind, ok := chunkKind(file)
	if !ok || base == nil || strings.HasPrefix(file, "/") || strings.Contains(file, "://") {
		return
	}
	u, ok := resolve(base, file)
	if !ok {
		return
	}
	a.c.add(cand{Candidate: discover.Candidate{URL: u, Kind: kind, Tag: "next-chunk", Conf: discover.Inferred}})
}

// chunkKind accepts the file types bundlers list as chunks.
func chunkKind(file string) (discover.Kind, bool) {
	if len(file) < 4 || len(file) > 512 || strings.ContainsAny(file, " \t\r\n<>\"'`{}\\") {
		return "", false
	}
	path := file
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	switch l := strings.ToLower(path); {
	case strings.HasSuffix(l, ".js"), strings.HasSuffix(l, ".mjs"):
		return discover.KindScript, true
	case strings.HasSuffix(l, ".css"):
		return discover.KindResource, true
	}
	return "", false
}

// Vite / Rollup.

// viteDeps recognises the dependency array of __vite__mapDeps: an array made
// only of relative .js/.css file names such as "assets/index-B1x.js". Vite
// resolves these against its base, which is the parent of the directory the
// chunks live in.
func (a *analyzer) viteDeps(n *js.ArrayExpr) {
	defer a.guard()
	if len(n.List) == 0 || len(n.List) > maxChunks || a.skipArr[n] {
		return
	}
	// Check the shape without allocating: every element is a string literal.
	for i := range n.List {
		l, ok := asLit(n.List[i].Value)
		if !ok || l.TokenType != js.StringToken || n.List[i].Spread {
			return
		}
	}
	files := make([]string, 0, len(n.List))
	for i := range n.List {
		l, _ := asLit(n.List[i].Value)
		f := strLit(l.Data)
		if _, ok := chunkKind(f); !ok || strings.HasPrefix(f, "/") || strings.Contains(f, "://") {
			return
		}
		// Exactly dir/file: Vite writes every chunk flat into its assets
		// directory. Deeper paths are module ids, not chunk names.
		if rel := strings.TrimPrefix(f, "./"); strings.IndexByte(rel, '/') <= 0 || strings.Count(rel, "/") != 1 {
			return
		}
		files = append(files, f)
	}
	for _, f := range files {
		a.suppress[f] = struct{}{}
		kind, _ := chunkKind(f)
		var u string
		var ok bool
		if strings.HasPrefix(f, ".") {
			u, ok = resolve(a.e.script, f)
		} else if u, ok = a.resolveFromRoot(f); !ok {
			continue
		}
		if !ok {
			continue
		}
		a.c.add(cand{Candidate: discover.Candidate{URL: u, Kind: kind, Tag: "vite-dep", Conf: discover.Inferred}})
	}
}

// resolveFromRoot resolves "assets/x.js" against the build root: the parent
// of the script's own "assets" directory when the script lives in one, else
// the root of the script's origin.
func (a *analyzer) resolveFromRoot(f string) (string, bool) {
	s := a.e.script
	if s == nil {
		return "", false
	}
	if i := strings.IndexByte(f, '/'); i > 0 {
		if j := strings.Index(s.Path, "/"+f[:i]+"/"); j >= 0 {
			return resolveBare(s, f)
		}
	}
	b := *s
	b.Path, b.RawPath, b.RawQuery = "/", "", ""
	return resolve(&b, f)
}
