package jsx

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// Tier B: parse, collect single-assignment bindings, then walk the tree for
// request sinks and bundler artefacts.

const maxWalkDepth = 20000

type binding struct {
	init   js.IExpr
	writes int
}

type analyzer struct {
	trpcURLs []string // tRPC client base URLs seen
	// RequireJS configuration: require.config({baseUrl, paths}).
	amdBase  []string
	amdPaths map[string][]string
	// Static class fields by class, and the functions a call can be
	// followed into: by name, by Class.method / object.method, and the
	// methods of each class for this.method().
	statics      map[*js.Var]map[string]*binding
	funcs        map[*js.Var]*fnDef
	members      map[*js.Var]map[string]*fnDef
	classMethods map[*js.ClassDecl]map[string]*fnDef
	inlining     int // depth of calls being followed
	inlined      int // calls followed in this script
	e            *env
	c            *collector

	binds    map[*js.Var]*binding
	sub      map[*js.Var]js.IExpr // parameter -> argument (IIFE-wrapped manifests)
	visiting map[*js.Var]bool
	viaVar   int
	steps    int
	suppress map[string]struct{}

	xhrHeaders   map[any][]string    // receiver -> setRequestHeader names
	instPaths    map[string]js.IExpr // "this.http" -> X.create({...}) call
	axiosDefault js.IExpr            // axios.defaults.baseURL = ...
	reqPrefix    js.IExpr            // req.clone({url: `/api${req.url}`}): an interceptor's URL rewrite
	pubPaths     map[*js.Var]js.IExpr
	pubList      []js.IExpr
	pubBusy      bool // webpackPublicPath is evaluating; n.p = n.p + "x" refers to itself

	// Class fields: inside a class body, this.name refers to the field of
	// the innermost enclosing class. A field written once (as a field
	// definition or as this.name = ... in a method) is treated as constant.
	classes   []*js.ClassDecl
	fields    map[*js.ClassDecl]map[string]*binding
	fieldBusy map[*binding]bool

	doneFn  map[js.INode]bool
	doneArr map[*js.ArrayExpr]bool // route arrays already handled (children)
	skipArr map[*js.ArrayExpr]bool // arrays consumed by a manifest recogniser
	doneObj map[*js.ObjectExpr]bool

	deadline time.Time
	nodes    int
	stopped  bool
	errs     []string
}

// tierB runs the AST analysis. It returns the set of literals it consumed
// and a non-empty message when the tier did not complete.
func tierB(src []byte, e *env, c *collector, deadline time.Time) (suppress map[string]struct{}, errMsg string) {
	a := &analyzer{
		e: e, c: c,
		binds:        make(map[*js.Var]*binding),
		sub:          make(map[*js.Var]js.IExpr),
		visiting:     make(map[*js.Var]bool),
		suppress:     make(map[string]struct{}),
		xhrHeaders:   make(map[any][]string),
		instPaths:    make(map[string]js.IExpr),
		pubPaths:     make(map[*js.Var]js.IExpr),
		fields:       make(map[*js.ClassDecl]map[string]*binding),
		statics:      make(map[*js.Var]map[string]*binding),
		funcs:        make(map[*js.Var]*fnDef),
		members:      make(map[*js.Var]map[string]*fnDef),
		classMethods: make(map[*js.ClassDecl]map[string]*fnDef),
		fieldBusy:    make(map[*binding]bool),
		doneFn:       make(map[js.INode]bool),
		doneArr:      make(map[*js.ArrayExpr]bool),
		skipArr:      make(map[*js.ArrayExpr]bool),
		doneObj:      make(map[*js.ObjectExpr]bool),
		deadline:     deadline,
	}
	suppress = a.suppress
	defer func() { e.foundRequestBase = a.ownInterceptorPrefixes() }()
	defer func() {
		if r := recover(); r != nil {
			errMsg = "ast analysis: " + firstLine(fmt.Sprint(r))
		}
	}()

	// parse.NewInputBytes writes a NUL one byte past len when there is spare
	// capacity (and otherwise reallocates), so the parser gets a private copy
	// with room for that byte. src itself is never touched.
	buf := make([]byte, len(src), len(src)+1)
	copy(buf, src)
	ast, err := js.Parse(parse.NewInputBytes(buf), js.Options{})
	if err != nil {
		return suppress, "parse: " + firstLine(err.Error())
	}
	if ast == nil {
		return suppress, "parse: no AST"
	}
	if time.Now().After(deadline) {
		return suppress, "ast budget exceeded during parse"
	}
	a.walk(ast, 0, a.collect)
	if !a.stopped {
		a.walk(ast, 0, a.visit)
	}
	switch {
	case a.stopped:
		return suppress, "ast budget exceeded during analysis"
	case len(a.errs) > 0:
		return suppress, "ast analysis: " + a.errs[0]
	}
	return suppress, ""
}

