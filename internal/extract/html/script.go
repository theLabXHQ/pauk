package htmlx

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
)

const maxScanMatches = 20_000 // regexp hits taken from one text

var (
	// Absolute http(s)/ws(s) URLs in free text.
	absRe = regexp.MustCompile("(?i)\\b(?:https?|wss?)://[^\\s\"'<>\\\\^`{}|()\\[\\]]+")
	// Root-relative paths in free text, introduced by whitespace, a quote or
	// one of = ( [ , and made of unreserved path characters.
	relRe = regexp.MustCompile("(?:^|[\\s\"'=(\\[,])(/[A-Za-z0-9_~%-][A-Za-z0-9_~%.@:+/-]*(?:\\?[^\\s\"'<>\\\\^`{}|()\\[\\]]*)?)")
	// CSS url(...) and @import "...".
	cssRe = regexp.MustCompile(`(?i)url\(\s*(?:"([^"]*)"|'([^']*)'|([^)\s"']+))\s*\)|@import\s+(?:"([^"]+)"|'([^']+)')`)
	// "Please enable JavaScript" / "JavaScript is required" phrases.
	noScriptRe = regexp.MustCompile(`(?i)(?:enable|enabling|turn\s+on|activate|allow|requires?|need(?:s|ed)?|without)\s+(?:[\w'’]+\s+){0,4}java\s?script|java\s?script\s+(?:[\w'’]+\s+){0,4}(?:enabled|required|disabled|turned\s+off|switched\s+off|to\s+(?:run|work|function|view|use|continue))`)
)

func trimPunct(b []byte) []byte {
	for len(b) > 0 {
		switch b[len(b)-1] {
		case '.', ',', ';', ':', '!', '?', '\'', '-', '+':
			b = b[:len(b)-1]
			continue
		}
		break
	}
	return b
}

func hasLetter(b []byte) bool {
	for _, c := range b {
		if c|0x20 >= 'a' && c|0x20 <= 'z' {
			return true
		}
	}
	return false
}

// scanText finds absolute URLs and root-relative paths in free text with
// conservative regexps. Hits are Inferred.
func (e *extractor) scanText(b []byte, tag, attr string) {
	if bytes.Contains(b, []byte("://")) {
		for _, m := range absRe.FindAllIndex(b, maxScanMatches) {
			if u := trimPunct(b[m[0]:m[1]]); urlLike(u) {
				e.addRef(u, tag, attr, discover.KindLink, "", discover.Inferred)
			}
		}
	}
	if bytes.IndexByte(b, '/') < 0 {
		return
	}
	for _, m := range relRe.FindAllSubmatchIndex(b, maxScanMatches) {
		p := trimPunct(b[m[2]:m[3]])
		if len(p) >= 3 && len(p) <= maxHeurLen && hasLetter(p) {
			e.addRef(p, tag, attr, discover.KindLink, "", discover.Inferred)
		}
	}
}

// cssURLs extracts url(...) and @import targets from CSS text.
func (e *extractor) cssURLs(b []byte, tag, attr string) {
	if bytes.IndexByte(b, '(') < 0 && bytes.IndexByte(b, '@') < 0 {
		return
	}
	b = stripCSSComments(b)
	for _, m := range cssRe.FindAllSubmatchIndex(b, maxScanMatches) {
		for g := 2; g+1 < len(m); g += 2 {
			if m[g] >= 0 && m[g+1] > m[g] {
				e.addRef(b[m[g]:m[g+1]], tag, attr, discover.KindResource, "", discover.Declared)
				break
			}
		}
	}
}

// jsonScript decodes a JSON script body and emits every string (object keys
// included: route tables are often keyed by path) that looks like a URL or
// path. It reports false when the body is not JSON and nothing should be
// kept: strict callers (declared JSON types) then get a regexp scan instead,
// lenient callers treat the body as JavaScript.
// queryHoleRe matches a {placeholder}.
var queryHoleRe = regexp.MustCompile(`\{[A-Za-z_][\w.:-]*\}`)

