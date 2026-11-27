package jsx

import (
	"regexp"
	"strings"

	"github.com/tdewolff/parse/v2/js"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// GraphQL documents are written in code as string or template literals:
//
//	gql`query Orders($first: Int) { orders(first: $first) { id } }`
//
// The operation type, its name and the top-level fields it selects are what
// a tester needs to know the API by; they are reported as candidates of kind
// graphql. The candidate URL is not a location: it is "graphql:" followed by
// the type and the name, which keeps one operation one record.

var gqlOpRe = regexp.MustCompile(`(?m)^[\s,]*(query|mutation|subscription)\b[ \t]*([A-Za-z_][A-Za-z0-9_]*)?[ \t\r\n]*(\([^)]{0,1000}\))?[^{}"']{0,200}\{`)

// graphqlOps returns the operations of a GraphQL document, or nil when v is
// not one.
func graphqlOps(v string) []discover.Candidate {
	if len(v) < 12 || len(v) > 64<<10 || strings.IndexByte(v, '{') < 0 {
		return nil
	}
	// Cheap rejection before the regular expression.
	if !strings.Contains(v, "query") && !strings.Contains(v, "mutation") && !strings.Contains(v, "subscription") {
		return nil
	}
	var out []discover.Candidate
	for _, m := range gqlOpRe.FindAllStringSubmatchIndex(v, 20) {
		typ := v[m[2]:m[3]]
		name := ""
		if m[4] >= 0 {
			name = v[m[4]:m[5]]
		}
		fields, ok := gqlFields(v[m[1]:])
		if !ok || len(fields) == 0 {
			continue
		}
		var vars []string
		if m[6] >= 0 {
			for _, part := range strings.Split(v[m[6]+1:m[7]-1], "$")[1:] {
				if i := strings.IndexAny(part, ": \t\r\n,)"); i > 0 {
					vars = append(vars, part[:i])
				}
			}
		}
		id := name
		if id == "" {
			id = strings.Join(fields, ",")
		}
		out = append(out, discover.Candidate{
			URL: "graphql:" + typ + ":" + id, Kind: discover.KindGraphQL, Tag: typ, Attr: name,
			Conf: discover.Declared, BodyKeys: fields, HeaderNames: vars,
		})
	}
	return out
}

// gqlFields reads the names of the fields selected at the top level of a
// selection set whose opening brace has just been consumed. ok is false
// when the text does not look like a selection set.
func gqlFields(s string) (fields []string, ok bool) {
	depth, paren := 1, 0
	i := 0
	for i < len(s) && depth > 0 {
		c := s[i]
		switch {
		case c == '{':
			depth++
			i++
		case c == '}':
			depth--
			i++
		case c == '(':
			paren++
			i++
		case c == ')':
			paren--
			i++
		case c == '"':
			// A string argument.
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' {
					i++
				}
				i++
			}
			i++
		case c == '#':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case depth == 1 && paren == 0 && (c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'):
			j := i
			for j < len(s) && (s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
				j++
			}
			name := s[i:j]
			k := j
			for k < len(s) && (s[k] == ' ' || s[k] == '\t') {
				k++
			}
			if k < len(s) && s[k] == ':' {
				// alias: field
				i = k + 1
				continue
			}
			if name != "on" && name != "__typename" && len(fields) < 40 {
				fields = append(fields, name)
			}
			i = j
		case c == '@' || strings.HasPrefix(s[i:], "..."):
			// A directive (@client, @include(...)) or a fragment spread
			// (...Fields): a name that is not a field. An inline fragment
			// (... on Type) keeps its fields one level down.
			if c == '@' {
				i++
			} else {
				i += 3
				for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
					i++
				}
				if strings.HasPrefix(s[i:], "on") && (i+2 == len(s) || !gqlName(s[i+2])) {
					// ... on Type: the type condition is skipped too.
					i += 2
					for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
						i++
					}
				}
			}
			for i < len(s) && gqlName(s[i]) {
				i++
			}
		case c == '.' || c == '$' || c == ',' || c == ':' || c == '!' || c == '[' || c == ']' || c == '=' || c == '-' ||
			c == ' ' || c == '\t' || c == '\r' || c == '\n' || c >= '0' && c <= '9' || c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			i++
		case c == 0:
			// An interpolated fragment or value: NUL name NUL.
			if j := strings.IndexByte(s[i+1:], 0); j >= 0 {
				i += j + 2
			} else {
				i++
			}
		default:
			return nil, false // not GraphQL punctuation: ordinary prose or code
		}
		if i > 16<<10 {
			return nil, false
		}
	}
	return fields, depth == 0 && paren == 0
}

func gqlName(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// gqlObject recognises an operation in the pre-parsed form build tools emit
// in place of the document text:
//
//	{kind:"OperationDefinition", operation:"query", name:{kind:"Name",value:"Orders"},
//	 selectionSet:{kind:"SelectionSet", selections:[{kind:"Field", name:{kind:"Name",value:"orders"}}]}}
func (a *analyzer) gqlObject(o *js.ObjectExpr) {
	if len(o.List) < 3 || len(o.List) > 12 {
		return
	}
	kind := objProp(o, "kind")
	if kind == nil {
		return
	}
	defer a.guard()
	if k, ok := a.exact(kind); !ok || k != "OperationDefinition" {
		return
	}
	typ, ok := a.exact(objProp(o, "operation"))
	if !ok || (typ != "query" && typ != "mutation" && typ != "subscription") {
		return
	}
	nameOf := func(e js.IExpr) string {
		if no := a.obj(e); no != nil {
			if v, ok := a.exact(objProp(no, "value")); ok {
				return v
			}
		}
		return ""
	}
	name := nameOf(objProp(o, "name"))
	var fields []string
	if ss := a.obj(objProp(o, "selectionSet")); ss != nil {
		if arr := a.arr(objProp(ss, "selections")); arr != nil {
			for i := range arr.List {
				if i >= 40 {
					break
				}
				if fo := a.obj(arr.List[i].Value); fo != nil {
					if f := nameOf(objProp(fo, "name")); f != "" && f != "__typename" {
						fields = append(fields, f)
					}
				}
			}
		}
	}
	if name == "" && len(fields) == 0 {
		return
	}
	id := name
	if id == "" {
		id = strings.Join(fields, ",")
	}
	a.c.add(cand{Candidate: discover.Candidate{
		URL: "graphql:" + typ + ":" + id, Kind: discover.KindGraphQL, Tag: typ, Attr: name,
		Conf: discover.Declared, BodyKeys: fields,
	}})
}