func (a *analyzer) fail(r any) {
	if len(a.errs) < 4 {
		a.errs = append(a.errs, firstLine(fmt.Sprint(r)))
	}
}

// guard is deferred by every recogniser so that a failure in one of them is
// recorded and does not affect the others.
func (a *analyzer) guard() {
	if r := recover(); r != nil {
		a.fail(r)
	}
}

// walk visits n and its descendants in pre-order. It is a hand-written
// replacement for js.Walk that bounds its depth, checks the time budget and
// does not recurse along the left spine of long binary chains.
func (a *analyzer) walk(n js.INode, d int, visit func(js.INode)) {
	if n == nil || a.stopped || d > maxWalkDepth {
		return
	}
	a.nodes++
	if a.nodes&4095 == 0 && time.Now().After(a.deadline) {
		a.stopped = true
		return
	}
	d++
	switch n := n.(type) {
	case *js.AST:
		if n != nil {
			a.walk(&n.BlockStmt, d, visit)
		}
	case *js.BlockStmt:
		if n != nil {
			for _, s := range n.List {
				a.walk(s, d, visit)
			}
		}
	case *js.ExprStmt:
		a.walk(n.Value, d, visit)
	case *js.IfStmt:
		a.walk(n.Cond, d, visit)
		a.walk(n.Body, d, visit)
		a.walk(n.Else, d, visit)
	case *js.DoWhileStmt:
		a.walk(n.Cond, d, visit)
		a.walk(n.Body, d, visit)
	case *js.WhileStmt:
		a.walk(n.Cond, d, visit)
		a.walk(n.Body, d, visit)
	case *js.ForStmt:
		a.walk(n.Init, d, visit)
		a.walk(n.Cond, d, visit)
		a.walk(n.Post, d, visit)
		a.walk(n.Body, d, visit)
	case *js.ForInStmt:
		a.walk(n.Init, d, visit)
		a.walk(n.Value, d, visit)
		a.walk(n.Body, d, visit)
	case *js.ForOfStmt:
		a.walk(n.Init, d, visit)
		a.walk(n.Value, d, visit)
		a.walk(n.Body, d, visit)
	case *js.SwitchStmt:
		a.walk(n.Init, d, visit)
		for i := range n.List {
			a.walk(n.List[i].Cond, d, visit)
			for _, s := range n.List[i].List {
				a.walk(s, d, visit)
			}
		}
	case *js.ReturnStmt:
		a.walk(n.Value, d, visit)
	case *js.ThrowStmt:
		a.walk(n.Value, d, visit)
	case *js.WithStmt:
		a.walk(n.Cond, d, visit)
		a.walk(n.Body, d, visit)
	case *js.LabelledStmt:
		a.walk(n.Value, d, visit)
	case *js.TryStmt:
		a.walk(n.Body, d, visit)
		a.walk(n.Catch, d, visit)
		a.walk(n.Finally, d, visit)
	case *js.ImportStmt:
		visit(n)
	case *js.ExportStmt:
		visit(n)
		a.walk(n.Decl, d, visit)
	case *js.VarDecl:
		if n == nil {
			return
		}
		visit(n)
		for i := range n.List {
			a.walkBinding(n.List[i].Binding, d, visit)
			a.walk(n.List[i].Default, d, visit)
		}
	case *js.FuncDecl:
		if n == nil {
			return
		}
		visit(n)
		a.walkParams(&n.Params, d, visit)
		a.walk(&n.Body, d, visit)
	case *js.MethodDecl:
		if n == nil {
			return
		}
		a.walk(n.Name.Computed, d, visit)
		a.walkParams(&n.Params, d, visit)
		a.walk(&n.Body, d, visit)
	case *js.ArrowFunc:
		if n == nil {
			return
		}
		visit(n)
		a.walkParams(&n.Params, d, visit)
		a.walk(&n.Body, d, visit)
	case *js.ClassDecl:
		if n == nil {
			return
		}
		a.walk(n.Extends, d, visit)
		if a.fields[n] == nil {
			fs := make(map[string]*binding)
			for i := range n.List {
				el := &n.List[i]
				if el.Method != nil && el.Method.Name.Computed == nil && el.Method.Name.Private == nil {
					if a.classMethods[n] == nil {
						a.classMethods[n] = map[string]*fnDef{}
					}
					def := &fnDef{params: &el.Method.Params, body: &el.Method.Body}
					mname := propName(&el.Method.Name.PropertyName)
					a.classMethods[n][mname] = def
					if el.Method.Static && n.Name != nil {
						a.member(canon(n.Name), mname, def)
					}
					continue
				}
				if el.StaticBlock != nil || el.Method != nil || el.Name.Computed != nil || el.Name.Private != nil {
					continue
				}
				if el.Static {
					if n.Name != nil {
						cv := canon(n.Name)
						if a.statics[cv] == nil {
							a.statics[cv] = map[string]*binding{}
						}
						sname := string(el.Name.Literal.Data)
						if el.Name.Literal.TokenType == js.StringToken {
							sname = strLit(el.Name.Literal.Data)
						}
						sb := a.statics[cv][sname]
						if sb == nil {
							sb = &binding{}
							a.statics[cv][sname] = sb
						}
						sb.writes++
						sb.init = el.Init
					}
					continue
				}
				name := string(el.Name.Literal.Data)
				if el.Name.Literal.TokenType == js.StringToken {
					name = strLit(el.Name.Literal.Data)
				}
				if name == "" || len(fs) >= 256 {
					continue
				}
				b := fs[name]
				if b == nil {
					b = &binding{}
					fs[name] = b
				}
				b.writes++
				b.init = el.Init
			}
			a.fields[n] = fs
		}
		a.classes = append(a.classes, n)
		for i := range n.List {
			el := &n.List[i]
			switch {
			case el.StaticBlock != nil:
				a.walk(el.StaticBlock, d, visit)
			case el.Method != nil:
				a.walk(el.Method, d, visit)
			default:
				a.walk(el.Name.Computed, d, visit)
				a.walk(el.Init, d, visit)
			}
		}
		a.classes = a.classes[:len(a.classes)-1]
	case *js.ArrayExpr:
		visit(n)
		for i := range n.List {
			a.walk(n.List[i].Value, d, visit)
		}
	case *js.ObjectExpr:
		visit(n)
		for i := range n.List {
			p := &n.List[i]
			if p.Name != nil {
				a.walk(p.Name.Computed, d, visit)
			}
			a.walk(p.Value, d, visit)
			a.walk(p.Init, d, visit)
		}
	case *js.TemplateExpr:
		a.walk(n.Tag, d, visit)
		for i := range n.List {
			a.walk(n.List[i].Expr, d, visit)
		}
	case *js.GroupExpr:
		a.walk(n.X, d, visit)
	case *js.IndexExpr:
		a.walk(n.X, d, visit)
		a.walk(n.Y, d, visit)
	case *js.DotExpr:
		a.walk(n.X, d, visit)
	case *js.NewExpr:
		visit(n)
		a.walk(n.X, d, visit)
		if n.Args != nil {
			for i := range n.Args.List {
				a.walk(n.Args.List[i].Value, d, visit)
			}
		}
	case *js.CallExpr:
		visit(n)
		a.walk(n.X, d, visit)
		for i := range n.Args.List {
			a.walk(n.Args.List[i].Value, d, visit)
		}
	case *js.UnaryExpr:
		visit(n)
		a.walk(n.X, d, visit)
	case *js.BinaryExpr:
		cur := n
		for cur != nil {
			visit(cur)
			a.walk(cur.Y, d, visit)
			next, ok := cur.X.(*js.BinaryExpr)
			if !ok {
				a.walk(cur.X, d, visit)
				break
			}
			cur = next
		}
	case *js.CondExpr:
		a.walk(n.Cond, d, visit)
		a.walk(n.X, d, visit)
		a.walk(n.Y, d, visit)
	case *js.YieldExpr:
		a.walk(n.X, d, visit)
	case *js.CommaExpr:
		for _, x := range n.List {
			a.walk(x, d, visit)
		}
	}
}

