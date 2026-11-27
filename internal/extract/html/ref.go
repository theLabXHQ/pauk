package htmlx

import (
	"bytes"
	"net/url"
)

const (
	maxRefLen  = 8192 // longer references are dropped
	maxHeurLen = 2048 // longer strings are never "URL-like"
)

type refClass uint8

const (
	refSkip refClass = iota
	refOK
	refJS // javascript: URL; the returned string is the script body
)

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'
}

// trimC0 trims leading and trailing C0 control characters and spaces, as the
// WHATWG URL parser does.
func trimC0(b []byte) []byte {
	for len(b) > 0 && b[0] <= 0x20 {
		b = b[1:]
	}
	for len(b) > 0 && b[len(b)-1] <= 0x20 {
		b = b[:len(b)-1]
	}
	return b
}

// scheme classification results.
const (
	schemeNone = iota
	schemeWeb  // http, https, ws, wss
	schemeJS
	schemeOther
)

// classifyScheme looks for "scheme:" at the start of v, ignoring the tab and
// newline characters that browsers strip. end is the index after the colon.
func classifyScheme(v []byte) (class, end int) {
	var buf [12]byte
	n := 0
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '\t' || c == '\n' || c == '\r':
			continue
		case c == ':':
			if n == 0 {
				return schemeNone, 0
			}
			if n <= len(buf) {
				switch string(buf[:n]) {
				case "http", "https", "ws", "wss":
					return schemeWeb, i + 1
				case "javascript":
					return schemeJS, i + 1
				}
			}
			return schemeOther, i + 1
		case c|0x20 >= 'a' && c|0x20 <= 'z':
			if n < len(buf) {
				buf[n] = c | 0x20
			}
			n++
		case n > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
			if n < len(buf) {
				buf[n] = c
			}
			n++
		default:
			return schemeNone, 0
		}
	}
	return schemeNone, 0
}

// cleanRef normalises a raw reference the way a browser does before URL
// parsing: trims whitespace, removes tab/newline characters, turns
// backslashes before the query into slashes, and rejects empty,
// fragment-only and non-web-scheme references.
func cleanRef(v []byte) (string, refClass) {
	v = trimC0(v)
	if len(v) == 0 || v[0] == '#' {
		return "", refSkip
	}
	class, end := classifyScheme(v)
	switch class {
	case schemeOther:
		return "", refSkip
	case schemeJS:
		body := v[end:]
		if s, err := url.PathUnescape(string(body)); err == nil {
			return s, refJS
		}
		return string(body), refJS
	}
	if len(v) > maxRefLen {
		return "", refSkip
	}
	dirty := false
	for _, c := range v {
		if c == '\t' || c == '\n' || c == '\r' || c == '\\' {
			dirty = true
			break
		}
	}
	if !dirty {
		return string(v), refOK
	}
	out := make([]byte, 0, len(v))
	inPath := true
	for _, c := range v {
		switch c {
		case '\t', '\n', '\r':
			continue
		case '?', '#':
			inPath = false
		case '\\':
			if inPath {
				c = '/'
			}
		}
		out = append(out, c)
	}
	if len(out) == 0 || out[0] == '#' {
		return "", refSkip
	}
	return string(out), refOK
}

// resolveRef resolves a cleaned reference against base and returns the
// absolute URL without fragment. Only http, https, ws and wss URLs with a
// host are accepted.
func resolveRef(base *url.URL, ref string) (string, bool) {
	ref = browserSlashes(base, ref)
	u, err := base.Parse(ref)
	if err != nil {
		fixed, changed := fixPercent(ref)
		if !changed {
			return "", false
		}
		if u, err = base.Parse(fixed); err != nil {
			return "", false
		}
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return "", false
	}
	if u.Host == "" || u.Opaque != "" {
		return "", false
	}
	u.Fragment, u.RawFragment = "", ""
	return u.String(), true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'f'
}

// fixPercent escapes "%" characters that do not start a valid escape, which
// browsers tolerate and net/url rejects.
func fixPercent(s string) (string, bool) {
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && (i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2])) {
			if out == nil {
				out = append(make([]byte, 0, len(s)+8), s[:i]...)
			}
			out = append(out, "%25"...)
			continue
		}
		if out != nil {
			out = append(out, s[i])
		}
	}
	if out == nil {
		return s, false
	}
	return string(out), true
}

func isWebSocket(u string) bool {
	return len(u) > 3 && u[0] == 'w' && u[1] == 's' && (u[2] == ':' || u[2] == 's' && u[3] == ':')
}

// nextSrcset returns the next image candidate URL of a srcset value starting
// at position i, following the HTML standard's "parse a srcset attribute":
// leading whitespace and commas are skipped, the URL runs to the next
// whitespace, trailing commas end the candidate, otherwise descriptors run
// to the next comma outside parentheses. ok is false at the end of input.
func nextSrcset(v []byte, i int) (cand []byte, next int, ok bool) {
	n := len(v)
	for {
		for i < n && (isSpace(v[i]) || v[i] == ',') {
			i++
		}
		if i >= n {
			return nil, n, false
		}
		start := i
		for i < n && !isSpace(v[i]) {
			i++
		}
		cand = v[start:i]
		if cand[len(cand)-1] == ',' {
			for len(cand) > 0 && cand[len(cand)-1] == ',' {
				cand = cand[:len(cand)-1]
			}
		} else {
			paren := false
			for i < n {
				c := v[i]
				i++
				if paren {
					if c == ')' {
						paren = false
					}
				} else if c == '(' {
					paren = true
				} else if c == ',' {
					break
				}
			}
		}
		if len(cand) > 0 {
			return cand, i, true
		}
	}
}

