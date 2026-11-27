package jsx

import (
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// strClass is the result of classifying one string literal.
type strClass uint8

const (
	clsNone     strClass = iota
	clsAbs               // http(s):// or ws(s):// URL
	clsProtoRel          // //host/path
	clsRoot              // /path
	clsRel               // ./x, ../x or a relative path with a known extension
	clsAPI               // bare multi-segment path with an API marker: api/v1/users
)

// knownExt lists the extensions that make a slash-less or relative string
// believable as a path. The value is the Kind such a path gets.
var knownExt = map[string]discover.Kind{
	"js": discover.KindScript, "mjs": discover.KindScript, "cjs": discover.KindScript,
	"map":  discover.KindSourceMap,
	"json": discover.KindLink, "php": discover.KindLink, "html": discover.KindLink, "htm": discover.KindLink,
	"xhtml": discover.KindLink, "shtml": discover.KindLink, "aspx": discover.KindLink, "asp": discover.KindLink,
	"ashx": discover.KindLink, "asmx": discover.KindLink, "axd": discover.KindLink, "svc": discover.KindLink,
	"jsp": discover.KindLink, "jspx": discover.KindLink, "jsf": discover.KindLink, "action": discover.KindLink,
	"do": discover.KindLink, "cgi": discover.KindLink, "cfm": discover.KindLink, "xml": discover.KindLink,
	"graphql": discover.KindLink, "gql": discover.KindLink, "txt": discover.KindLink, "csv": discover.KindLink,
	"yaml": discover.KindLink, "yml": discover.KindLink, "rss": discover.KindLink, "atom": discover.KindLink,
	"pdf": discover.KindLink, "webmanifest": discover.KindLink,
	"css": discover.KindResource, "wasm": discover.KindResource, "png": discover.KindResource,
	"jpg": discover.KindResource, "jpeg": discover.KindResource, "gif": discover.KindResource,
	"svg": discover.KindResource, "webp": discover.KindResource, "ico": discover.KindResource,
	"woff": discover.KindResource, "woff2": discover.KindResource, "ttf": discover.KindResource,
}

var mimeTop = map[string]bool{
	"text": true, "application": true, "image": true, "audio": true, "video": true,
	"font": true, "multipart": true, "message": true, "model": true,
}

var apiMarker = map[string]bool{
	"api": true, "apis": true, "rest": true, "graphql": true, "gql": true, "ajax": true, "rpc": true,
	"jsonrpc": true, "wp-json": true, "oauth": true, "oauth2": true, "webhook": true, "webhooks": true,
}

// libNames are product names that look like file names.
var libNames = map[string]bool{
	"node.js": true, "vue.js": true, "react.js": true, "next.js": true, "nuxt.js": true, "d3.js": true,
	"three.js": true, "chart.js": true, "moment.js": true, "angular.js": true, "ember.js": true,
	"backbone.js": true, "express.js": true, "knockout.js": true, "require.js": true, "video.js": true,
	"alpine.js": true, "popper.js": true, "core.js": true, "zone.js": true, "ext.js": true, "highlight.js": true,
	"discord.js": true, "socket.io": true, "asp.net": true, "paper.js": true, "p5.js": true, "plotly.js": true,
	"math.js": true, "day.js": true, "big.js": true, "pdf.js": true, "hls.js": true, "fuse.js": true,
}

// repoNames are file names of a source tree, not of a site: a bundle that
// names one on its own (a linter, an editor, a build tool) resolves it
// against its own directory, where nothing is served. On 124 public sites
// every request for such a name failed.
var repoNames = map[string]bool{
	"package.json": true, "package-lock.json": true, "tsconfig.json": true, "jsconfig.json": true,
	"composer.json": true, "renovate.json": true, "renovate-config.json": true, "devcontainer.json": true,
	"tauri.conf.json": true, "deno.json": true, "babel.config.json": true, "lerna.json": true,
	"diagnosticmessages.generated.json": true, "cmakelists.txt": true, "cmakecache.txt": true,
	"requirements.txt": true, "matomo.php": true, "piwik.php": true,
}

// repoExt are extensions that, on a name standing alone, are a file of a
// source tree or a document: changelog.txt, readme.md, app.component.ts.
var repoExt = map[string]bool{"txt": true, "md": true, "mdx": true, "ts": true, "tsx": true, "lock": true, "yml": true, "yaml": true, "toml": true}

// nsHosts are hosts that appear in bundles only as XML namespace or schema
// identifiers.
var nsHosts = map[string]bool{
	"www.w3.org": true, "ns.adobe.com": true, "purl.org": true, "schemas.xmlsoap.org": true,
	"schemas.microsoft.com": true, "schemas.openxmlformats.org": true, "xmlns.com": true,
	"www.inkscape.org": true, "sodipodi.sourceforge.net": true, "json-schema.org": true,
}

// classify decides whether s (a decoded string literal, holes already
// replaced by probe) looks like a URL or path. It is deliberately
// conservative: a string that could equally be a MIME type, a date, a regular
// expression, a CSS selector or a division is rejected.
func classify(s string) strClass {
	n := len(s)
	if n < 2 || n > maxURLLen {
		return clsNone
	}
	for i := 0; i < n; i++ {
		c := s[i]
		if c <= ' ' || c == 0x7f {
			return clsNone
		}
		switch c {
		case '"', '\'', '<', '>', '`', '^', '|', '{', '}', '\\':
			return clsNone
		}
	}
	if strings.Contains(s, "node_modules/") {
		return clsNone // module ids left in bundles by the bundler
	}
	if rest, ok := cutScheme(s); ok {
		if validAuthority(rest, false) {
			return clsAbs
		}
		return clsNone
	}
	path := s
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		path = s[:i]
	}
	if strings.HasPrefix(s, "//") {
		if len(path) > 2 && pathCharsOK(path[2:]) && validAuthority(path[2:], true) {
			return clsProtoRel
		}
		return clsNone
	}
	if !pathCharsOK(path) {
		return clsNone
	}
	if s[0] == '/' {
		if len(path) < 3 || path[1] == '*' || !hasLetter(path) {
			return clsNone
		}
		return clsRoot
	}
	if strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
		if hasAlnum(path) {
			return clsRel
		}
		return clsNone
	}
	return classifyBare(path)
}