func (a *analyzer) walkParams(p *js.Params, d int, visit func(js.INode)) {
	for i := range p.List {
		a.walkBinding(p.List[i].Binding, d, visit)
		a.walk(p.List[i].Default, d, visit)
	}
	a.walkBinding(p.Rest, d, visit)
}

// walkBinding walks the default values inside a destructuring pattern.
func (a *analyzer) walkBinding(b js.IBinding, d int, visit func(js.INode)) {
	if b == nil || d > maxWalkDepth {
		return
	}
	d++
	switch n := b.(type) {
	case *js.BindingArray:
		if n == nil {
			return
		}
		for i := range n.List {
			a.walkBinding(n.List[i].Binding, d, visit)
			a.walk(n.List[i].Default, d, visit)
		}
		a.walkBinding(n.Rest, d, visit)
	case *js.BindingObject:
		if n == nil {
			return
		}
		for i := range n.List {
			if n.List[i].Key != nil {
				a.walk(n.List[i].Key.Computed, d, visit)
			}
			a.walkBinding(n.List[i].Value.Binding, d, visit)
			a.walk(n.List[i].Value.Default, d, visit)
		}
	}
}

func (a *analyzer) bind(v *js.Var) *binding {
	v = canon(v)
	b := a.binds[v]
	if b == nil {
		b = &binding{}
		a.binds[v] = b
	}
	return b
}

