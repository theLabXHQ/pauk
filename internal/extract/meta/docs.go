package meta

import (
	"go.yaml.in/yaml/v3"

	"bytes"
	"compress/gzip"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// Gunzip returns the decompressed form of body when it is a gzip stream
// (sitemaps are often served as .xml.gz without a Content-Encoding header).
// At most max bytes are produced. ok is false when body is not gzip.
func Gunzip(body []byte, max int64) (out []byte, ok bool) {
	if len(body) < 3 || body[0] != 0x1f || body[1] != 0x8b {
		return nil, false
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	out, _ = io.ReadAll(io.LimitReader(zr, max))
	return out, len(out) > 0
}

// xmlURLAttrs are attribute names that hold URLs in feeds and service
// descriptions (Atom, RSS, OPML, OpenSearch, WSDL, WADL).
var xmlURLAttrs = map[string]bool{
	"href": true, "src": true, "url": true, "xmlurl": true, "htmlurl": true, "location": true,
	"schemalocation": true, "template": true, "base": true, "action": true,
}

// XMLLinks reads the URLs of an XML document that is not a sitemap: element
// text that is a URL (RSS <link>, <guid>, <comments>) and URL-valued
// attributes (Atom <link href>, enclosures, WSDL addresses).
func XMLLinks(body []byte, base *url.URL, max int) []discover.Candidate {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	var out []discover.Candidate
	seen := map[string]bool{}
	add := func(ref, tag, attr string) {
		ref = strings.TrimSpace(ref)
		if ref == "" || len(ref) > 2048 || strings.ContainsAny(ref, " \t\n<>\"") {
			return
		}
		u, ok := resolve(base, ref)
		if !ok || seen[u] {
			return
		}
		seen[u] = true
		out = append(out, discover.Candidate{URL: u, Kind: discover.KindLink, Source: "xml", Tag: tag, Attr: attr, Conf: discover.Declared})
	}
	cur := ""
	// WADL nests resource paths under a base; OData's $metadata names
	// entity sets relative to the service root.
	var wadl []string
	edmx := false
	attr := func(t xml.StartElement, name string) string {
		for _, a := range t.Attr {
			if strings.EqualFold(a.Name.Local, name) {
				return strings.TrimSpace(a.Value)
			}
		}
		return ""
	}
	emit := func(ref, tag string) {
		if len(out) >= max || ref == "" {
			return
		}
		if strings.ContainsAny(ref, "{}") {
			out = append(out, discover.Candidate{URL: ref, Kind: discover.KindAPI, Source: "xml", Tag: tag, Conf: discover.Declared, Template: true})
			return
		}
		if !seen[ref] {
			seen[ref] = true
			out = append(out, discover.Candidate{URL: ref, Kind: discover.KindAPI, Source: "xml", Tag: tag, Conf: discover.Declared})
		}
	}
	for len(out) < max {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			cur = strings.ToLower(t.Name.Local)
			switch cur {
			case "edmx":
				edmx = true
			case "entityset", "singleton", "functionimport", "actionimport":
				if n := attr(t, "Name"); edmx && n != "" && base != nil {
					root := strings.TrimSuffix(strings.SplitN(base.String(), "$metadata", 2)[0], "/")
					emit(root+"/"+url.PathEscape(n), "odata")
				}
			case "resources":
				if b := attr(t, "base"); b != "" {
					if u, ok := resolve(base, b); ok {
						wadl = append(wadl[:0], strings.TrimSuffix(u, "/"))
					}
				}
			case "resource":
				if len(wadl) > 0 {
					p := strings.Trim(attr(t, "path"), "/")
					next := wadl[len(wadl)-1]
					if p != "" {
						next += "/" + p
						emit(next, "wadl")
					}
					wadl = append(wadl, next)
				}
			}
			for _, a := range t.Attr {
				if xmlURLAttrs[strings.ToLower(a.Name.Local)] {
					if !strings.ContainsAny(a.Value, "{}") {
						add(a.Value, cur, strings.ToLower(a.Name.Local))
					} else if v := strings.TrimSpace(a.Value); len(out) < max && (strings.HasPrefix(v, "http") || strings.HasPrefix(v, "/")) {
						// An OpenSearch template: reported as a template;
						// the engine fills placeholders in its query.
						out = append(out, discover.Candidate{URL: v, Kind: discover.KindLink, Source: "xml", Tag: cur, Attr: strings.ToLower(a.Name.Local), Conf: discover.Declared, Template: true})
					}
				}
			}
		case xml.EndElement:
			cur = ""
			if strings.EqualFold(t.Name.Local, "resource") && len(wadl) > 1 {
				wadl = wadl[:len(wadl)-1]
			}
		case xml.CharData:
			s := strings.TrimSpace(string(t))
			// Element text counts only when all of it is one absolute URL,
			// or a root-relative path in an element named like a link.
			if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
				add(s, cur, "")
			} else if strings.HasPrefix(s, "/") && (cur == "link" || cur == "url" || cur == "loc" || cur == "guid" || cur == "comments") {
				add(s, cur, "")
			}
		}
	}
	return out
}

