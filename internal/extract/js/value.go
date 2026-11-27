package jsx

import (
	"net/url"
	"strconv"
	"strings"
)

// Partially evaluated strings are carried as ordinary Go strings in which an
// unknown part ("hole") is encoded as NUL name NUL. Literal text never
// contains NUL (it is stripped on entry), so the encoding is unambiguous and
// concatenation of values is plain string concatenation.
const holeMark = "\x00"

// maxURLLen bounds every candidate this package emits.
const maxURLLen = 2048

func hole(name string) string {
	return holeMark + sanitizeName(name) + holeMark
}

// sanitizeName reduces a name to identifier characters so that the rendered
// placeholder {name} is unambiguous.
func sanitizeName(name string) string {
	if len(name) > 40 {
		name = name[:40]
	}
	ok := name != ""
	for i := 0; i < len(name) && ok; i++ {
		c := name[i]
		ok = c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	if ok {
		return name
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "expr"
	}
	return b.String()
}

func cleanLit(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, holeMark, "")
}

func hasHole(s string) bool { return strings.IndexByte(s, 0) >= 0 }

// splitHoles calls lit for every literal run and hol for every hole name, in
// order.
func splitHoles(s string, lit, hol func(string)) {
	for s != "" {
		i := strings.IndexByte(s, 0)
		if i < 0 {
			lit(s)
			return
		}
		if i > 0 {
			lit(s[:i])
		}
		s = s[i+1:]
		j := strings.IndexByte(s, 0)
		if j < 0 { // malformed; treat the rest as a name
			hol(s)
			return
		}
		hol(s[:j])
		s = s[j+1:]
	}
}

// render turns the internal encoding into the public {name} form.
func render(s string) string {
	if !hasHole(s) {
		return s
	}
	var b strings.Builder
	splitHoles(s, func(l string) { b.WriteString(l) }, func(h string) {
		b.WriteByte('{')
		b.WriteString(h)
		b.WriteByte('}')
	})
	return b.String()
}

// anonHoles drops the hole names. Both tiers compute this form for a
// template literal, which lets the AST tier suppress the string tier's copy
// even though the two name the holes differently.
func anonHoles(s string) string {
	if !hasHole(s) {
		return s
	}
	var b strings.Builder
	splitHoles(s, func(l string) { b.WriteString(l) }, func(string) { b.WriteString(holeMark + holeMark) })
	return b.String()
}

// literalPart returns s with all holes removed.
func literalPart(s string) string {
	if !hasHole(s) {
		return s
	}
	var b strings.Builder
	splitHoles(s, func(l string) { b.WriteString(l) }, func(string) {})
	return b.String()
}

// probe replaces every hole by a harmless path token so that the string can
// be classified.
func probe(s string) string {
	if !hasHole(s) {
		return s
	}
	var b strings.Builder
	splitHoles(s, func(l string) { b.WriteString(l) }, func(string) { b.WriteString("x0") })
	return b.String()
}

// isPureHole reports whether s consists of exactly one hole and nothing else.
func isPureHole(s string) bool {
	if len(s) < 2 || s[0] != 0 {
		return false
	}
	return strings.IndexByte(s[1:], 0) == len(s)-2
}

// leadingHole splits "<hole>rest" into the hole and the rest.
func leadingHole(s string) (h, rest string, ok bool) {
	if len(s) < 2 || s[0] != 0 {
		return "", s, false
	}
	j := strings.IndexByte(s[1:], 0)
	if j < 0 {
		return "", s, false
	}
	return s[:j+2], s[j+2:], true
}

func hasAlnum(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			return true
		}
	}
	return false
}

func hasLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i] | 0x20
		if c >= 'a' && c <= 'z' {
			return true
		}
	}
	return false
}

const phPrefix = "pAuKh0Le"