// spoil marks every variable of a destructuring pattern as not constant.
func (a *analyzer) spoil(b js.IBinding, d int) {
	if b == nil || d > 64 {
		return
	}
	switch n := b.(type) {
	case *js.Var:
		if n != nil {
			a.bind(n).writes += 2
		}
	case *js.BindingArray:
		if n == nil {
			return
		}
		for i := range n.List {
			a.spoil(n.List[i].Binding, d+1)
		}
		a.spoil(n.Rest, d+1)
	case *js.BindingObject:
		if n == nil {
			return
		}
		for i := range n.List {
			a.spoil(n.List[i].Value.Binding, d+1)
		}
		if n.Rest != nil {
			a.bind(n.Rest).writes += 2
		}
	}
}

func isAssignOp(op js.TokenType) bool {
	switch op {
	case js.AddEqToken, js.SubEqToken, js.MulEqToken, js.DivEqToken, js.ModEqToken, js.ExpEqToken,
		js.LtLtEqToken, js.GtGtEqToken, js.GtGtGtEqToken, js.BitAndEqToken, js.BitOrEqToken,
		js.BitXorEqToken, js.AndEqToken, js.OrEqToken, js.NullishEqToken:
		return true
	}
	return false
}

// collect is the first pass: it records how often each variable is written
// and with what, plus the facts that later sinks refer back to.
func (a *analyzer) collect(n js.INode) {
	switch n := n.(type) {
	case *js.FuncDecl:
		if n.Name != nil {
			a.funcs[canon(n.Name)] = &fnDef{params: &n.Params, body: &n.Body}
		}
	case *js.VarDecl:
		for i := range n.List {
			el := &n.List[i]
			v, ok := el.Binding.(*js.Var)
			if !ok || v == nil {
				a.spoil(el.Binding, 0)
				continue
			}
			switch f := el.Default.(type) {
			case *js.ArrowFunc:
				a.funcs[canon(v)] = &fnDef{params: &f.Params, body: &f.Body}
			case *js.FuncDecl:
				a.funcs[canon(v)] = &fnDef{params: &f.Params, body: &f.Body}
			case *js.ObjectExpr:
				// const api = { get(p) { ... }, post: (p, b) => ... }
				for j := range f.List {
					p := &f.List[j]
					if m, ok := p.Value.(*js.MethodDecl); ok {
						// A method's name is its own, not the property's.
						a.member(canon(v), propName(&m.Name.PropertyName), &fnDef{params: &m.Params, body: &m.Body})
						continue
					}
					if p.Name == nil || p.Name.Computed != nil {
						continue
					}
					switch m := p.Value.(type) {
					case *js.ArrowFunc:
						a.member(canon(v), propName(p.Name), &fnDef{params: &m.Params, body: &m.Body})
					case *js.FuncDecl:
						a.member(canon(v), propName(p.Name), &fnDef{params: &m.Params, body: &m.Body})
					}
				}
			}
			b := a.bind(v)
			switch {
			case n.InForInOf:
				b.writes += 2
			case el.Default != nil:
				b.writes++
				b.init = el.Default
			}
		}
	case *js.BinaryExpr:
		if n.Op != js.EqToken {
			if isAssignOp(n.Op) {
				if v, ok := n.X.(*js.Var); ok && v != nil {
					a.bind(v).writes += 2
				}
			}
			return
		}
		switch x := n.X.(type) {
		case *js.Var:
			if x != nil {
				b := a.bind(x)
				b.writes++
				b.init = n.Y
			}
		case *js.DotExpr:
			a.collectMemberAssign(x, n.Y)
		case *js.ArrayExpr, *js.ObjectExpr:
			// destructuring assignment: [a, b] = ...
			a.spoilExpr(n.X, 0)
		}
	case *js.UnaryExpr:
		switch n.Op {
		case js.PreIncrToken, js.PreDecrToken, js.PostIncrToken, js.PostDecrToken:
			if v, ok := n.X.(*js.Var); ok && v != nil {
				a.bind(v).writes += 2
			}
		}
	case *js.CallExpr:
		// x.setRequestHeader("Name", ...)
		d, ok := n.X.(*js.DotExpr)
		if !ok || len(n.Args.List) < 1 {
			return
		}
		if l, ok := asLit(d.Y); ok && string(l.Data) == "clone" && a.reqPrefix == nil {
			// An HTTP interceptor that rewrites every request's URL, as
			// Angular applications put their API base in:
			// req.clone({url: `${base}${req.url}`}).
			if o, ok := ungroup(n.Args.List[0].Value).(*js.ObjectExpr); ok {
				if u := objProp(o, "url"); u != nil && endsWithURLOf(u) {
					a.reqPrefix = u
				}
			}
		}
		if l, ok := asLit(d.Y); !ok || string(l.Data) != "setRequestHeader" {
			return
		}
		key := a.recvKey(d.X)
		if key == nil {
			return
		}
		if name, ok := a.exact(n.Args.List[0].Value); ok && name != "" && len(name) <= 128 {
			if len(a.xhrHeaders[key]) < 32 {
				a.xhrHeaders[key] = union(a.xhrHeaders[key], []string{name})
			}
		}
	}
}