// classifyBare handles strings with no leading slash or dot-slash.
func classifyBare(path string) strClass {
	if path == "" {
		return clsNone
	}
	c := path[0]
	if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '@' || c == '~') {
		return clsNone
	}
	segs := strings.Split(path, "/")
	if len(segs) > 1 && segs[len(segs)-1] == "" {
		segs = segs[:len(segs)-1] // trailing slash
	}
	for _, sg := range segs {
		if sg == "" {
			return clsNone
		}
	}
	last := segs[len(segs)-1]
	if _, ok := extKind(last); ok {
		if len(segs) == 1 && (libNames[strings.ToLower(last)] || repoNames[strings.ToLower(last)] || repoExt[strings.ToLower(last[strings.LastIndexByte(last, '.')+1:])]) {
			return clsNone
		}
		if len(segs) == 1 && !hasLetter(last[:strings.LastIndexByte(last, '.')]) {
			return clsNone // "1.js"-style fragments are too weak on their own
		}
		return clsRel
	}
	if len(segs) < 2 {
		return clsNone
	}
	if len(segs) == 2 && mimeTop[strings.ToLower(segs[0])] {
		return clsNone
	}
	marker, long := false, false
	for i, sg := range segs {
		if strings.IndexByte(sg, '.') >= 0 && !isVersionSeg(sg) {
			return clsNone // dotted segments without a known extension: property paths, hosts
		}
		if len(sg) >= 3 {
			long = true
		}
		if sg[0] == '@' {
			return clsNone // scoped package name
		}
		// The marker must lead somewhere: pkg/dist/api is a module id.
		l := strings.ToLower(sg)
		if i < len(segs)-1 && (apiMarker[l] || isVersionSeg(l)) {
			marker = true
		}
	}
	if marker && long {
		return clsAPI
	}
	return clsNone
}

// isVersionSeg matches v1, v2, v10, v1.1.
func isVersionSeg(s string) bool {
	if len(s) < 2 || len(s) > 6 || s[0]|0x20 != 'v' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] == '.' && i > 1 && i < len(s)-1) {
			return false
		}
	}
	return true
}

