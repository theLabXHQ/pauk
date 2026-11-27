package jsx

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tdewolff/parse/v2/js"
)

// The partial evaluator. A value is a set of alternative strings (a
// conditional yields two); each string may contain holes (see value.go) for
// the parts that are not statically known. A value is "exact" when it has no
// hole.

const (
	maxAlts      = 8    // alternatives kept per value
	maxEvalDepth = 48   // nesting of eval calls
	maxEvalSteps = 4000 // eval calls per top-level evaluation
	maxOperands  = 512  // operands of one + chain
	maxValueLen  = 2 * maxURLLen
)

var globalObj = map[string]bool{
	"window": true, "self": true, "globalThis": true, "top": true, "parent": true, "frames": true,
}

// passThrough are functions whose result, for URL purposes, is their first
// argument.
var passThrough = map[string]bool{
	"encodeURIComponent": true, "encodeURI": true, "decodeURIComponent": true, "decodeURI": true,
	"String": true, "escape": true,
}

func one(s string) []string { return []string{s} }

// evalTop evaluates e with a fresh step budget.
func (a *analyzer) evalTop(e js.IExpr) []string {
	a.steps = 0
	return a.eval(e, 0)
}

// exact returns the single hole-free value of e, if it has exactly one.
func (a *analyzer) exact(e js.IExpr) (string, bool) {
	if e == nil {
		return "", false
	}
	v := a.evalTop(e)
	if len(v) != 1 || hasHole(v[0]) {
		return "", false
	}
	return v[0], true
}

func asLit(e js.IExpr) (*js.LiteralExpr, bool) {
	switch n := e.(type) {
	case *js.LiteralExpr:
		return n, n != nil
	case js.LiteralExpr:
		return &n, true
	}
	return nil, false
}

// ungroup strips parentheses, and the (0, f) comma idiom bundlers use to
// call a function without a receiver.
func ungroup(e js.IExpr) js.IExpr {
	for i := 0; i < 32; i++ {
		switch n := e.(type) {
		case *js.GroupExpr:
			if n == nil {
				return e
			}
			e = n.X
		case *js.CommaExpr:
			if n == nil || len(n.List) == 0 {
				return e
			}
			e = n.List[len(n.List)-1]
		default:
			return e
		}
	}
	return e
}

func canon(v *js.Var) *js.Var {
	for i := 0; i < 64 && v.Link != nil; i++ {
		v = v.Link
	}
	return v
}

// strLit decodes a string literal token (with its quotes).
func strLit(data []byte) string {
	if len(data) < 2 {
		return ""
	}
	return cleanLit(unquoteJS(data[1 : len(data)-1]))
}

// metaSelRe reads the name of a <meta> element from a selector.
var metaSelRe = regexp.MustCompile(`meta\[\s*(?:name|property)\s*=\s*["']?([\w:.-]{2,60})`)

// metaName returns the name in document.querySelector('meta[name="x"]'),
// or "": the value of such an element is a setting the page carries.
func metaName(e js.IExpr) string {
	c, ok := ungroup(e).(*js.CallExpr)
	if !ok || len(c.Args.List) != 1 {
		return ""
	}
	d, ok := c.X.(*js.DotExpr)
	if !ok {
		return ""
	}
	if l, ok := asLit(d.Y); !ok || (string(l.Data) != "querySelector") {
		return ""
	}
	l, ok := asLit(c.Args.List[0].Value)
	if !ok || l.TokenType != js.StringToken {
		return ""
	}
	if m := metaSelRe.FindStringSubmatch(strLit(l.Data)); m != nil {
		return m[1]
	}
	return ""
}

// nameOf picks the placeholder name for an expression that cannot be
// evaluated.
func nameOf(e js.IExpr) string {
	for i := 0; i < 8; i++ {
		switch n := e.(type) {
		case *js.Var:
			return string(n.Data)
		case *js.DotExpr:
			if l, ok := asLit(n.Y); ok {
				if string(l.Data) == "content" {
					if m := metaName(n.X); m != "" {
						return "meta_" + m
					}
				}
				return string(l.Data)
			}
			return "expr"
		case *js.IndexExpr:
			if l, ok := asLit(n.Y); ok && l.TokenType == js.StringToken {
				return strLit(l.Data)
			}
			if v, ok := n.Y.(*js.Var); ok {
				return string(v.Data)
			}
			e = n.X
		case *js.CallExpr:
			e = n.X
		case *js.GroupExpr:
			e = n.X
		case *js.UnaryExpr:
			e = n.X
		default:
			return "expr"
		}
	}
	return "expr"
}