// spoilExpr marks the variables in a destructuring assignment target.
func (a *analyzer) spoilExpr(e js.IExpr, d int) {
	if e == nil || d > 64 {
		return
	}
	switch n := e.(type) {
	case *js.Var:
		if n != nil {
			a.bind(n).writes += 2
		}
	case *js.ArrayExpr:
		for i := range n.List {
			a.spoilExpr(n.List[i].Value, d+1)
		}
	case *js.ObjectExpr:
		for i := range n.List {
			a.spoilExpr(n.List[i].Value, d+1)
		}
	case *js.BinaryExpr:
		a.spoilExpr(n.X, d+1)
	}
}

func (a *analyzer) collectMemberAssign(x *js.DotExpr, rhs js.IExpr) {
	yl, ok := asLit(x.Y)
	if !ok {
		return
	}
	name := string(yl.Data)
	if a.isThis(x.X) && len(a.classes) > 0 {
		// this.name = ... inside a class: one more write to that field.
		fs := a.fields[a.classes[len(a.classes)-1]]
		b := fs[name]
		if b == nil && len(fs) < 256 {
			b = &binding{}
			fs[name] = b
		}
		if b != nil {
			b.writes++
			b.init = rhs
		}
	}
	if name == "p" {
		// webpack public path: __webpack_require__.p = "/static/"
		if v, ok := x.X.(*js.Var); ok && v != nil && len(a.pubList) < 64 {
			a.pubPaths[canon(v)] = rhs
			a.pubList = append(a.pubList, rhs)
		}
		return
	}
	p := a.path(x)
	if name == "baseURL" && len(p) >= 3 && p[len(p)-2] == "defaults" && p[len(p)-3] == "axios" {
		a.axiosDefault = rhs
		return
	}
	// this.http = axios.create({...})
	if c, ok := ungroup(rhs).(*js.CallExpr); ok && len(a.instPaths) < 256 {
		if cp := a.path(c.X); len(cp) >= 2 && cp[len(cp)-1] == "create" {
			a.instPaths[strings.Join(p, ".")] = rhs
		}
	}
}

