// Package htmlx extracts URLs, forms and inline scripts from HTML with the
// streaming golang.org/x/net/html tokenizer. No tree is built, so nesting
// depth is irrelevant and memory is bounded by the largest single token.
//
// Base URL handling: references are collected in cleaned but unresolved form
// and resolved after the pass, against the first top-level <base href> if
// there is one, otherwise against the document URL. References that precede
// the <base> element are therefore resolved against it too, as in a browser.
// A <base> inside <noscript>, a comment or a template is ignored.
//
// Statistics (TextBytes, ScriptBytes, Anchors, EmptyMount) describe the
// top-level document only; markup recovered from <noscript>, comments,
// templates and srcdoc contributes candidates and forms but not statistics.
package htmlx

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// Options bounds the work done for one document.
type Options struct {
	MaxTokens int // 0 = default 2,000,000; stop and set Partial when exceeded
	MaxBuf    int // tokenizer max buffer; 0 = default 8 MiB
}

const (
	defaultMaxTokens = 2_000_000
	defaultMaxBuf    = 8 << 20
	maxDepth         = 3       // nested re-tokenization (noscript, comments, templates, srcdoc)
	maxRefs          = 500_000 // references kept per document
	maxNameLen       = 64      // reported tag / attribute names are cut to this
)

const (
	srcHTML    = "html"
	srcComment = "comment"
	srcJSON    = "json"
)

type attr struct{ key, val []byte }

// pending is a reference waiting for the final base URL.
type pending struct {
	ref        string
	tag, attr  string
	method     string
	source     string
	kind       discover.Kind
	conf       discover.Confidence
	againstDoc bool // resolve against the document URL, not <base>
	joinBase   bool // free-text path: also try it appended to the <base> path
}

type pform struct {
	f         discover.Form
	action    string
	hasAction bool
	id        string
}

type lateField struct {
	formID string
	f      discover.Field
}

type extractor struct {
	condComment bool // inside an IE conditional comment
	res         *discover.Result
	doc         *url.URL

	baseHref string
	baseSeen bool
	inert    bool // inside a <template>
	source   string

	refs  []pending
	forms []pform
	late  []lateField    // controls with a form= attribute naming a form not seen yet
	byID  map[string]int // form id -> index of the first form with that id

	cur               int // index of the open form, -1 if none
	selForm, selField int // field receiving the current <select> value
	selState          uint8
	optCapture        bool // next text token is the value of an <option>
	taForm, taField   int  // field receiving the current <textarea> text
	btnForm           int  // form whose <button> is open: its text is a label
	attrs             []attr
	tokens, maxTokens int
	maxBuf            int
	stopped           bool
}

const (
	selNone  uint8 = iota
	selOpen        // no option seen yet
	selFirst       // value taken from the first option
	selDone        // value taken from a selected option
)

// Extract reads an HTML document (already decoded to UTF-8) from r, resolves
// every reference against base (honouring the first <base href>), and returns
// what it found. It never returns a nil Result; err is set only for a reader
// error, and whatever was found before the error is still returned.
func Extract(r io.Reader, base *url.URL, opt Options) (*discover.Result, error) {
	res := &discover.Result{}
	if r == nil {
		return res, nil
	}
	if base == nil {
		base = &url.URL{}
	}
	e := &extractor{
		res: res, doc: base, source: srcHTML, cur: -1,
		selForm: -1, selField: -1, taForm: -1, taField: -1, btnForm: -1,
		maxTokens: opt.MaxTokens, maxBuf: opt.MaxBuf,
	}
	if e.maxTokens <= 0 {
		e.maxTokens = defaultMaxTokens
	}
	if e.maxBuf <= 0 {
		e.maxBuf = defaultMaxBuf
	}
	err := e.run(r, 0)
	e.finish()
	return res, err
}

// foreignText are the elements whose content the tokenizer takes as text but
// which hold markup when they appear in SVG or MathML.
var foreignText = map[string]bool{"title": true, "style": true, "script": true, "textarea": true, "iframe": true,
	"xmp": true, "plaintext": true, "noembed": true, "noframes": true, "noscript": true}

// budget counts one unit of work and reports whether extraction may go on.
func (e *extractor) budget() bool {
	e.tokens++
	if e.tokens > e.maxTokens {
		e.stopped = true
		e.res.Partial = true
		return false
	}
	return true
}