func (e *extractor) jsonScript(b []byte, strict bool) bool {
	start := len(e.refs)
	prev := e.source
	e.source = srcJSON
	defer func() { e.source = prev }()

	dec := json.NewDecoder(bytes.NewReader(b))
	n := 0
	var err error
	for {
		var tok json.Token
		tok, err = dec.Token()
		if err != nil {
			break
		}
		n++
		if !e.budget() {
			return true
		}
		if s, ok := tok.(string); ok {
			if q := strings.IndexByte(s, '?'); q > 0 && strings.Contains(s[q:], "{") && !strings.ContainsAny(s[:q], "{}") {
				// A URL template with placeholders in its query only, such
				// as a search action's target: the page exists with any value.
				s = queryHoleRe.ReplaceAllString(s, "test")
			}
			if urlLike(s) {
				e.addRef([]byte(s), "script", "", discover.KindLink, "", discover.Inferred)
			}
		}
	}
	if errors.Is(err, io.EOF) && n > 0 {
		return true
	}
	if !strict {
		e.refs = e.refs[:start]
		return false
	}
	// Broken JSON: keep what decoded and scan the raw text, with "\/" undone.
	if bytes.Contains(b, []byte(`\/`)) {
		b = bytes.ReplaceAll(b, []byte(`\/`), []byte("/"))
	}
	e.scanText(b, "script", "")
	return true
}

// importMap emits the module URLs of <script type=importmap>.
func (e *extractor) importMap(b []byte) {
	prev := e.source
	e.source = srcJSON
	defer func() { e.source = prev }()

	var im struct {
		Imports map[string]any            `json:"imports"`
		Scopes  map[string]map[string]any `json:"scopes"`
	}
	if err := json.Unmarshal(b, &im); err != nil {
		if bytes.Contains(b, []byte(`\/`)) {
			b = bytes.ReplaceAll(b, []byte(`\/`), []byte("/"))
		}
		e.scanText(b, "script", "importmap")
		return
	}
	emit := func(m map[string]any) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if s, ok := m[k].(string); ok && plausibleRef([]byte(s)) {
				e.addRef([]byte(s), "script", "importmap", discover.KindScript, "", discover.Declared)
			}
		}
	}
	emit(im.Imports)
	scopes := make([]string, 0, len(im.Scopes))
	for k := range im.Scopes {
		scopes = append(scopes, k)
	}
	sort.Strings(scopes)
	for _, k := range scopes {
		emit(im.Scopes[k])
	}
}

const srcText = "text"

var (
	// ./x and ../x paths in visible text.
	dotRe = regexp.MustCompile("(?:^|[\\s\"'=(\\[,])(\\.{1,2}/[A-Za-z0-9_~%.@:+/-]*[A-Za-z0-9_/-])")
	// Extensions that make a root-relative path in visible text worth a request.
	textExt = map[string]bool{
		"html": true, "htm": true, "php": true, "asp": true, "aspx": true, "jsp": true, "do": true, "action": true,
		"json": true, "xml": true, "txt": true, "pdf": true, "csv": true, "zip": true, "gz": true, "tar": true,
		"doc": true, "docx": true, "xls": true, "xlsx": true, "js": true, "sql": true, "bak": true, "log": true,
		"conf": true, "cfg": true, "yml": true, "yaml": true, "ini": true, "cgi": true, "pl": true, "py": true,
	}
)

// visibleText looks for URLs written out in the page's text: full URLs,
// ./ and ../ paths, and root-relative paths with a file extension. Hits are
// Inferred.
func (e *extractor) visibleText(b []byte) {
	if bytes.IndexByte(b, '/') < 0 {
		return
	}
	prev := e.source
	e.source = srcText
	defer func() { e.source = prev }()
	if bytes.Contains(b, []byte("://")) {
		for _, m := range absRe.FindAllIndex(b, 200) {
			if u := trimPunct(b[m[0]:m[1]]); urlLike(u) {
				e.addRef(u, "#text", "", discover.KindLink, "", discover.Inferred)
			}
		}
	}
	if bytes.Contains(b, []byte("./")) {
		for _, m := range dotRe.FindAllSubmatchIndex(b, 200) {
			if p := b[m[2]:m[3]]; len(p) >= 4 && len(p) <= maxHeurLen && hasLetter(p) {
				e.addRef(p, "#text", "", discover.KindLink, "", discover.Inferred)
				// Prose rarely means "relative to this page": the same path
				// from the site root is at least as likely.
				root := p
				for bytes.HasPrefix(root, []byte("../")) || bytes.HasPrefix(root, []byte("./")) {
					root = root[bytes.IndexByte(root, '/')+1:]
				}
				if len(root) >= 3 && bytes.IndexByte(root, '/') > 0 {
					e.addRef(append([]byte("/"), root...), "#text", "", discover.KindLink, "", discover.Inferred)
				}
			}
		}
	}
	if bytes.IndexByte(b, '.') < 0 {
		return
	}
	for _, m := range relRe.FindAllSubmatchIndex(b, 200) {
		p := trimPunct(b[m[2]:m[3]])
		q := p
		if i := bytes.IndexByte(q, '?'); i >= 0 {
			q = q[:i]
		}
		i := bytes.LastIndexByte(q, '.')
		if i < 0 || len(p) > maxHeurLen || !textExt[string(bytes.ToLower(q[i+1:]))] {
			continue
		}
		ref, class := cleanRef(p)
		if class == refOK {
			e.push(pending{ref: ref, tag: "#text", source: srcText, kind: discover.KindLink, conf: discover.Inferred, joinBase: true})
		}
	}
}