// recvKey identifies a method receiver: the variable itself, or the text of
// a simple member chain such as this.xhr.
func (a *analyzer) recvKey(e js.IExpr) any {
	e = ungroup(e)
	if v, ok := e.(*js.Var); ok && v != nil {
		return canon(v)
	}
	p := a.path(e)
	for _, s := range p {
		if s == "?" || s == "()" || s == "[]" {
			return nil
		}
	}
	if len(p) == 0 {
		return nil
	}
	return strings.Join(p, ".")
}

// visit is the second pass: sinks and bundler artefacts.
func (a *analyzer) visit(n js.INode) {
	defer a.guard()
	switch n := n.(type) {
	case *js.CallExpr:
		a.call(n)
	case *js.NewExpr:
		a.newExpr(n)
	case *js.BinaryExpr:
		if n.Op == js.EqToken {
			a.assign(n)
		}
	case *js.VarDecl:
		// A URL assembled into a variable and used somewhere the analysis
		// cannot follow: var full = domain + path.
		for i := range n.List {
			switch n.List[i].Default.(type) {
			case *js.BinaryExpr, *js.TemplateExpr:
				a.emit(a.evalTop(n.List[i].Default), sink{kind: discover.KindLink, tag: "var", conf: discover.Inferred, guess: guessStrict})
			}
		}
	case *js.ImportStmt:
		a.moduleSpec(n.Module)
	case *js.ExportStmt:
		a.moduleSpec(n.Module)
	case *js.ArrayExpr:
		a.routeArray(n)
		a.viteDeps(n)
	case *js.ObjectExpr:
		a.routeObject(n)
		a.gqlObject(n)
		a.authObject(n)
	case *js.FuncDecl:
		if !a.doneFn[n] {
			a.webpackChunkFn(&n.Params, &n.Body, nil)
		}
	case *js.ArrowFunc:
		if !a.doneFn[n] {
			a.webpackChunkFn(&n.Params, &n.Body, nil)
		}
	}
}

// sink describes how values evaluated at one sink become candidates.
type sink struct {
	kind    discover.Kind
	tag     string
	method  string
	headers []string
	body    []string
	query   []string            // query parameter names given beside the URL
	conf    discover.Confidence // for exact values; templates are always Inferred
	script  bool                // resolve against the script URL, not the page
	ws      bool                // map http(s) results to ws(s)
	module  bool                // module specifier: bare names are packages, skip
	guess   uint8               // the value must look like a URL: guessStrict or guessAny
	attr    string              // carried to the candidate's Attr
}

const (
	guessStrict = 1 // generic sinks: absolute, root-relative, ./ or API-like
	guessAny    = 2 // any string classify accepts
)

// emit turns evaluated values into candidates.
func (a *analyzer) emit(vals []string, s sink) {
	base := a.e.page
	if s.script {
		base = a.e.script
	}
	for i, v := range vals {
		if i >= maxAlts {
			break
		}
		if v == "" || v[0] == '#' || len(v) > maxURLLen {
			continue
		}
		pr := probe(v)
		if strings.ContainsAny(pr, " \t\r\n<>\"`") {
			continue
		}
		if s.module && !(strings.HasPrefix(pr, "./") || strings.HasPrefix(pr, "../") || strings.HasPrefix(pr, "/") || isAbsOrProtoRel(pr)) {
			continue
		}
		tmpl := hasHole(v)
		if tmpl {
			// A template needs some static path or query text: {a}/{b} and
			// https://host/{path}{search} say nothing.
			lit := literalPart(v)
			if rest, ok := cutScheme(lit); ok {
				if j := strings.IndexAny(rest, "/?"); j >= 0 {
					lit = rest[j:]
				} else {
					lit = ""
				}
			}
			if !hasAlnum(lit) {
				continue
			}
			if _, rest, ok := leadingHole(v); ok {
				a.emitLeadingHole(v, rest, s)
				continue
			}
		}
		if s.guess == guessStrict && !looksLikeEndpoint(pr) || s.guess == guessAny && classify(pr) == clsNone {
			continue
		}
		u, ok := resolve(base, v)
		if !ok {
			continue
		}
		if s.ws {
			u = wsScheme(u)
		}
		conf := s.conf
		if tmpl {
			conf = discover.Inferred
		}
		a.c.add(cand{Candidate: discover.Candidate{
			URL: u, Method: s.method, Kind: s.kind, Tag: s.tag, Attr: s.attr, Conf: conf, Template: tmpl,
			HeaderNames: s.headers, BodyKeys: s.body, QueryKeys: s.query,
		}})
	}
}