func (e *extractor) run(r io.Reader, depth int) error {
	z := html.NewTokenizer(r)
	z.SetMaxBuf(e.maxBuf)
	raw := rawNone
	mountTag := "" // name of a just-opened, so far empty, mount element
	// Inside <svg> and <math> a browser parses the content of <title>,
	// <style>, <script> and the like as markup, not as text; an HTML island
	// (<foreignObject>) inside them is parsed the HTML way again.
	foreign, island, tmpl := 0, 0, 0
	for !e.stopped {
		tt := z.Next()
		if tt == html.ErrorToken {
			err := z.Err()
			if err == nil || errors.Is(err, io.EOF) {
				return nil
			}
			e.res.Partial = true
			if errors.Is(err, html.ErrBufferExceeded) {
				return nil
			}
			return err
		}
		if !e.budget() {
			return nil
		}
		switch tt {
		case html.TextToken:
			if raw != rawNone {
				e.rawText(z.Text(), raw, depth)
				raw = rawNone
				break
			}
			n := len(bytes.TrimSpace(z.Raw()))
			if n == 0 {
				break
			}
			mountTag = ""
			if depth == 0 {
				e.res.TextBytes += n
			}
			e.visibleText(z.Raw())
			if e.optCapture {
				e.optCapture = false
				e.setField(e.selForm, e.selField, string(bytes.TrimSpace(z.Text())))
			}
			if e.btnForm >= 0 {
				e.addLabel(e.btnForm, string(bytes.TrimSpace(z.Text())))
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			e.optCapture = false
			name, hasAttr := z.TagName()
			var mount bool
			inForeign := foreign > 0 && island == 0
			if tt == html.StartTagToken {
				switch string(name) {
				case "svg", "math":
					foreign++
				case "foreignobject", "annotation-xml":
					if foreign > 0 {
						island++
					}
				case "template":
					tmpl++
				}
			}
			e.inert = tmpl > 0
			raw, mount = e.startTag(z, name, hasAttr, depth)
			if inForeign && foreignText[string(name)] {
				z.NextIsNotRawText()
				raw = rawNone
			}
			mountTag = ""
			if mount && tt == html.StartTagToken && raw == rawNone {
				mountTag = string(name)
			}
		case html.EndTagToken:
			e.optCapture = false
			raw = rawNone
			name, _ := z.TagName()
			if mountTag != "" {
				if depth == 0 && string(name) == mountTag {
					e.res.EmptyMount = true
				}
				mountTag = ""
			}
			switch string(name) {
			case "button":
				e.btnForm = -1
			case "form":
				e.cur = -1
			case "select":
				e.selState = selNone
			case "svg", "math":
				if foreign > 0 {
					foreign--
					island = 0
				}
			case "foreignobject", "annotation-xml":
				if island > 0 {
					island--
				}
			case "template":
				if tmpl > 0 {
					tmpl--
				}
			}
		case html.CommentToken:
			raw = rawNone
			e.comment(z.Text(), depth)
		case html.DoctypeToken:
			raw = rawNone
			e.doctype(z.Text())
		default:
			raw = rawNone
		}
	}
	return nil
}

// nested re-tokenizes markup found inside raw text, a comment or srcdoc.
// Form state of the enclosing run is preserved.
func (e *extractor) nested(b []byte, depth int) {
	if depth >= maxDepth || e.stopped || bytes.IndexByte(b, '<') < 0 {
		return
	}
	cur, sf, sx, ss, oc := e.cur, e.selForm, e.selField, e.selState, e.optCapture
	// The caller may be in the middle of a tag's attributes (markup inside
	// a data: URL or srcdoc): the nested run must not reuse that list.
	attrs, inert := e.attrs, e.inert
	e.attrs = nil
	e.cur, e.selState, e.optCapture = -1, selNone, false
	_ = e.run(bytes.NewReader(b), depth+1) // a bytes.Reader does not fail
	e.cur, e.selForm, e.selField, e.selState, e.optCapture = cur, sf, sx, ss, oc
	e.attrs, e.inert = attrs, inert
}

func (e *extractor) get(name string) []byte {
	for i := range e.attrs {
		if string(e.attrs[i].key) == name {
			return e.attrs[i].val
		}
	}
	return nil
}

func (e *extractor) has(name string) bool {
	for i := range e.attrs {
		if string(e.attrs[i].key) == name {
			return true
		}
	}
	return false
}

func cutName(b []byte) string {
	if len(b) > maxNameLen {
		b = b[:maxNameLen]
	}
	return string(b)
}

// startTag handles one start or self-closing tag. It returns how the text
// that follows must be treated and whether the element is a framework mount
// point.
func (e *extractor) startTag(z *html.Tokenizer, name []byte, hasAttr bool, depth int) (rawKind, bool) {
	ti := tags[string(name)]
	if ti == nil && hasAttr && !mayMatter(z.Raw()) {
		// Tokenizer.TagAttr copies every key and value; skip it for the
		// common <div class="..."> case where no rule can apply.
		return rawNone, string(name) == "app-root"
	}
	e.attrs = e.attrs[:0]
	for hasAttr {
		k, v, more := z.TagAttr()
		e.attrs = append(e.attrs, attr{k, v})
		hasAttr = more
	}
	mount := string(name) == "app-root"
	if ti == nil && len(e.attrs) == 0 {
		return rawNone, mount
	}
	var (
		id         tagID
		raw        rawKind
		tag        string
		linkKind   discover.Kind
		inputImage bool
		srcdoc     []byte
	)
	if ti != nil {
		id, raw, tag = ti.id, ti.raw, ti.name
	}
	switch id {
	case tA:
		if depth == 0 && e.has("href") {
			e.res.Anchors++
		}
	case tBase:
		e.baseTag(depth)
	case tLink:
		linkKind = linkRelKind(e.get("rel"), e.get("as"))
	case tMeta:
		e.meta()
		return rawNone, false
	case tScript:
		raw = classifyScript(e.get("type"), e.get("id"), len(trimC0(e.get("src"))) > 0)
		if dm := trimC0(e.get("data-main")); len(dm) > 0 && len(dm) < 512 {
			// RequireJS loads its entry module from data-main, adding .js.
			v := append([]byte(nil), dm...)
			if !bytes.HasSuffix(v, []byte(".js")) {
				v = append(v, ".js"...)
			}
			e.addRef(v, "script", "data-main", discover.KindScript, "", discover.Declared)
		}
	case tForm:
		e.openForm()
	case tInput:
		inputImage = bytes.EqualFold(trimC0(e.get("type")), []byte("image"))
		e.field(id, tag)
	case tButton, tSelect, tTextarea:
		e.field(id, tag)
	case tOption:
		e.option()
	case tIframe:
		srcdoc = e.get("srcdoc")
	}

	for i := range e.attrs {
		k, v := e.attrs[i].key, e.attrs[i].val
		switch string(k) {
		case "id":
			mount = mount || isMountID(v)
		case "ng-app", "data-ng-app":
			mount = true
		}
		if len(v) == 0 {
			continue
		}
		if ti != nil {
			if r, ok := ti.attrs[string(k)]; ok {
				switch {
				case id == tLink && r.name == "href":
					e.addRef(v, tag, "href", linkKind, "", discover.Declared)
				case r.mode == modeSpecial:
				case id == tInput && r.name == "src" && !inputImage:
				default:
					e.apply(r, v, tag)
				}
				continue
			}
		}
		if r, ok := globalAttrs[string(k)]; ok {
			if !r.guard || r.mode == modeSrcset || plausibleRef(v) {
				if tag == "" {
					tag = cutName(name)
				}
				e.apply(r, v, tag)
			}
			continue
		}
		if isEventHandler(k, v) || isDirective(k, v) {
			e.addInline(v, false)
			continue
		}
		if jsonish(v) {
			// Component properties written as JSON in an attribute
			// (data-props, Astro islands, Vue and Livewire props): the
			// strings in it are read like those of a script.
			e.addInline(append(append([]byte("("), v...), ')'), false)
			continue
		}
		if string(k) == "style" {
			if tag == "" {
				tag = cutName(name)
			}
			e.cssURLs(v, tag, "style")
			continue
		}
		if heuristicAttr(k) && urlLike(v) {
			if tag == "" {
				tag = cutName(name)
			}
			e.addRef(v, tag, cutName(k), discover.KindLink, "", discover.Inferred)
		}
	}
	// Last, because a nested run reuses e.attrs.
	if len(srcdoc) > 0 {
		e.nested(srcdoc, depth)
	}
	return raw, mount
}

// mayMatter is a cheap pre-screen over the raw bytes of a start tag that has
// no entry in the tag table. It reports false only when no attribute rule
// could possibly fire: every URL-ish value contains one of / . ? \ (or an
// entity, &), CSS url() needs "(", and the attributes matched by name start
// with "on", "id", or contain "hx-" / "ng-". False positives only cost time.
func mayMatter(raw []byte) bool {
	n := len(raw)
	for i := 0; i < n; i++ {
		c := raw[i]
		switch c {
		case '.', '?', '\\', '(', '&':
			return true
		case '/':
			if i != n-2 { // not the solidus of "/>"
				return true
			}
		}
		if i+2 >= n {
			continue
		}
		a, b := raw[i+1]|0x20, raw[i+2]|0x20
		switch {
		case c <= 0x20 && (a == 'o' && b == 'n' || a == 'i' && b == 'd'):
			return true
		case raw[i+2] == '-' && (c|0x20 == 'h' && a == 'x' || c|0x20 == 'n' && a == 'g'):
			return true
		case c <= 0x20 && (a == '@' || a == 'x' && raw[i+2] == '-' || a == 'v' && raw[i+2] == '-'):
			return true
		}
	}
	return false
}

func isMountID(v []byte) bool {
	switch string(v) {
	case "root", "app", "__next", "__nuxt", "svelte":
		return true
	}
	return false
}

// isDirective reports whether attribute k holds code for a front-end
// framework: Alpine (x-init, x-on:click, @click), Vue (v-on:, @), htmx
// (hx-on:), Angular (ng-click, (click)), Livewire (wire:). Only values that
// look like code count.
func isDirective(k, v []byte) bool {
	if len(k) < 2 || !bytes.ContainsAny(v, "(") {
		return false
	}
	switch {
	case k[0] == '@', k[0] == '(':
	case bytes.HasPrefix(k, []byte("x-")) && !bytes.HasPrefix(k, []byte("x-text")) && !bytes.HasPrefix(k, []byte("x-show")):
	case bytes.HasPrefix(k, []byte("v-on")), bytes.HasPrefix(k, []byte("hx-on")), bytes.HasPrefix(k, []byte("ng-")), bytes.HasPrefix(k, []byte("wire:")):
	default:
		return false
	}
	return true
}

// jsonish reports whether an attribute value is a JSON object or array that
// holds a path or URL.
func jsonish(v []byte) bool {
	t := bytes.TrimSpace(v)
	if len(t) < 7 || len(t) > 64<<10 {
		return false
	}
	if !(t[0] == '{' && t[len(t)-1] == '}' || t[0] == '[' && t[len(t)-1] == ']') {
		return false
	}
	return bytes.Contains(t, []byte(`"/`)) || bytes.Contains(t, []byte(`"http`))
}

// isEventHandler reports whether attribute k is an inline event handler
// holding code (onclick="go()"), as opposed to a custom attribute that
// merely starts with "on".
func isEventHandler(k, v []byte) bool {
	if len(k) < 5 || k[0] != 'o' || k[1] != 'n' {
		return false
	}
	for _, c := range k[2:] {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return bytes.ContainsAny(v, "(=;. ")
}

func heuristicAttr(k []byte) bool {
	if _, skip := noHeuristic[string(k)]; skip {
		return false
	}
	if len(k) > 2 && k[0] == 'o' && k[1] == 'n' {
		return false
	}
	return !bytes.HasPrefix(k, []byte("aria-")) && !bytes.HasPrefix(k, []byte("xmlns"))
}

func (e *extractor) apply(r attrRule, v []byte, tag string) {
	switch r.mode {
	case modeURL:
		e.addRef(v, tag, r.name, r.kind, r.method, discover.Declared)
	case modeSrcset:
		for i := 0; ; {
			c, next, ok := nextSrcset(v, i)
			if !ok {
				return
			}
			e.addRef(c, tag, r.name, r.kind, r.method, discover.Declared)
			i = next
		}
	case modeSpaceList, modeCommaList:
		for len(v) > 0 {
			i := 0
			for i < len(v) && !(isSpace(v[i]) || r.mode == modeCommaList && v[i] == ',') {
				i++
			}
			if i > 0 {
				e.addRef(v[:i], tag, r.name, r.kind, r.method, discover.Declared)
			}
			if i < len(v) {
				i++
			}
			v = v[i:]
		}
	}
}

// addRef records one reference for resolution at the end of the pass.
// javascript: URLs are routed to InlineScripts.
func (e *extractor) addRef(v []byte, tag, attr string, kind discover.Kind, method string, conf discover.Confidence) {
	if len(v) > 16 && hasPrefixFold(trimC0(v), "data:") {
		e.dataURI(trimC0(v))
		return
	}
	ref, class := cleanRef(v)
	switch class {
	case refJS:
		e.addInline([]byte(ref), false)
		return
	case refSkip:
		if attr == "href" && len(e.res.HashRoutes) < 500 {
			if t := trimC0(v); len(t) > 2 && t[0] == '#' && (t[1] == '/' || t[1] == '!' && t[2] == '/') {
				e.res.HashRoutes = append(e.res.HashRoutes, string(t))
			}
		}
		return
	}
	if e.source == srcComment && !e.condComment && conf == discover.Declared {
		// Commented-out markup is often dead: a link in it is a guess, to be
		// checked like one (and stopped on a host where such guesses miss).
		conf = discover.Inferred
	}
	e.push(pending{ref: ref, tag: tag, attr: attr, method: method, source: e.source, kind: kind, conf: conf})
}

func (e *extractor) push(p pending) {
	if len(e.refs) >= maxRefs {
		e.res.Partial = true
		return
	}
	e.refs = append(e.refs, p)
}

// addInline appends a copy of JavaScript source to InlineScripts.
func (e *extractor) addInline(b []byte, count bool) {
	if len(bytes.TrimSpace(b)) == 0 {
		return
	}
	e.res.InlineScripts = append(e.res.InlineScripts, bytes.Clone(b))
	if count {
		e.res.ScriptBytes += len(b)
	}
}

func (e *extractor) baseTag(depth int) {
	if !e.has("href") {
		return
	}
	// The first <base> with an href is the document's, even when the href
	// is unusable; later ones never are.
	first := depth == 0 && !e.baseSeen && !e.inert
	if first {
		e.baseSeen = true
	}
	ref, class := cleanRef(e.get("href"))
	if class != refOK {
		return
	}
	if !first {
		// Not the document base (a second one, or one in inert content),
		// but still a location the page names.
		e.push(pending{ref: ref, tag: "base", attr: "href", source: e.source,
			kind: discover.KindLink, conf: discover.Declared, againstDoc: true})
		return
	}
	e.baseSeen = true
	e.baseHref = ref
	e.push(pending{ref: ref, tag: "base", attr: "href", source: e.source,
		kind: discover.KindLink, conf: discover.Declared, againstDoc: true})
}

// linkRelKind maps <link rel> to the Kind of its href.
func linkRelKind(rel, as []byte) discover.Kind {
	kind := discover.KindLink
	for len(rel) > 0 {
		i := 0
		for i < len(rel) && !isSpace(rel[i]) {
			i++
		}
		var buf [32]byte
		tok := lowerInto(buf[:0], rel[:i])
		switch string(tok) {
		case "manifest", "sitemap":
			return discover.KindMeta
		case "modulepreload":
			return discover.KindScript
		case "preload":
			if bytes.EqualFold(trimC0(as), []byte("script")) {
				return discover.KindScript
			}
			kind = discover.KindResource
		case "stylesheet", "icon", "apple-touch-icon", "apple-touch-icon-precomposed",
			"mask-icon", "apple-touch-startup-image":
			kind = discover.KindResource
		}
		for i < len(rel) && isSpace(rel[i]) {
			i++
		}
		rel = rel[i:]
	}
	return kind
}

// lowerInto appends the ASCII lower-cased src to dst, up to cap(dst) bytes.
func lowerInto(dst, src []byte) []byte {
	for _, c := range src {
		if len(dst) == cap(dst) {
			break
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}

func (e *extractor) meta() {
	content := e.get("content")
	if len(content) == 0 {
		return
	}
	equiv := trimC0(e.get("http-equiv"))
	if bytes.EqualFold(equiv, []byte("refresh")) {
		if u, ok := parseRefresh(content); ok {
			e.addRef(u, "meta", "refresh", discover.KindLink, "", discover.Declared)
		}
		return
	}
	if hasPrefixFold(equiv, "content-security-policy") {
		e.csp(content)
		return
	}
	if bytes.EqualFold(equiv, []byte("link")) {
		// A Link header written into the page: <url>; rel=...
		for rest := content; ; {
			i := bytes.IndexByte(rest, '<')
			if i < 0 {
				break
			}
			j := bytes.IndexByte(rest[i:], '>')
			if j < 0 {
				break
			}
			e.addRef(rest[i+1:i+j], "meta", "http-equiv-link", discover.KindLink, "", discover.Declared)
			rest = rest[i+j:]
		}
		return
	}
	if bytes.IndexByte(content, '<') >= 0 {
		// Markup inside a content attribute is shown by reader views and
		// link previews.
		e.nested(content, 1)
	}
	for _, key := range [...]string{"property", "name", "itemprop"} {
		v := trimC0(e.get(key))
		if len(v) == 0 {
			continue
		}
		var buf [48]byte
		if kind, ok := metaURLProps[string(lowerInto(buf[:0], v))]; ok {
			if plausibleRef(content) {
				e.addRef(content, "meta", "content", kind, "", discover.Declared)
			}
			return
		}
	}
	if c := trimC0(content); hasPrefixFold(c, "http") && urlLike(c) {
		e.addRef(c, "meta", "content", discover.KindLink, "", discover.Inferred)
	}
}

func formMethod(v []byte) string {
	v = trimC0(v)
	switch {
	case bytes.EqualFold(v, []byte("post")):
		return "POST"
	case bytes.EqualFold(v, []byte("dialog")):
		return "DIALOG"
	}
	return "GET"
}

func formEnctype(v []byte) string {
	v = trimC0(v)
	switch {
	case bytes.EqualFold(v, []byte("multipart/form-data")):
		return "multipart/form-data"
	case bytes.EqualFold(v, []byte("text/plain")):
		return "text/plain"
	}
	return "application/x-www-form-urlencoded"
}

func candMethod(m string) string {
	if m == "GET" {
		return ""
	}
	return m
}

func (e *extractor) openForm() {
	pf := pform{id: string(e.get("id"))}
	pf.f.Method = formMethod(e.get("method"))
	pf.f.Enctype = formEnctype(e.get("enctype"))
	ref, class := cleanRef(e.get("action"))
	switch class {
	case refJS:
		e.addInline([]byte(ref), false)
	case refOK:
		pf.action, pf.hasAction = ref, true
	}
	e.forms = append(e.forms, pf)
	e.cur = len(e.forms) - 1
	if pf.id != "" {
		if e.byID == nil {
			e.byID = make(map[string]int)
		}
		if _, dup := e.byID[pf.id]; !dup {
			e.byID[pf.id] = e.cur
		}
	}
	e.selState = selNone
	e.push(pending{ref: pf.action, againstDoc: !pf.hasAction, tag: "form", attr: "action",
		method: candMethod(pf.f.Method), source: e.source, kind: discover.KindForm, conf: discover.Declared})
}

// addField attaches a control to its form and returns where it went, or
// (-1, -1) when it has no form (yet).
func (e *extractor) addField(formID []byte, f discover.Field) (int, int) {
	fi := e.cur
	if len(formID) > 0 {
		var ok bool
		if fi, ok = e.byID[string(formID)]; !ok {
			e.late = append(e.late, lateField{string(formID), f})
			return -1, -1
		}
	}
	if fi < 0 {
		return -1, -1
	}
	e.forms[fi].f.Fields = append(e.forms[fi].f.Fields, f)
	return fi, len(e.forms[fi].f.Fields) - 1
}

func (e *extractor) setField(fi, idx int, v string) {
	if fi >= 0 && fi < len(e.forms) && idx >= 0 && idx < len(e.forms[fi].f.Fields) {
		e.forms[fi].f.Fields[idx].Value = v
	}
}

func controlType(v []byte, def string) string {
	v = trimC0(v)
	if len(v) == 0 {
		return def
	}
	var buf [24]byte
	l := lowerInto(buf[:0], v)
	if s, ok := inputTypes[string(l)]; ok {
		return s
	}
	return string(l)
}

// labelForm is the form a submit control belongs to (its form= attribute
// or the open form), or -1.
func (e *extractor) labelForm() int {
	if id := e.get("form"); len(id) > 0 {
		if fi, ok := e.byID[string(id)]; ok {
			return fi
		}
		return -1
	}
	return e.cur
}

// addLabel records what a submit control of form fi says.
func (e *extractor) addLabel(fi int, l string) {
	if fi < 0 || fi >= len(e.forms) || l == "" {
		return
	}
	f := &e.forms[fi].f
	if len(f.Labels) < 16 {
		if len(l) > 200 {
			l = l[:200]
		}
		f.Labels = append(f.Labels, l)
	}
}

// field handles input, button, select and textarea start tags.
func (e *extractor) field(id tagID, tag string) {
	if id == tInput || id == tButton {
		if fa := e.get("formaction"); len(fa) > 0 {
			method := "GET"
			if fm := e.get("formmethod"); len(fm) > 0 {
				method = formMethod(fm)
			} else if e.cur >= 0 {
				method = e.forms[e.cur].f.Method
			}
			e.addRef(fa, tag, "formaction", discover.KindForm, candMethod(method), discover.Declared)
		}
	}
	var f discover.Field
	switch id {
	case tInput:
		f.Type = controlType(e.get("type"), "text")
		f.Value = string(e.get("value"))
		f.Min, f.Max = string(e.get("min")), string(e.get("max"))
		if n, err := strconv.Atoi(string(e.get("maxlength"))); err == nil && n > 0 {
			f.MaxLen = n
		}
		if f.Type == "submit" || f.Type == "button" || f.Type == "image" {
			fi := e.labelForm()
			e.addLabel(fi, f.Value)
			e.addLabel(fi, string(e.get("alt")))
		}
	case tButton:
		f.Type = controlType(e.get("type"), "submit")
		f.Value = string(e.get("value"))
		if f.Type == "submit" || f.Type == "button" {
			e.btnForm = e.labelForm()
			e.addLabel(e.btnForm, f.Value)
		}
	case tSelect:
		f.Type = "select"
		e.selState, e.selForm, e.selField = selNone, -1, -1
	case tTextarea:
		f.Type = "textarea"
		e.taForm, e.taField = -1, -1
	}
	name := e.get("name")
	if len(name) == 0 {
		return
	}
	f.Name = string(name)
	fi, idx := e.addField(e.get("form"), f)
	switch id {
	case tSelect:
		if fi >= 0 {
			e.selState, e.selForm, e.selField = selOpen, fi, idx
		}
	case tTextarea:
		e.taForm, e.taField = fi, idx
	}
}

// option gives the enclosing select its default value: the first option
// carrying "selected", otherwise the first option.
func (e *extractor) option() {
	if e.selState == selNone || e.selState == selDone {
		return
	}
	selected := e.has("selected")
	if !selected && e.selState != selOpen {
		return
	}
	if e.has("value") {
		e.setField(e.selForm, e.selField, string(e.get("value")))
	} else {
		e.setField(e.selForm, e.selField, "")
		e.optCapture = true
	}
	if selected {
		e.selState = selDone
	} else {
		e.selState = selFirst
	}
}

// rawText handles the single Text token that follows a raw-text start tag.
func (e *extractor) rawText(txt []byte, raw rawKind, depth int) {
	switch raw {
	case rawScriptJS:
		e.addInline(txt, depth == 0)
	case rawJSON, rawJSONMaybe:
		if depth == 0 {
			e.res.ScriptBytes += len(txt)
		}
		if !e.jsonScript(txt, raw == rawJSON) {
			e.addInline(txt, false)
		}
	case rawImportMap:
		if depth == 0 {
			e.res.ScriptBytes += len(txt)
		}
		e.importMap(txt)
	case rawNoscript:
		if e.source != srcComment && noScriptRe.Match(txt) {
			e.res.NoScriptJS = true
		}
		e.nested(txt, depth)
	case rawMarkup:
		e.nested(txt, depth)
	case rawStyle:
		e.cssURLs(txt, "style", "")
	case rawTextarea:
		e.setField(e.taForm, e.taField, string(txt))
		e.taForm, e.taField = -1, -1
		fallthrough
	case rawVisibleText:
		if depth == 0 {
			e.res.TextBytes += len(bytes.TrimSpace(txt))
		}
	}
}

// comment re-tokenizes commented-out markup and scans the text for URLs.
func (e *extractor) comment(txt []byte, depth int) {
	if len(txt) < 3 {
		return
	}
	prev, prevCond := e.source, e.condComment
	e.source = srcComment
	// An IE conditional comment (<!--[if lt IE 9]>) is loaded by the
	// browsers it names: what it references is as declared as any markup.
	e.condComment = bytes.HasPrefix(bytes.TrimSpace(txt), []byte("[if"))
	e.nested(txt, depth)
	e.scanText(txt, "#comment", "")
	e.source, e.condComment = prev, prevCond
}

// classifyScript decides what the body of a <script> element is.
func classifyScript(typ, id []byte, hasSrc bool) rawKind {
	typ = trimC0(typ)
	if i := bytes.IndexByte(typ, ';'); i >= 0 {
		typ = trimC0(typ[:i])
	}
	var buf [48]byte
	t := string(lowerInto(buf[:0], typ))
	switch {
	case t == "importmap":
		return rawImportMap
	case t == "speculationrules" || strings.HasSuffix(t, "/json") || strings.HasSuffix(t, "+json"):
		return rawJSON
	case t == "":
		if _, ok := hydrationIDs[string(id)]; ok {
			return rawJSONMaybe
		}
	case t == "module" || strings.Contains(t, "javascript") || strings.Contains(t, "ecmascript") ||
		strings.Contains(t, "jscript") || strings.Contains(t, "babel") || strings.Contains(t, "jsx"):
	case strings.Contains(t, "template") || strings.Contains(t, "tmpl") || strings.Contains(t, "html") ||
		strings.Contains(t, "handlebars") || strings.Contains(t, "mustache"):
		return rawMarkup
	}
	if hasSrc {
		return rawIgnore // browsers ignore the body of a script with src
	}
	return rawScriptJS
}

// finish resolves everything collected against the final base URL.
func (e *extractor) finish() {
	doc := e.doc
	base := doc
	if e.baseHref != "" {
		if s, ok := resolveRef(doc, e.baseHref); ok && !isWebSocket(s) {
			if b, err := url.Parse(s); err == nil {
				base = b
				e.res.Base = s
			}
		}
	}
	type key struct{ url, tag, attr, method string }
	if len(e.refs) > 0 {
		seen := make(map[key]struct{}, len(e.refs))
		out := make([]discover.Candidate, 0, len(e.refs))
		for i := range e.refs {
			p := &e.refs[i]
			b := base
			if p.againstDoc {
				b = doc
			}
			abs, ok := resolveRef(b, p.ref)
			if !ok {
				continue
			}
			k := key{abs, p.tag, p.attr, p.method}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			kind := p.kind
			if isWebSocket(abs) {
				kind = discover.KindWebSocket
			}
			out = append(out, discover.Candidate{
				URL: abs, Method: p.method, Kind: kind, Source: p.source,
				Tag: p.tag, Attr: p.attr, Conf: p.conf,
			})
			// Text such as "/report.pdf" on a page with <base href="/docs">
			// often means /docs/report.pdf.
			if p.joinBase && e.baseHref != "" && len(base.Path) > 1 && strings.HasPrefix(p.ref, "/") {
				j := *base
				j.Path, j.RawPath, j.RawQuery = strings.TrimRight(base.Path, "/")+p.ref, "", ""
				if k2 := (key{j.String(), p.tag, p.attr, p.method}); k2.url != abs {
					if _, dup := seen[k2]; !dup {
						seen[k2] = struct{}{}
						out = append(out, discover.Candidate{URL: k2.url, Kind: kind, Source: p.source, Tag: p.tag, Attr: p.attr, Conf: discover.Inferred})
					}
				}
			}
		}
		e.res.Candidates = out
	}
	if len(e.forms) == 0 {
		return
	}
	for _, lf := range e.late {
		if i, ok := e.byID[lf.formID]; ok {
			e.forms[i].f.Fields = append(e.forms[i].f.Fields, lf.f)
		}
	}
	docURL, _ := resolveRef(doc, "")
	e.res.Forms = make([]discover.Form, 0, len(e.forms))
	for i := range e.forms {
		pf := &e.forms[i]
		pf.f.Action = docURL
		if pf.hasAction {
			if abs, ok := resolveRef(base, pf.action); ok {
				pf.f.Action = abs
			}
		}
		e.res.Forms = append(e.res.Forms, pf.f)
	}
}