// extKind returns the Kind for the extension of the last path segment.
func extKind(seg string) (discover.Kind, bool) {
	i := strings.LastIndexByte(seg, '.')
	if i <= 0 || i == len(seg)-1 {
		return "", false
	}
	k, ok := knownExt[strings.ToLower(seg[i+1:])]
	return k, ok
}

// pathCharsOK accepts the characters a literal path may contain. Characters
// that are legal in URLs but far more common in regular expressions, CSS
// selectors and arithmetic are rejected.
func pathCharsOK(p string) bool {
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case c == '/', c == '-', c == '.', c == '_', c == '~', c == '%', c == '@', c == ':':
		case c >= 0x80:
		default:
			return false
		}
	}
	return true
}

// cutScheme strips a leading http://, https://, ws:// or wss://.
func cutScheme(s string) (string, bool) {
	if len(s) < 6 {
		return "", false
	}
	i := strings.Index(s[:min(len(s), 9)], "://")
	if i < 2 {
		return "", false
	}
	switch strings.ToLower(s[:i]) {
	case "http", "https", "ws", "wss":
		return s[i+3:], true
	}
	return "", false
}

// validAuthority checks the host at the start of rest (the text after "//").
// needDot additionally requires a dotted host with an alphabetic TLD, which
// keeps "//comment text" style strings out.
func validAuthority(rest string, needDot bool) bool {
	end := len(rest)
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		end = i
	}
	host := rest[:end]
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = host[i+1:]
	}
	if host == "" || len(host) > 255 {
		return false
	}
	if host[0] == '[' { // IPv6 literal
		return strings.IndexByte(host, ']') > 1
	}
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		port := host[i+1:]
		for j := 0; j < len(port); j++ {
			if port[j] < '0' || port[j] > '9' {
				return false
			}
		}
		host = host[:i]
	}
	if host == "" || host[0] == '.' || host[0] == '-' || host[len(host)-1] == '.' {
		return false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.' || c == '-' || c == '_' || c >= 0x80) {
			return false
		}
	}
	lh := strings.ToLower(host)
	if nsHosts[lh] {
		return false
	}
	dot := strings.LastIndexByte(host, '.')
	if dot < 0 {
		return !needDot && (lh == "localhost" || lh == "x0")
	}
	if needDot {
		tld := host[dot+1:]
		if len(tld) < 2 || !hasLetter(tld) {
			return false
		}
		for i := 0; i < len(tld); i++ {
			if c := tld[i] | 0x20; c < 'a' || c > 'z' {
				return false
			}
		}
	}
	return true
}

// kindFor picks a Kind for a string-literal candidate.
func kindFor(s string, cls strClass) discover.Kind {
	ls := strings.ToLower(s)
	if strings.HasPrefix(ls, "ws://") || strings.HasPrefix(ls, "wss://") {
		return discover.KindWebSocket
	}
	path := ls
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		if k, ok := extKind(path[i+1:]); ok && (cls != clsAbs || strings.Count(path, "/") > 2) {
			return k
		}
	} else if k, ok := extKind(path); ok {
		return k
	}
	if cls == clsAPI || looksAPI(path) {
		return discover.KindAPI
	}
	return discover.KindLink
}

// looksAPI reports whether a lower-cased path has an API marker segment.
func looksAPI(path string) bool {
	if i := strings.Index(path, "://"); i >= 0 {
		path = path[i+3:]
		if j := strings.IndexByte(path, '/'); j >= 0 {
			path = path[j:]
		} else {
			return false
		}
	}
	for path != "" {
		var sg string
		if i := strings.IndexByte(path, '/'); i >= 0 {
			sg, path = path[:i], path[i+1:]
		} else {
			sg, path = path, ""
		}
		if apiMarker[sg] || isVersionSeg(sg) {
			return true
		}
	}
	return false
}

// scriptish reports whether the path names something a script loads relative
// to itself (code, style, source map) as opposed to something it requests
// relative to the document.
func scriptish(s string) bool {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	k, ok := extKind(s)
	if !ok {
		return false
	}
	return k == discover.KindScript || k == discover.KindSourceMap || k == discover.KindResource
}