var mdLinkRe = regexp.MustCompile(`\]\(([^()\s]{1,512})(?:\s+"[^"]*")?\)`)

var textURL = regexp.MustCompile(`https?://[^\s<>"'\x60\\^{}|]+`)

// TextURLs reads absolute URLs from plain text (security.txt, a sitemap in
// text form, a README), and lines that consist of one root-relative path.
// prosePath is a root-relative path of two or more segments that stands
// alone in text.
var prosePath = regexp.MustCompile(`(?:^|[\s(\['"])(/[A-Za-z0-9_~.-]{2,64}(?:/[A-Za-z0-9_~.%-]{1,64}){1,8}/?)(?:[\s.,;:!?)\]'"]|$)`)

func TextURLs(body []byte, base *url.URL, max int) []discover.Candidate {
	var out []discover.Candidate
	seen := map[string]bool{}
	add := func(ref string, conf discover.Confidence) {
		ref = strings.TrimRight(ref, ".,;:!?)]}")
		u, ok := resolve(base, ref)
		if !ok || seen[u] || len(out) >= max {
			return
		}
		seen[u] = true
		out = append(out, discover.Candidate{URL: u, Kind: discover.KindLink, Source: "text", Conf: conf})
	}
	for _, m := range textURL.FindAll(body, max) {
		add(string(m), discover.Declared)
	}
	for _, line := range bytes.Split(body, []byte("\n")) {
		l := strings.TrimSpace(string(line))
		if len(l) > 1 && len(l) < 512 && l[0] == '/' && l[1] != '/' && l[1] != '*' && !strings.ContainsAny(l, " \t<>\"") {
			add(l, discover.Inferred)
		}
	}
	// Markdown links, as in llms.txt and READMEs: [title](/path), relative
	// ones included.
	for _, m := range mdLinkRe.FindAllSubmatch(body, max) {
		if r := string(m[1]); !strings.HasPrefix(r, "#") && !strings.Contains(r, ":") || strings.HasPrefix(r, "http") {
			add(r, discover.Declared)
		}
	}
	// A path in a sentence: "Sign in at /admin/x and retry." At least two
	// segments, so that a lone "/" or "/s" in prose is not taken.
	for _, m := range prosePath.FindAllSubmatch(body, max) {
		add(string(m[1]), discover.Inferred)
	}
	return out
}

// LooksLikeOpenAPI reports whether a JSON document is an OpenAPI 3 or
// Swagger 2 description.
func LooksLikeOpenAPI(body []byte) bool {
	head := body
	if len(head) > 4096 {
		head = head[:4096]
	}
	return (bytes.Contains(head, []byte(`"openapi"`)) || bytes.Contains(head, []byte(`"swagger"`))) && bytes.Contains(body, []byte(`"paths"`))
}