// parseRefresh extracts the URL of a <meta http-equiv=refresh> content value
// ("5; url=/next", "0;URL='/x'", "3, /y", "0 /z").
func parseRefresh(v []byte) ([]byte, bool) {
	i, n := 0, len(v)
	skip := func() {
		for i < n && isSpace(v[i]) {
			i++
		}
	}
	skip()
	start := i
	for i < n && v[i] >= '0' && v[i] <= '9' {
		i++
	}
	if i == start && (i >= n || v[i] != '.') {
		return nil, false
	}
	for i < n && (v[i] >= '0' && v[i] <= '9' || v[i] == '.') {
		i++
	}
	if i >= n {
		return nil, false
	}
	if v[i] != ';' && v[i] != ',' && !isSpace(v[i]) {
		return nil, false
	}
	skip()
	if i < n && (v[i] == ';' || v[i] == ',') {
		i++
	}
	skip()
	if n-i >= 3 && bytes.EqualFold(v[i:i+3], []byte("url")) {
		j := i + 3
		for j < n && isSpace(v[j]) {
			j++
		}
		if j < n && v[j] == '=' {
			i = j + 1
			skip()
		}
	}
	if i < n && (v[i] == '"' || v[i] == '\'') {
		q := v[i]
		i++
		if k := bytes.IndexByte(v[i:], q); k >= 0 {
			n = i + k
		}
	}
	if i >= n {
		return nil, false
	}
	return v[i:n], true
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'z'
}

func hasPrefixFold[T ~string | ~[]byte](s T, p string) bool {
	if len(s) < len(p) {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != p[i] {
			return false
		}
	}
	return true
}

// absPrefix returns the length of a leading "http://", "https://", "ws://"
// or "wss://", or 0.
func absPrefix[T ~string | ~[]byte](s T) int {
	for _, p := range [...]string{"https://", "http://", "wss://", "ws://"} {
		if hasPrefixFold(s, p) {
			return len(p)
		}
	}
	return 0
}

// urlLike is the conservative heuristic for strings of unknown meaning
// (attribute values, JSON strings): no whitespace or markup characters, and
// one of: absolute http(s)/ws(s) URL, "//host.tld...", "/path", "./x", "../x".
func urlLike[T ~string | ~[]byte](s T) bool {
	n := len(s)
	if n < 2 || n > maxHeurLen {
		return false
	}
	letter, dot := false, false
	for i := 0; i < n; i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
		switch c {
		case '<', '>', '"', '{', '}', '|', '\\', '^', '`':
			return false
		case '.':
			dot = true
		}
		if c|0x20 >= 'a' && c|0x20 <= 'z' {
			letter = true
		}
	}
	if !letter {
		return false
	}
	switch s[0] {
	case '/':
		c := s[1]
		if c == '/' {
			return n > 3 && isAlnum(s[2]) && dot
		}
		return isAlnum(c) || c == '_' || c == '~' || c == '%' || c == '-' || c == '.' || c == '?' || c == '@'
	case '.':
		return s[1] == '/' && n > 2 || n > 3 && s[1] == '.' && s[2] == '/'
	case 'h', 'H', 'w', 'W':
		p := absPrefix(s)
		return p > 0 && n > p && isAlnum(s[p])
	}
	return false
}

// plausibleRef filters values of non-standard URL attributes (data-href,
// data-action, ...) and meta properties: they may be relative, but must not
// contain whitespace or markup characters and must look like a path or URL
// rather than a token such as "click->ctrl#method".
func plausibleRef(v []byte) bool {
	v = trimC0(v)
	if len(v) == 0 || len(v) > maxRefLen {
		return false
	}
	shape := false
	for _, c := range v {
		if c <= 0x20 || c == 0x7f {
			return false
		}
		switch c {
		case '<', '>', '"', '{', '}', '|', '^', '`':
			return false
		case '/', '.', '?', '\\':
			shape = true
		}
	}
	return shape
}

// browserSlashes rewrites the reference forms that a browser reads
// differently from RFC 3986, for the http and https schemes:
//
//	///host/x, ////host/x   any run of slashes at the start is "//"
//	http:x, http:/x         with the document's own scheme: a relative reference
//	https:x, https:///h/x   with another scheme: the slashes are optional, an authority follows
//
// Backslashes count as slashes there.
func browserSlashes(base *url.URL, ref string) string {
	slashes := func(s string) int {
		n := 0
		for n < len(s) && (s[n] == '/' || s[n] == '\\') {
			n++
		}
		return n
	}
	if n := slashes(ref); n >= 3 {
		return "//" + ref[n:]
	}
	var scheme string
	switch {
	case hasPrefixFold(ref, "http:"):
		scheme = "http"
	case hasPrefixFold(ref, "https:"):
		scheme = "https"
	default:
		return ref
	}
	rest := ref[len(scheme)+1:]
	n := slashes(rest)
	if n == 2 && rest[0] == '/' && rest[1] == '/' {
		return ref // the ordinary form
	}
	if base != nil && base.Scheme == scheme && n < 2 {
		return rest // relative to the document
	}
	if len(rest) == n {
		return ref // nothing after the slashes
	}
	return scheme + "://" + rest[n:]
}