// path flattens a member chain into its names: window.axios.get becomes
// [window axios get]. Parts that are not simple names become "()" (a call),
// "[]" (a computed index) or "?".
func (a *analyzer) path(e js.IExpr) []string {
	var rev []string
loop:
	for i := 0; i < 10; i++ {
		switch n := e.(type) {
		case *js.Var:
			rev = append(rev, string(n.Data))
			break loop
		case *js.DotExpr:
			if l, ok := asLit(n.Y); ok {
				rev = append(rev, string(l.Data))
			} else {
				rev = append(rev, "?")
			}
			e = n.X
		case *js.IndexExpr:
			if l, ok := asLit(n.Y); ok && l.TokenType == js.StringToken {
				rev = append(rev, strLit(l.Data))
			} else {
				rev = append(rev, "[]")
			}
			e = n.X
		case *js.GroupExpr, *js.CommaExpr:
			u := ungroup(e)
			if u == e {
				rev = append(rev, "?")
				break loop
			}
			e = u
		case *js.CallExpr:
			rev = append(rev, "()")
			e = n.X
		case *js.ImportMetaExpr:
			rev = append(rev, "import.meta")
			break loop
		default:
			if l, ok := asLit(e); ok {
				switch l.TokenType {
				case js.ThisToken:
					rev = append(rev, "this")
				case js.ImportToken:
					rev = append(rev, "import")
				default:
					rev = append(rev, "?")
				}
			} else {
				rev = append(rev, "?")
			}
			break loop
		}
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func stripGlobals(p []string) []string {
	for len(p) > 1 && globalObj[p[0]] {
		p = p[1:]
	}
	return p
}

// constInit returns the initialiser of a variable that is written exactly
// once in the file.
func (a *analyzer) constInit(v *js.Var) (js.IExpr, bool) {
	if s, ok := a.sub[v]; ok {
		return s, true
	}
	switch v.Decl {
	case js.VariableDecl, js.LexicalDecl, js.NoDecl:
	default:
		return nil, false
	}
	b := a.binds[v]
	if b == nil || b.writes != 1 || b.init == nil {
		return nil, false
	}
	return b.init, true
}

func (a *analyzer) eval(e js.IExpr, d int) []string {
	a.steps++
	if e == nil || d > maxEvalDepth || a.steps > maxEvalSteps {
		return one(hole("expr"))
	}
	switch n := e.(type) {
	case *js.LiteralExpr, js.LiteralExpr:
		l, _ := asLit(e)
		switch {
		case l.TokenType == js.StringToken:
			s := strLit(l.Data)
			a.touch(s)
			return one(s)
		case l.TokenType == js.DecimalToken || l.TokenType == js.IntegerToken:
			return one(string(l.Data))
		}
		return one(hole("expr"))
	case *js.TemplateExpr:
		return a.evalTemplate(n, d)
	case *js.GroupExpr:
		return a.eval(n.X, d+1)
	case *js.CommaExpr:
		if len(n.List) == 0 {
			return one(hole("expr"))
		}
		return a.eval(n.List[len(n.List)-1], d+1)
	case *js.CondExpr:
		return capAlts(append(a.eval(n.X, d+1), a.eval(n.Y, d+1)...))
	case *js.BinaryExpr:
		return a.evalBinary(n, d)
	case *js.UnaryExpr:
		if n.Op == js.AwaitToken {
			return a.eval(n.X, d+1)
		}
	case *js.Var:
		return a.evalVar(n, d)
	case *js.DotExpr:
		return a.evalDot(n, d)
	case *js.IndexExpr:
		if l, ok := asLit(n.Y); ok && l.TokenType == js.StringToken {
			if obj := a.object(n.X, d+1); obj != nil {
				if v := objProp(obj, strLit(l.Data)); v != nil {
					return a.evalVia(v, d)
				}
			}
		} else if obj := a.object(n.X, d+1); obj != nil {
			// MAP[key] with a key known only at run time: any of the
			// values (chunk names, routes by view).
			if k, ok := a.exact(n.Y); ok {
				if v := objProp(obj, k); v != nil {
					return a.evalVia(v, d)
				}
			}
			var out []string
			for _, k := range objKeys(obj) {
				if len(out) >= maxAlts {
					break
				}
				if v := objProp(obj, k); v != nil {
					if _, isFn := v.(*js.ArrowFunc); isFn {
						continue
					}
					if _, isFn := v.(*js.FuncDecl); isFn {
						continue
					}
					out = union(out, a.evalVia(v, d))
				}
			}
			if len(out) > 0 {
				return out
			}
		}
	case *js.CallExpr:
		return a.evalCall(n, d)
	case *js.NewExpr:
		if v, ok := n.X.(*js.Var); ok && string(v.Data) == "URL" && n.Args != nil && len(n.Args.List) > 0 {
			return a.evalNewURL(n.Args.List, d)
		}
		if v, ok := n.X.(*js.Var); ok && string(v.Data) == "URLSearchParams" && n.Args != nil && len(n.Args.List) > 0 {
			// new URLSearchParams({q, page}) in a URL: its names, with
			// holes for the values, so that the template shows them.
			if keys := a.queryKeys(n); len(keys) > 0 && len(keys) <= 32 {
				parts := make([]string, len(keys))
				for i, k := range keys {
					parts[i] = k + "=" + hole(k)
				}
				return one(strings.Join(parts, "&"))
			}
		}
	}
	return one(hole(nameOf(e)))
}

// touch records a literal that the AST tier has consumed directly (not
// through a variable), so the string tier does not report it a second time
// as a bare fragment.
func (a *analyzer) touch(s string) {
	if a.viaVar == 0 && len(s) >= 2 && len(a.suppress) < maxCandidates {
		a.suppress[s] = struct{}{}
	}
}

// evalVia evaluates an expression reached through a binding.
func (a *analyzer) evalVia(e js.IExpr, d int) []string {
	a.viaVar++
	r := a.eval(e, d+1)
	a.viaVar--
	return r
}

func (a *analyzer) evalTemplate(n *js.TemplateExpr, d int) []string {
	if n.Tag != nil {
		return one(hole(nameOf(n.Tag)))
	}
	acc := one("")
	holed := len(n.List) > 0
	var key []byte // the string tier's raw form of this literal, see anonHoles
	chunk := func(b []byte, head, tail int) {
		if len(b) < head+tail {
			return
		}
		s := cleanLit(unquoteJS(b[head : len(b)-tail]))
		if s == "" {
			return
		}
		if holed {
			a.touch(s)
			key = append(key, s...)
		}
		acc = cross(acc, one(s))
	}
	for i := range n.List {
		chunk(n.List[i].Value, 1, 2) // `text${  or  }text${
		key = append(key, 0, 0)
		acc = cross(acc, a.eval(n.List[i].Expr, d+1))
	}
	chunk(n.Tail, 1, 1) // `text`  or  }text`
	if holed && len(key) <= maxValueLen {
		a.touch(string(key))
	} else if len(acc) == 1 {
		a.touch(acc[0])
	}
	return acc
}

func (a *analyzer) evalBinary(n *js.BinaryExpr, d int) []string {
	switch n.Op {
	case js.AddToken:
		// + chains are left-nested and can be thousands long; flatten the
		// spine iteratively.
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
		if len(ops) >= maxOperands {
			return one(hole("expr"))
		}
		acc := a.eval(cur, d+1)
		for i := len(ops) - 1; i >= 0; i-- {
			acc = cross(acc, a.eval(ops[i], d+1))
		}
		return acc
	case js.OrToken, js.NullishToken:
		x, y := a.eval(n.X, d+1), a.eval(n.Y, d+1)
		out := make([]string, 0, len(x)+len(y))
		for _, s := range x {
			if !isPureHole(s) {
				out = append(out, s)
			}
		}
		for _, s := range y {
			if !isPureHole(s) {
				out = append(out, s)
			}
		}
		if len(out) == 0 {
			return x
		}
		return capAlts(out)
	case js.AndToken, js.EqToken:
		return a.eval(n.Y, d+1)
	}
	return one(hole("expr"))
}

func (a *analyzer) evalVar(n *js.Var, d int) []string {
	v := canon(n)
	name := string(v.Data)
	if v.Decl == js.NoDecl {
		// Browser globals win over an assignment such as location = "/x",
		// which navigates and does not define a constant.
		switch name {
		case "location":
			if a.e.page != nil {
				return one(a.e.page.String())
			}
			return one(hole(name))
		case "origin":
			if a.e.origin != "" {
				return one(a.e.origin)
			}
		}
	}
	if init, ok := a.constInit(v); ok && !a.visiting[v] {
		a.visiting[v] = true
		r := a.evalVia(init, d)
		delete(a.visiting, v)
		for i := range r {
			// The variable name says more than its initialiser, except
			// when the initialiser names a setting of the page.
			if isPureHole(r[i]) && !strings.HasPrefix(r[i], holeMark+"meta_") {
				r[i] = hole(name)
			}
		}
		return r
	}
	return one(hole(name))
}

func (a *analyzer) evalDot(n *js.DotExpr, d int) []string {
	yl, ok := asLit(n.Y)
	if !ok {
		return one(hole("expr"))
	}
	name := string(yl.Data)
	if _, ok := n.X.(*js.ImportMetaExpr); ok {
		if name == "url" && a.e.script != nil {
			return one(a.e.script.String())
		}
		return one(hole(name))
	}
	if v, ok := a.locationValue(a.path(n)); ok {
		return one(v)
	}
	if name == "href" {
		if ne, ok := ungroup(n.X).(*js.NewExpr); ok {
			return a.eval(ne, d+1)
		}
	}
	if obj := a.object(n.X, d+1); obj != nil {
		if v := objProp(obj, name); v != nil {
			return a.evalVia(v, d)
		}
	}
	if v, ok := n.X.(*js.Var); ok && name == "p" {
		// __webpack_require__.p, the public path, when the bundle sets it:
		// lf = n.p + "static/media/dog-1.png" in the Apollo tutorial's
		// client.
		if s, ok := a.webpackPublicPath(v); ok {
			return one(s)
		}
	}
	if v, ok := n.X.(*js.Var); ok {
		// ClassName.FIELD: a static field.
		if b := a.statics[canon(v)][name]; b != nil && b.writes == 1 && b.init != nil && !a.fieldBusy[b] {
			a.fieldBusy[b] = true
			r := a.evalVia(b.init, d)
			a.fieldBusy[b] = false
			return r
		}
	}
	if a.isThis(n.X) {
		if b := a.field(name); b != nil && !a.fieldBusy[b] {
			a.fieldBusy[b] = true
			r := a.evalVia(b.init, d)
			a.fieldBusy[b] = false
			return r
		}
	}
	if name == "content" {
		if m := metaName(n.X); m != "" {
			return one(hole("meta_" + m))
		}
	}
	return one(hole(name))
}

// locationValue evaluates the location properties that are the same for
// every page of the site.
func (a *analyzer) locationValue(p []string) (string, bool) {
	p = stripGlobals(p)
	if len(p) > 1 && p[0] == "document" {
		if len(p) == 2 && (p[1] == "baseURI" || p[1] == "URL" || p[1] == "documentURI") && a.e.page != nil {
			return a.e.page.String(), true
		}
		p = p[1:]
	}
	pg := a.e.page
	if len(p) == 1 && p[0] == "origin" && a.e.origin != "" {
		return a.e.origin, true
	}
	if len(p) == 0 || p[0] != "location" || pg == nil || pg.Host == "" {
		return "", false
	}
	if len(p) == 1 {
		return pg.String(), true
	}
	if len(p) != 2 {
		return "", false
	}
	switch p[1] {
	case "origin":
		return a.e.origin, true
	case "host":
		return pg.Host, true
	case "hostname":
		return pg.Hostname(), true
	case "protocol":
		return pg.Scheme + ":", true
	case "href":
		return pg.String(), true
	}
	return "", false
}

func (a *analyzer) evalCall(n *js.CallExpr, d int) []string {
	args := n.Args.List
	callee := ungroup(n.X)
	switch c := callee.(type) {
	case *js.Var:
		if passThrough[string(c.Data)] && len(args) == 1 && !args[0].Rest {
			r := a.eval(args[0].Value, d+1)
			switch string(c.Data) {
			case "encodeURIComponent", "encodeURI":
				// Encoded as the browser would, so that a query built
				// from text ("{ viewer { id } }") stays one URL.
				for i := range r {
					r[i] = encodeLiterals(r[i], string(c.Data) == "encodeURI")
				}
			}
			return r
		}
		if string(c.Data) == "atob" && len(args) == 1 && !args[0].Rest {
			// A path written in base64 to keep it out of sight.
			if s, ok := a.exactAt(args[0].Value, d+1); ok {
				if b, err := base64.StdEncoding.DecodeString(s); err == nil && utf8.Valid(b) && len(b) <= maxURLLen {
					return one(cleanLit(string(b)))
				}
			}
		}
		if string(c.Data) == "String" && len(args) == 1 && !args[0].Rest {
			return a.eval(args[0].Value, d+1)
		}
	case *js.DotExpr:
		yl, ok := asLit(c.Y)
		if !ok {
			break
		}
		switch string(yl.Data) {
		case "concat":
			acc := a.eval(c.X, d+1)
			for _, arg := range args {
				if arg.Rest {
					return one(hole("expr"))
				}
				acc = cross(acc, a.eval(arg.Value, d+1))
			}
			return acc
		case "join":
			if arr := a.array(c.X, d+1); arr != nil && len(arr.List) <= 64 {
				sep := ","
				if len(args) > 0 {
					s, ok := a.exactAt(args[0].Value, d+1)
					if !ok {
						break
					}
					sep = s
				}
				acc := one("")
				for i, el := range arr.List {
					if el.Spread || el.Value == nil {
						return one(hole("expr"))
					}
					if i > 0 {
						acc = cross(acc, one(sep))
					}
					acc = cross(acc, a.eval(el.Value, d+1))
				}
				return acc
			}
		case "toString", "trim", "valueOf":
			if len(args) == 0 {
				return a.eval(c.X, d+1)
			}
		case "replace", "replaceAll":
			// A route pattern filled in: "/items/:id".replace(":id", ID).
			if len(args) == 2 && !args[0].Rest && !args[1].Rest {
				pat, ok := a.exactAt(args[0].Value, d+1)
				if !ok || pat == "" {
					break
				}
				with := a.eval(args[1].Value, d+1)
				var out []string
				for _, base := range a.eval(c.X, d+1) {
					for _, w := range with {
						if string(yl.Data) == "replace" {
							out = append(out, strings.Replace(base, pat, w, 1))
						} else {
							out = append(out, strings.ReplaceAll(base, pat, w))
						}
						if len(out) >= maxAlts {
							return out
						}
					}
				}
				return out
			}
		}
	}
	return one(hole(nameOf(callee)))
}

func (a *analyzer) exactAt(e js.IExpr, d int) (string, bool) {
	v := a.eval(e, d)
	if len(v) != 1 || hasHole(v[0]) {
		return "", false
	}
	return v[0], true
}

// evalNewURL evaluates new URL(path) and new URL(path, base).
func (a *analyzer) evalNewURL(args []js.Arg, d int) []string {
	if args[0].Rest {
		return one(hole("expr"))
	}
	paths := a.eval(args[0].Value, d+1)
	if len(args) < 2 || args[1].Rest {
		return paths
	}
	bases := a.eval(args[1].Value, d+1)
	var out []string
	for _, p := range paths {
		for _, b := range bases {
			out = append(out, joinURL(a.e.page, b, p))
		}
	}
	return capAlts(out)
}

// joinURL approximates new URL(ref, base) on partially known strings.
func joinURL(page *url.URL, base, ref string) string {
	pr := probe(ref)
	if _, ok := cutScheme(pr); ok || strings.HasPrefix(pr, "//") {
		return ref
	}
	if h, _, ok := leadingHole(base); ok {
		// Unknown origin: {base}/x for a root-relative ref, else append.
		if strings.HasPrefix(ref, "/") {
			return h + ref
		}
		if strings.HasSuffix(base, "/") || isPureHole(base) && ref == "" {
			return base + ref
		}
		if isPureHole(base) {
			return base + "/" + ref
		}
		if i := strings.LastIndexByte(base, '/'); i >= 0 {
			return base[:i+1] + ref
		}
		return base + "/" + ref
	}
	// The base is known up to holes inside it: resolve it against the page
	// first (new URL(x, "/api/") is an error in a browser, but the intent is
	// clear), then resolve ref against the result.
	absBase, ok := resolveRaw(page, base)
	if !ok {
		return hole("base") + ref
	}
	if out, ok := resolveRaw(absBase, ref); ok {
		return out.raw
	}
	return hole("base") + ref
}

// rawURL is a resolved URL whose holes are still in the internal encoding.
type rawURL struct {
	u     *url.URL
	names []string
	raw   string
}

// resolveRaw is resolve without the final rendering, so that the result can
// be used as a base or concatenated further.
func resolveRaw(base any, v string) (*rawURL, bool) {
	var bu *url.URL
	var names []string
	switch b := base.(type) {
	case *url.URL:
		bu = b
	case *rawURL:
		if b != nil {
			bu, names = b.u, b.names
		}
	}
	if len(v) > maxURLLen {
		return nil, false
	}
	names = names[:len(names):len(names)]
	if len(names) > 80 {
		return nil, false
	}
	ref := v
	if hasHole(v) {
		var sb strings.Builder
		splitHoles(v, func(l string) { sb.WriteString(l) }, func(h string) {
			sb.WriteString(phToken(len(names)))
			names = append(names, h)
		})
		ref = sb.String()
	}
	u, err := url.Parse(ref)
	if err != nil {
		return nil, false
	}
	if !u.IsAbs() {
		if bu == nil {
			return nil, false
		}
		u = bu.ResolveReference(u)
	}
	if u.Host == "" {
		return nil, false
	}
	u.Fragment, u.RawFragment = "", ""
	s := u.String()
	for i := len(names) - 1; i >= 0; i-- {
		s = strings.ReplaceAll(s, phToken(i), holeMark+names[i]+holeMark)
	}
	return &rawURL{u: u, names: names, raw: s}, true
}

func phToken(i int) string {
	const digits = "0123456789"
	if i < 10 {
		return phPrefix + digits[i:i+1] + "z"
	}
	return phPrefix + digits[i/10%10:i/10%10+1] + digits[i%10:i%10+1] + "z"
}

// object resolves e to an object literal: the literal itself, a variable
// initialised once with one, or a member of such an object.
func (a *analyzer) object(e js.IExpr, d int) *js.ObjectExpr {
	a.steps++
	if e == nil || d > maxEvalDepth || a.steps > maxEvalSteps {
		return nil
	}
	switch n := ungroup(e).(type) {
	case *js.ObjectExpr:
		return n
	case *js.Var:
		v := canon(n)
		if init, ok := a.constInit(v); ok && !a.visiting[v] {
			a.visiting[v] = true
			o := a.object(init, d+1)
			delete(a.visiting, v)
			return o
		}
	case *js.DotExpr:
		if l, ok := asLit(n.Y); ok {
			if o := a.object(n.X, d+1); o != nil {
				return a.object(objProp(o, string(l.Data)), d+1)
			}
		}
	case *js.IndexExpr:
		if l, ok := asLit(n.Y); ok && l.TokenType == js.StringToken {
			if o := a.object(n.X, d+1); o != nil {
				return a.object(objProp(o, strLit(l.Data)), d+1)
			}
		}
	case *js.CallExpr:
		// Object.freeze({...})
		if p := a.path(n.X); len(p) == 2 && p[0] == "Object" && (p[1] == "freeze" || p[1] == "seal") && len(n.Args.List) == 1 {
			return a.object(n.Args.List[0].Value, d+1)
		}
	}
	return nil
}

// array resolves e to an array literal, directly or through a constant.
func (a *analyzer) array(e js.IExpr, d int) *js.ArrayExpr {
	a.steps++
	if e == nil || d > maxEvalDepth || a.steps > maxEvalSteps {
		return nil
	}
	switch n := ungroup(e).(type) {
	case *js.ArrayExpr:
		return n
	case *js.Var:
		v := canon(n)
		if init, ok := a.constInit(v); ok && !a.visiting[v] {
			a.visiting[v] = true
			r := a.array(init, d+1)
			delete(a.visiting, v)
			return r
		}
	case *js.DotExpr:
		if l, ok := asLit(n.Y); ok {
			if o := a.object(n.X, d+1); o != nil {
				return a.array(objProp(o, string(l.Data)), d+1)
			}
		}
	}
	return nil
}

// propKey returns the static name of an object-literal property.
func propKey(p *js.Property) (string, bool) {
	if p.Spread {
		return "", false
	}
	if p.Name == nil {
		if v, ok := p.Value.(*js.Var); ok && v != nil {
			return string(v.Data), true // shorthand {a}
		}
		return "", false
	}
	if p.Name.IsComputed() {
		if l, ok := asLit(p.Name.Computed); ok && l.TokenType == js.StringToken {
			return strLit(l.Data), true
		}
		return "", false
	}
	l := p.Name.Literal
	if l.TokenType == js.StringToken {
		return strLit(l.Data), true
	}
	if len(l.Data) == 0 {
		return "", false
	}
	return string(l.Data), true
}

// objProp returns the value of the last property called name, or nil.
func objProp(o *js.ObjectExpr, name string) js.IExpr {
	if o == nil {
		return nil
	}
	for i := len(o.List) - 1; i >= 0; i-- {
		p := &o.List[i]
		if k, ok := propKey(p); ok && k == name {
			if _, isMethod := p.Value.(*js.MethodDecl); isMethod {
				return nil
			}
			return p.Value
		}
	}
	return nil
}

// objKeys returns the static property names of o in source order.
func objKeys(o *js.ObjectExpr) []string {
	if o == nil {
		return nil
	}
	var keys []string
	for i := range o.List {
		if len(keys) >= 64 {
			break
		}
		if k, ok := propKey(&o.List[i]); ok && k != "" && len(k) <= 128 {
			keys = union(keys, []string{k})
		}
	}
	return keys
}

// cross concatenates every alternative of x with every alternative of y.
func cross(x, y []string) []string {
	if len(x) == 1 && len(y) == 1 {
		s := x[0] + y[0]
		if len(s) > maxValueLen {
			s = hole("expr")
		}
		x[0] = s
		return x
	}
	out := make([]string, 0, min(len(x)*len(y), maxAlts))
	for _, p := range x {
		for _, q := range y {
			if len(out) == maxAlts {
				return out
			}
			s := p + q
			if len(s) > maxValueLen {
				s = hole("expr")
			}
			out = append(out, s)
		}
	}
	return out
}

func capAlts(v []string) []string {
	if len(v) > maxAlts {
		return v[:maxAlts]
	}
	return v
}

// encodeLiterals percent-encodes the literal parts of v as encodeURIComponent
// (or, with uri, encodeURI) does; placeholders stay as they are.
func encodeLiterals(v string, uri bool) string {
	var b strings.Builder
	splitHoles(v, func(lit string) {
		for i := 0; i < len(lit); i++ {
			c := lit[i]
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("-_.!~*'()", c) >= 0:
				b.WriteByte(c)
			case uri && strings.IndexByte(";,/?:@&=+$#", c) >= 0:
				b.WriteByte(c)
			default:
				fmt.Fprintf(&b, "%%%02X", c)
			}
		}
	}, func(name string) { b.WriteString(hole(name)) })
	return b.String()
}

// webpackPublicPath returns the public path the bundle assigns to v.p, or
// the one it assigns when it assigns exactly one, if that is a path or a URL.
func (a *analyzer) webpackPublicPath(v *js.Var) (string, bool) {
	if a.pubBusy {
		return "", false
	}
	a.pubBusy = true
	defer func() { a.pubBusy = false }()
	rhs, ok := a.pubPaths[canon(v)]
	if !ok {
		if len(a.pubList) != 1 {
			return "", false
		}
		rhs = a.pubList[0]
	}
	s, ok := a.exact(rhs)
	if !ok || !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return "", false
	}
	return s, true
}