var httpMethods = map[string]bool{"get": true, "put": true, "post": true, "delete": true, "options": true, "head": true, "patch": true, "trace": true}

// OpenAPI reads the operations of an OpenAPI 3 or Swagger 2 document: one
// candidate per path and method, under the document's server or base path.
// Paths with {parameters} become templates. Query and header parameter names
// and the top-level keys of a JSON request body are attached.
func OpenAPI(body []byte, docURL *url.URL, max int) []discover.Candidate {
	var doc struct {
		Servers []struct {
			URL string `json:"url"`
		} `json:"servers"`
		Host     string                                `json:"host"`
		BasePath string                                `json:"basePath"`
		Schemes  []string                              `json:"schemes"`
		Paths    map[string]map[string]json.RawMessage `json:"paths"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Paths) == 0 {
		return nil
	}
	// The base every path is appended to.
	var bases []string
	for _, s := range doc.Servers {
		if s.URL != "" && !strings.ContainsAny(s.URL, "{}") && len(bases) < 4 {
			bases = append(bases, s.URL)
		}
	}
	if len(bases) == 0 {
		b := doc.BasePath
		if doc.Host != "" {
			scheme := docURL.Scheme
			if len(doc.Schemes) > 0 {
				scheme = doc.Schemes[0]
				for _, s := range doc.Schemes {
					if s == docURL.Scheme {
						scheme = s
					}
				}
			}
			b = scheme + "://" + doc.Host + doc.BasePath
		}
		bases = []string{b}
	}
	type param struct {
		Name string `json:"name"`
		In   string `json:"in"`
	}
	type operation struct {
		Parameters  []param `json:"parameters"`
		RequestBody struct {
			Content map[string]struct {
				Schema struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"schema"`
			} `json:"content"`
		} `json:"requestBody"`
	}
	paths := make([]string, 0, len(doc.Paths))
	for p := range doc.Paths {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var out []discover.Candidate
	for _, base := range bases {
		if base == "" {
			base = "/" // no server and no base path: the paths hang off the origin
		}
		bu, err := docURL.Parse(base)
		if err != nil || (bu.Scheme != "http" && bu.Scheme != "https") {
			continue
		}
		root := strings.TrimSuffix(bu.Scheme+"://"+bu.Host+bu.EscapedPath(), "/")
		for _, p := range paths {
			if !strings.HasPrefix(p, "/") || len(p) > 1024 {
				continue
			}
			var shared []param
			if raw, ok := doc.Paths[p]["parameters"]; ok {
				json.Unmarshal(raw, &shared)
			}
			methods := make([]string, 0, 4)
			for m := range doc.Paths[p] {
				if httpMethods[strings.ToLower(m)] {
					methods = append(methods, m)
				}
			}
			sort.Strings(methods)
			for _, m := range methods {
				if len(out) >= max {
					return out
				}
				var op operation
				json.Unmarshal(doc.Paths[p][m], &op)
				c := discover.Candidate{URL: root + p, Method: strings.ToUpper(m), Kind: discover.KindAPI, Source: "openapi",
					Tag: "path", Conf: discover.Declared, Template: strings.Contains(p, "{")}
				if c.Method == "GET" {
					c.Method = ""
				}
				var query []string
				for _, pr := range append(shared, op.Parameters...) {
					switch pr.In {
					case "query":
						query = append(query, pr.Name)
					case "header":
						c.HeaderNames = append(c.HeaderNames, pr.Name)
					}
				}
				for _, body := range op.RequestBody.Content {
					for k := range body.Schema.Properties {
						c.BodyKeys = append(c.BodyKeys, k)
					}
					break
				}
				sort.Strings(c.BodyKeys)
				// A GET with query parameters is requested without them: the
				// names are reported, values are not invented.
				if len(query) > 0 && c.Method != "" {
					c.BodyKeys = append(c.BodyKeys, query...)
				}
				out = append(out, c)
			}
		}
	}
	return out
}