// doctype reports the system identifier of a DOCTYPE with a private DTD.
func (e *extractor) doctype(b []byte) {
	i := bytes.LastIndexAny(b, "\"'")
	if i <= 0 {
		return
	}
	j := bytes.LastIndexByte(b[:i], b[i])
	if j < 0 {
		return
	}
	id := b[j+1 : i]
	if len(id) == 0 || bytes.Contains(id, []byte("w3.org")) || bytes.HasPrefix(id, []byte("-//")) || bytes.HasPrefix(id, []byte("about:")) {
		return
	}
	e.addRef(id, "!doctype", "system", discover.KindResource, "", discover.Declared)
}

// csp reports the URLs named in a Content-Security-Policy: report endpoints
// and the sources the page is allowed to load from.
func (e *extractor) csp(content []byte) {
	for _, dir := range bytes.Split(content, []byte(";")) {
		f := bytes.Fields(dir)
		if len(f) < 2 {
			continue
		}
		report := bytes.EqualFold(f[0], []byte("report-uri"))
		for _, tok := range f[1:] {
			switch {
			case report:
				// Browsers POST violation reports there: listed with that
				// method, not asked for with GET for every page that names it.
				e.addRef(tok, "meta", "csp-report-uri", discover.KindAPI, "POST", discover.Declared)
			case (hasPrefixFold(tok, "http://") || hasPrefixFold(tok, "https://")) && bytes.IndexByte(tok, '*') < 0:
				e.addRef(tok, "meta", "csp-source", discover.KindResource, "", discover.Inferred)
			}
		}
	}
}

// dataURI re-reads a data: URI that carries markup (inline SVG or HTML); the
// links inside it are as real as any other.
func (e *extractor) dataURI(v []byte) {
	comma := bytes.IndexByte(v, ',')
	if comma < 0 || comma > 200 {
		return
	}
	head := bytes.ToLower(v[5:comma])
	if !bytes.Contains(head, []byte("svg")) && !bytes.Contains(head, []byte("html")) && !bytes.Contains(head, []byte("xml")) {
		return
	}
	body := v[comma+1:]
	if len(body) > 1<<20 {
		return
	}
	var dec []byte
	if bytes.Contains(head, []byte(";base64")) {
		d, err := base64.StdEncoding.DecodeString(string(bytes.TrimRight(body, "=")) + "==="[:(4-len(bytes.TrimRight(body, "="))%4)%4])
		if err != nil {
			return
		}
		dec = d
	} else {
		s, err := url.PathUnescape(string(body))
		if err != nil {
			return
		}
		dec = []byte(s)
	}
	e.nested(dec, 1)
}

// stripCSSComments blanks /* ... */ comments, which a browser does not load
// anything from.
func stripCSSComments(b []byte) []byte {
	i := bytes.Index(b, []byte("/*"))
	if i < 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	for i >= 0 {
		out = append(out, b[:i]...)
		j := bytes.Index(b[i+2:], []byte("*/"))
		if j < 0 {
			return out
		}
		b = b[i+2+j+2:]
		i = bytes.Index(b, []byte("/*"))
	}
	return append(out, b...)
}
