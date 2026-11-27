package jsx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// Tier A: a hand-written scanner over the raw bytes.
//
// The tdewolff lexer is not used here because it stops at the first lexical
// error and cannot tell a regular expression from a division without parser
// state. This scanner never stops: an unterminated string or regex is
// treated as an ordinary character and scanning resumes right after it. The
// work spent on such failed look-aheads is charged to a budget proportional
// to the input, so the scan stays linear on adversarial input.

const (
	maxLiteralLen    = maxURLLen
	maxTemplateDepth = 64
)

// tierA scans src and adds string-literal and source-map candidates to c.
// It returns a non-empty message only when it had to recover from a panic.
var commentURLRe = regexp.MustCompile(`https?://[^\s"'<>\\^` + "`" + `{}|]+`)

func tierA(src []byte, e *env, c *collector) (errMsg string) {
	defer func() {
		if r := recover(); r != nil {
			errMsg = "string scan: " + firstLine(fmt.Sprint(r))
		}
	}()
	s := scanner{src: src, budget: 4*len(src) + 4096}
	// Bundles repeat the same literals many times; classify each once.
	seen := make(map[string]struct{})
	s.onLit = func(v string) {
		if _, dup := seen[v]; dup {
			return
		}
		if len(seen) < maxCandidates {
			seen[v] = struct{}{}
		}
		e.addString(c, v)
	}
	s.onComment = func(body []byte) {
		// Developers leave full URLs in comments: old endpoints, staging
		// hosts, documentation links.
		if bytes.Contains(body, []byte("://")) {
			for _, m := range commentURLRe.FindAll(body, 50) {
				s.onLit(strings.TrimRight(string(m), ".,;:!?)'\""))
			}
		}
		if u, ok := sourceMapURL(body); ok {
			if abs, ok := resolve(e.script, u); ok {
				c.add(cand{Candidate: discover.Candidate{
					URL: abs, Kind: discover.KindSourceMap, Tag: "sourceMappingURL", Conf: discover.Declared,
				}})
			}
		}
	}
	restart := s.run(0)
	if restart >= 0 {
		// A template literal was still open at EOF. Its opening backtick was
		// most likely not a template at all (broken input, an undetected
		// regex); rescan from just after it with templates disabled.
		// Literals reported twice are deduplicated by the collector.
		s.noTemplates = true
		s.run(restart)
	}
	return ""
}

type tmplState struct {
	start     int    // offset of the opening backtick
	buf       []byte // decoded value so far, holes in the internal encoding
	depth     int    // open braces inside the current ${ }
	exprStart int    // offset after the current ${
	dead      bool   // too long to be a URL; still scanned, never reported
}

type scanner struct {
	src         []byte
	budget      int
	noTemplates bool
	stack       []tmplState
	onLit       func(string)
	onComment   func([]byte)
}