// emitLeadingHole handles {base}/api/x: the template is reported as written
// (it has no origin to resolve against) and the suffix after the unknown
// base is reported as a root-relative guess.
func (a *analyzer) emitLeadingHole(v, rest string, s sink) {
	lit := literalPart(rest)
	if !strings.HasPrefix(rest, "/") && !strings.HasPrefix(rest, "?") && bareFile(rest) && a.e.script != nil {
		// {publicPath}chunk.js: a base found at run time (from the stack,
		// from document.currentScript) is most often the script's own
		// directory.
		if u, ok := resolve(a.e.script, rest); ok {
			a.c.add(cand{Candidate: discover.Candidate{URL: u, Method: s.method, Kind: s.kind, Tag: s.tag, Conf: discover.Inferred}})
		}
		return
	}
	if !strings.HasPrefix(rest, "/") && !strings.HasPrefix(rest, "?") || !hasLetter(lit) {
		return
	}
	a.c.add(cand{Candidate: discover.Candidate{
		URL: render(v), Method: s.method, Kind: s.kind, Tag: s.tag, Conf: discover.Inferred, Template: true,
		HeaderNames: s.headers, BodyKeys: s.body, QueryKeys: s.query,
	}})
	if !strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "//") || len(rest) < 2 {
		return
	}
	b := a.e.page
	if s.script {
		b = a.e.script
	}
	u, ok := resolve(b, rest)
	if !ok {
		return
	}
	if s.ws {
		u = wsScheme(u)
	}
	a.c.add(cand{Candidate: discover.Candidate{
		URL: u, Method: s.method, Kind: s.kind, Tag: s.tag, Conf: discover.Inferred, Template: hasHole(rest),
		HeaderNames: s.headers, BodyKeys: s.body, QueryKeys: s.query,
	}})
}

func isAbsOrProtoRel(s string) bool {
	if _, ok := cutScheme(s); ok {
		return true
	}
	return strings.HasPrefix(s, "//")
}

// looksLikeEndpoint is the test a generic sink argument must pass.
func looksLikeEndpoint(pr string) bool {
	switch classify(pr) {
	case clsAbs, clsProtoRel, clsRoot, clsAPI:
		return true
	case clsRel:
		return strings.HasPrefix(pr, "./") || strings.HasPrefix(pr, "../") || strings.IndexByte(pr, '/') > 0
	}
	return false
}

func (a *analyzer) moduleSpec(data []byte) {
	if len(data) < 2 {
		return
	}
	a.emit(one(strLit(data)), sink{kind: discover.KindScript, tag: "import", conf: discover.Declared, script: true, module: true})
	a.suppress[strLit(data)] = struct{}{}
}

// isThis reports whether e is the keyword this.
func (a *analyzer) isThis(e js.IExpr) bool {
	l, ok := asLit(ungroup(e))
	return ok && l.TokenType == js.ThisToken
}

// field returns the single initialiser of this.name in the class being
// walked, if that field is written exactly once.
func (a *analyzer) field(name string) *binding {
	if len(a.classes) == 0 {
		return nil
	}
	b := a.fields[a.classes[len(a.classes)-1]][name]
	if b == nil || b.writes != 1 || b.init == nil {
		return nil
	}
	return b
}

// authKeys name an OAuth / OpenID Connect issuer in client configuration
// (MSAL's auth.authority, oidc-client's authority, Auth.js's issuer).
var authKeys = []string{"authority", "issuer", "authorityUrl", "issuerUrl", "issuerUri", "oidcIssuer", "authServerUrl"}

// authObject reports an issuer and the two documents that describe it:
// <issuer>/.well-known/openid-configuration (OpenID Connect Discovery) and
// /.well-known/oauth-authorization-server<issuer path> (RFC 8414).
func (a *analyzer) authObject(o *js.ObjectExpr) {
	for _, k := range authKeys {
		v := objProp(o, k)
		if v == nil {
			continue
		}
		for i, s := range a.evalTop(v) {
			if i >= maxAlts || s == "" || hasHole(s) || !(strings.HasPrefix(s, "/") || isAbsOrProtoRel(s)) {
				continue
			}
			u, ok := resolve(a.e.page, s)
			if !ok {
				continue
			}
			pu, err := url.Parse(u)
			if err != nil || pu.Host == "" {
				continue
			}
			p := strings.TrimSuffix(pu.Path, "/")
			origin := pu.Scheme + "://" + pu.Host
			for _, d := range []string{origin + p, origin + p + "/.well-known/openid-configuration", origin + "/.well-known/oauth-authorization-server" + p} {
				a.c.add(cand{Candidate: discover.Candidate{URL: d, Kind: discover.KindAPI, Tag: "oauth-issuer", Conf: discover.Inferred}})
			}
		}
	}
}