// EmbeddedOpenAPI finds an API description embedded in a script, as the
// widely used Swagger UI middleware writes it ("swaggerDoc": {...} inside
// swagger-ui-init.js), and returns it as a JSON document, or nil.
func EmbeddedOpenAPI(js []byte) []byte {
	i := bytes.Index(js, []byte(`"swaggerDoc"`))
	if i < 0 {
		return nil
	}
	rest := js[i+len(`"swaggerDoc"`):]
	j := bytes.IndexByte(rest, '{')
	if j < 0 || j > 8 {
		return nil
	}
	rest = rest[j:]
	depth, inStr, esc := 0, false, false
	for k, c := range rest {
		switch {
		case esc:
			esc = false
		case inStr:
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
		case c == '"':
			inStr = true
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				doc := rest[:k+1]
				if LooksLikeOpenAPI(doc) {
					return doc
				}
				return nil
			}
		}
	}
	return nil
}

// YAMLOpenAPI converts an OpenAPI or Swagger description written in YAML to
// the JSON form OpenAPI reads. ok is false when the document is not one.
func YAMLOpenAPI(body []byte) (doc []byte, ok bool) {
	head := body
	if len(head) > 4096 {
		head = head[:4096]
	}
	if !(bytes.Contains(head, []byte("openapi")) || bytes.Contains(head, []byte("swagger"))) || !bytes.Contains(body, []byte("paths")) {
		return nil, false
	}
	if len(body) > maxYAML || bytes.Count(body, []byte{','})+bytes.Count(body, []byte{'\n'}) > maxYAMLNodes {
		return nil, false // more values than a description has; parsing alone would cost
	}
	// Decoded into nodes, which is linear, and turned into maps here:
	// go-yaml's own decoding into maps checks for duplicate keys in time
	// quadratic in a mapping's size (3,000 keys took 4 s).
	yamlSem <- struct{}{}
	defer func() { <-yamlSem }()
	var root yaml.Node
	if err := yaml.Unmarshal(body, &root); err != nil {
		return nil, false
	}
	budget := maxYAMLNodes
	v, ok := nodeValue(&root, &budget, 0)
	if !ok {
		return nil, false
	}
	m, isMap := v.(map[string]any)
	if !isMap || m["paths"] == nil || (m["openapi"] == nil && m["swagger"] == nil) {
		return nil, false
	}
	doc, err := json.Marshal(v)
	return doc, err == nil
}

// Bounds on a YAML description: its size, the values it may expand to
// (aliases included) and its nesting. One is parsed at a time.
const (
	maxYAML      = 4 << 20
	maxYAMLNodes = 400_000
	maxYAMLDepth = 200
)

var yamlSem = make(chan struct{}, 1)

// nodeValue turns a YAML node into the values JSON encodes, spending one
// unit of budget per node visited, so that aliases cannot multiply work.
func nodeValue(n *yaml.Node, budget *int, depth int) (any, bool) {
	*budget--
	if *budget < 0 || depth > maxYAMLDepth || n == nil {
		return nil, false
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, true
		}
		return nodeValue(n.Content[0], budget, depth+1)
	case yaml.AliasNode:
		return nodeValue(n.Alias, budget, depth+1)
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind == yaml.ScalarNode && k.Tag == "!!merge" {
				continue // "<<" merge keys add nothing a URL comes from
			}
			x, ok := nodeValue(v, budget, depth+1)
			if !ok {
				return nil, false
			}
			m[k.Value] = x // a repeated key: the last one wins
		}
		return m, true
	case yaml.SequenceNode:
		a := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			x, ok := nodeValue(c, budget, depth+1)
			if !ok {
				return nil, false
			}
			a = append(a, x)
		}
		return a, true
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!int", "!!float", "!!bool", "!!null":
			var x any
			if n.Decode(&x) == nil {
				return x, true
			}
		}
		return n.Value, true
	}
	return nil, true
}