// run scans from offset i to the end. It returns -1, or the offset to
// restart from when a template literal was left open.
func (s *scanner) run(i int) int {
	src := s.src
	n := len(src)
	s.stack = s.stack[:0]
	regexOK := true // would a '/' here start a regular expression?
	for i < n {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '/':
			if i+1 < n && src[i+1] == '/' {
				end := i + 2
				if j := bytes.IndexByte(src[end:], '\n'); j >= 0 {
					end += j
				} else {
					end = n
				}
				s.onComment(src[i+2 : end])
				i = end
				continue
			}
			if i+1 < n && src[i+1] == '*' {
				end := n
				body := src[i+2:]
				if j := bytes.Index(body, []byte("*/")); j >= 0 {
					end = i + 2 + j + 2
					body = body[:j]
				}
				s.onComment(body)
				i = end
				continue
			}
			// "</" is a closing tag in HTML or JSX input, never a regex.
			if regexOK && !(i > 0 && src[i-1] == '<') {
				if end, ok := s.regex(i); ok {
					i = end
					regexOK = false
					continue
				}
			}
			i++
			regexOK = true
		case c == '"' || c == '\'':
			end, ok := s.str(i)
			if !ok {
				i++
				regexOK = true
				continue
			}
			s.literal(src[i+1 : end-1])
			i = end
			regexOK = false
		case c == '`':
			if s.noTemplates || len(s.stack) >= maxTemplateDepth {
				i++
				regexOK = true
				continue
			}
			s.stack = append(s.stack, tmplState{start: i})
			var done bool
			i, done = s.template(i + 1)
			regexOK = !done
		case c == '{':
			if k := len(s.stack); k > 0 {
				s.stack[k-1].depth++
			}
			i++
			regexOK = true
		case c == '}':
			if k := len(s.stack); k > 0 {
				t := &s.stack[k-1]
				if t.depth == 0 {
					if !t.dead {
						t.buf = append(t.buf, hole(exprName(src[t.exprStart:i]))...)
					}
					var done bool
					i, done = s.template(i + 1)
					regexOK = !done
					continue
				}
				t.depth--
			}
			i++
			regexOK = true
		case c == ')' || c == ']':
			i++
			regexOK = false
		case (c == '+' || c == '-') && i+1 < n && src[i+1] == c:
			i += 2 // ++ and -- keep the state: a++ / 2 is a division
		case c >= '0' && c <= '9':
			i++
			for i < n && (isIdentByte(src[i]) || src[i] == '.') {
				i++
			}
			regexOK = false
		case isIdentByte(c):
			j := i + 1
			for j < n && isIdentByte(src[j]) {
				j++
			}
			regexOK = regexKeyword(src[i:j])
			i = j
		default:
			i++
			regexOK = true
		}
	}
	if len(s.stack) > 0 {
		return s.stack[0].start + 1
	}
	return -1
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// regexKeyword reports whether a '/' after this word starts a regex.
func regexKeyword(w []byte) bool {
	switch string(w) {
	case "return", "typeof", "instanceof", "in", "of", "new", "delete", "void", "throw", "case", "do", "else", "yield", "await":
		return true
	}
	return false
}

// str scans the quoted string starting at i and returns the offset after the
// closing quote. A raw newline or EOF before the closing quote fails.
func (s *scanner) str(i int) (int, bool) {
	if s.budget <= 0 {
		return 0, false
	}
	src := s.src
	q := src[i]
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case q:
			return j + 1, true
		case '\\':
			j++
		case '\n':
			s.budget -= j - i
			return 0, false
		}
	}
	s.budget -= len(src) - i
	return 0, false
}

// regex scans the regular expression literal starting at i.
func (s *scanner) regex(i int) (int, bool) {
	if s.budget <= 0 {
		return 0, false
	}
	src := s.src
	class := false
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			j++
		case '[':
			class = true
		case ']':
			class = false
		case '/':
			if !class {
				j++
				for j < len(src) && src[j] >= 'a' && src[j] <= 'z' {
					j++
				}
				return j, true
			}
		case '\n', '\r':
			s.budget -= j - i
			return 0, false
		}
	}
	s.budget -= len(src) - i
	return 0, false
}

// template consumes the static text of the innermost open template literal
// starting at i. It returns the offset to continue from and whether the
// literal was closed (false means a ${ substitution was entered, or EOF).
func (s *scanner) template(i int) (int, bool) {
	src := s.src
	t := &s.stack[len(s.stack)-1]
	start := i
	flush := func(end int) {
		if t.dead {
			return
		}
		if len(t.buf)+end-start > maxLiteralLen {
			t.dead, t.buf = true, nil
			return
		}
		chunk := src[start:end]
		if bytes.IndexByte(chunk, '\\') >= 0 || bytes.IndexByte(chunk, 0) >= 0 {
			t.buf = append(t.buf, unquoteJS(chunk)...)
		} else {
			t.buf = append(t.buf, chunk...)
		}
	}
	for i < len(src) {
		switch src[i] {
		case '\\':
			i += 2
			continue
		case '`':
			flush(i)
			if !t.dead && len(t.buf) >= 2 {
				s.onLit(string(t.buf))
			}
			s.stack = s.stack[:len(s.stack)-1]
			return i + 1, true
		case '$':
			if i+1 < len(src) && src[i+1] == '{' {
				flush(i)
				t.depth = 0
				t.exprStart = i + 2
				return i + 2, false
			}
		}
		i++
	}
	return len(src), false
}