// fnDef is a function a call can be followed into.
type fnDef struct {
	params *js.Params
	body   *js.BlockStmt
}

func (a *analyzer) member(recv *js.Var, name string, def *fnDef) {
	if name == "" {
		return
	}
	if a.members[recv] == nil {
		a.members[recv] = map[string]*fnDef{}
	}
	a.members[recv][name] = def
}

func propName(p *js.PropertyName) string {
	if p == nil || p.Computed != nil {
		return ""
	}
	if p.Literal.TokenType == js.StringToken {
		return strLit(p.Literal.Data)
	}
	return string(p.Literal.Data)
}

// Bounds on following calls into the functions they call.
const (
	maxInlineDepth = 2

	maxInlineBody = 64 << 10 // bytes of source a followed function may span
)

// inlineCall follows a call into the function it calls, when that function
// is defined in the script and the call passes a value that says something
// (a path, a name): its body is analysed again with each parameter standing
// for the argument given, so that request(path) wrapping fetch(BASE + path)
// yields BASE + "/users" at request("/users"). It reports whether it did.
func (a *analyzer) inlineCall(n *js.CallExpr) bool {
	if a.inlining >= maxInlineDepth || a.inlined >= maxInlinedVar || len(n.Args.List) == 0 {
		return false
	}
	var def *fnDef
	switch x := ungroup(n.X).(type) {
	case *js.Var:
		def = a.funcs[canon(x)]
	case *js.DotExpr:
		name := ""
		if l, ok := asLit(x.Y); ok {
			name = string(l.Data)
		}
		if name == "" {
			return false
		}
		if v, ok := ungroup(x.X).(*js.Var); ok {
			def = a.members[canon(v)][name]
		} else if a.isThis(x.X) && len(a.classes) > 0 {
			def = a.classMethods[a.classes[len(a.classes)-1]][name]
		}
	}
	if def == nil || def.params == nil || def.body == nil {
		return false
	}
	// Something worth following: an argument with a literal of letters.
	informative := false
	for i := range n.Args.List {
		if n.Args.List[i].Rest {
			return false
		}
		if o := a.obj(n.Args.List[i].Value); o != nil {
			// An options object: settings that the function reads.
			informative = informative || len(o.List) > 0
			continue
		}
		for _, v := range a.evalTop(n.Args.List[i].Value) {
			if hasLetter(literalPart(v)) {
				informative = true
				break
			}
		}
	}
	if !informative {
		return false
	}
	type saved struct {
		v   *js.Var
		old js.IExpr
		had bool
	}
	var restore []saved
	for i := range def.params.List {
		if i >= len(n.Args.List) {
			break
		}
		pv, ok := def.params.List[i].Binding.(*js.Var)
		if !ok || pv == nil {
			continue
		}
		cv := canon(pv)
		old, had := a.sub[cv]
		restore = append(restore, saved{cv, old, had})
		a.sub[cv] = n.Args.List[i].Value
	}
	if len(restore) == 0 {
		return false
	}
	a.inlined++
	a.inlining++
	a.walk(def.body, 0, a.visit)
	a.inlining--
	for i := len(restore) - 1; i >= 0; i-- {
		if restore[i].had {
			a.sub[restore[i].v] = restore[i].old
		} else {
			delete(a.sub, restore[i].v)
		}
	}
	return true
}

// bareFile reports whether s is a file name with no directory and no hole,
// of a kind a loader fetches.
func bareFile(s string) bool {
	if s == "" || hasHole(s) || strings.ContainsAny(s, "/?#:") {
		return false
	}
	for _, ext := range []string{".js", ".mjs", ".css", ".wasm", ".json"} {
		if strings.HasSuffix(s, ext) && len(s) > len(ext) {
			return true
		}
	}
	return false
}

// maxInlinedVar bounds the calls followed in one script.
var maxInlinedVar = 400