// resolve resolves the (possibly holed) reference v against base and returns
// the absolute URL with holes rendered as {name}. Only http, https, ws and
// wss results are accepted. The fragment is dropped.
func resolve(base *url.URL, v string) (string, bool) {
	if v == "" {
		return "", false
	}
	if out, ok := resolveFast(base, v); ok {
		return out, true
	}
	r, ok := resolveRaw(base, v)
	if !ok {
		return "", false
	}
	switch r.u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return "", false
	}
	out := render(r.raw)
	if len(out) > maxURLLen {
		return "", false
	}
	return out, true
}

// resolveFast handles the dominant case without going through net/url: a
// root-relative path made only of characters that need no escaping or
// normalisation, against an http(s) base. For such input the result is the
// base origin followed by the path, which is what the slow path returns.
func resolveFast(base *url.URL, v string) (string, bool) {
	if base == nil || base.User != nil || base.Host == "" || len(v) < 2 || v[0] != '/' || len(v) > maxURLLen/2 {
		return "", false
	}
	switch base.Scheme {
	case "http", "https":
	default:
		return "", false
	}
	query := false
	for i := 1; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '-', c == '_', c == 0:
		case c == '/':
			if v[i-1] == '/' && !query {
				return "", false
			}
		case c == '.':
			if v[i-1] == '/' && !query {
				return "", false // possible dot segment
			}
		case c == '?':
			if query {
				return "", false
			}
			query = true
		case c == '=' || c == '&':
			if !query {
				return "", false
			}
		default:
			return "", false
		}
	}
	return base.Scheme + "://" + base.Host + render(v), true
}

// wsScheme converts an http(s) URL string to ws(s); WebSocket constructors
// accept relative URLs and map the scheme this way.
func wsScheme(u string) string {
	switch {
	case strings.HasPrefix(u, "https://"):
		return "wss://" + u[len("https://"):]
	case strings.HasPrefix(u, "http://"):
		return "ws://" + u[len("http://"):]
	}
	return u
}

// unquoteJS decodes the body of a JavaScript string or template chunk
// (without its delimiters). Unknown escapes yield the escaped character.
func unquoteJS(b []byte) string {
	esc := false
	for _, c := range b {
		if c == '\\' || c == 0 {
			esc = true
			break
		}
	}
	if !esc {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b))
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c == 0 {
			continue
		}
		if c != '\\' {
			sb.WriteByte(c)
			continue
		}
		i++
		if i >= len(b) {
			break
		}
		switch c = b[i]; c {
		case 'n':
			sb.WriteByte('\n')
		case 't':
			sb.WriteByte('\t')
		case 'r':
			sb.WriteByte('\r')
		case 'b', 'f', 'v':
			sb.WriteByte(' ')
		case '0':
			sb.WriteByte(' ')
		case '\n':
			// line continuation
		case '\r':
			if i+1 < len(b) && b[i+1] == '\n' {
				i++
			}
		case 'x':
			if i+2 < len(b) {
				if n, err := strconv.ParseUint(string(b[i+1:i+3]), 16, 8); err == nil {
					writeRune(&sb, rune(n))
					i += 2
					continue
				}
			}
			sb.WriteByte('x')
		case 'u':
			if i+1 < len(b) && b[i+1] == '{' {
				j := i + 2
				for j < len(b) && j < i+10 && b[j] != '}' {
					j++
				}
				if j < len(b) && b[j] == '}' {
					if n, err := strconv.ParseUint(string(b[i+2:j]), 16, 32); err == nil {
						writeRune(&sb, rune(n))
						i = j
						continue
					}
				}
			} else if i+4 < len(b) {
				if n, err := strconv.ParseUint(string(b[i+1:i+5]), 16, 16); err == nil {
					writeRune(&sb, rune(n))
					i += 4
					continue
				}
			}
			sb.WriteByte('u')
		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

func writeRune(sb *strings.Builder, r rune) {
	if r == 0 {
		return
	}
	sb.WriteRune(r)
}