// literal reports the body of a quoted string when it could be a URL.
func (s *scanner) literal(body []byte) {
	if len(body) < 2 || len(body) > maxLiteralLen {
		return
	}
	if len(body) > 20 && (body[0] == '{' || body[0] == '[') {
		// JSON kept in a string, as JSON.parse('...') state is written:
		// its string values are literals like any other.
		if s.jsonLiteral(unquoteJS(body)) {
			return
		}
	}
	if len(body) > 20 {
		// A GraphQL document is the one kind of string with spaces that is
		// of interest.
		switch t := bytes.TrimLeft(body, " \\ntr\t"); {
		case bytes.HasPrefix(t, []byte("query")), bytes.HasPrefix(t, []byte("mutation")), bytes.HasPrefix(t, []byte("subscription")):
			if bytes.IndexByte(t, '{') > 0 {
				s.onLit(unquoteJS(body))
				return
			}
		}
	}
	// Cheap pre-filter: everything classify accepts contains a slash or a dot.
	slashOrDot, escaped := false, false
	for _, c := range body {
		switch c {
		case '/', '.':
			slashOrDot = true
		case '\\':
			escaped = true
		case ' ':
			return
		}
	}
	if !slashOrDot && !escaped {
		return
	}
	v := unquoteJS(body)
	if !slashOrDot && !strings.ContainsAny(v, "/.") {
		// Escaped slashes ("\u002Fapi\u002Fv1", as serializers write
		// them to keep "</script>" out of a page) are slashes too.
		return
	}
	s.onLit(v)
}

// exprName derives a placeholder name from the source text of a template
// substitution: the last identifier of a simple member chain, else "expr".
func exprName(b []byte) string {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || len(b) > 80 {
		return "expr"
	}
	last := 0
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c == '.':
			last = i + 1
		case c == '?' && i+1 < len(b) && b[i+1] == '.':
		case c < 0x80 && isIdentByte(c):
		default:
			return "expr"
		}
	}
	name := string(b[last:])
	if name == "" || name[0] >= '0' && name[0] <= '9' {
		return "expr"
	}
	return name
}

// sourceMapURL extracts the URL from the body of a "# sourceMappingURL="
// comment (the legacy "@" form is accepted too). data: URLs are ignored.
func sourceMapURL(body []byte) (string, bool) {
	if len(body) < 20 || len(body) > 8192 || body[0] != '#' && body[0] != '@' {
		return "", false
	}
	rest := strings.TrimLeft(string(body[1:]), " \t")
	const key = "sourceMappingURL="
	if !strings.HasPrefix(rest, key) {
		return "", false
	}
	u := strings.TrimSpace(rest[len(key):])
	if i := strings.IndexAny(u, " \t\r\n"); i >= 0 {
		u = u[:i]
	}
	if u == "" || strings.HasPrefix(u, "data:") {
		return "", false
	}
	return u, true
}

// jsonLiteral hands the string values of a JSON document held in a string
// literal to the scanner. It reports whether the literal was JSON.
func (s *scanner) jsonLiteral(v string) bool {
	var doc any
	if json.Unmarshal([]byte(v), &doc) != nil {
		return false
	}
	n := 0
	var walk func(x any)
	walk = func(x any) {
		if n > 2000 {
			return
		}
		switch t := x.(type) {
		case string:
			n++
			if len(t) >= 2 && len(t) <= maxLiteralLen && strings.ContainsAny(t, "/.") && !strings.Contains(t, " ") {
				s.onLit(t)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(doc)
	return true
}
