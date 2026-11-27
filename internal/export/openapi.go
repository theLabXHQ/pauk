package export

import (
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/theLabXHQ/pauk/internal/output"
)

// OpenAPI collects the API-like surface a crawl observed and writes it as an
// OpenAPI 3.0 document. It describes what was seen, not what the server
// implements: parameter types are guesses from observed values, and request
// bodies list only the keys that appeared in code or in the browser.
//
// Observe must be called from one goroutine.
type OpenAPI struct {
	All bool // include plain pages too, not only API-like endpoints
	// crawled are the hosts the crawl fetched from. Templates and stated
	// methods are also emitted for other hosts (a script's call to a
	// third-party service); those are not this target's surface.
	crawled map[string]bool
	ops     map[string]*oaOp // host + "\x00" + path + "\x00" + method
}

type oaOp struct {
	host, path, method string
	pathParams         []oaParam
	query              map[string]bool
	headers            map[string]bool
	bodyKeys           map[string]bool
	bodyType           string
	fields             map[string]string // form field -> input type
	statuses           map[int]string    // status -> content type
	sources            map[string]bool
	confidence         string
	requested          bool
}

type oaParam struct{ name, typ, format string }

// NewOpenAPI returns an empty collector.
func NewOpenAPI() *OpenAPI {
	return &OpenAPI{crawled: map[string]bool{}, ops: map[string]*oaOp{}}
}

var boringHeaders = map[string]bool{
	"accept": true, "accept-encoding": true, "accept-language": true, "user-agent": true, "referer": true,
	"origin": true, "content-type": true, "content-length": true, "cookie": true, "host": true,
	"connection": true, "cache-control": true, "pragma": true, "upgrade-insecure-requests": true, "dnt": true,
}

// Observe considers one output record.
func (o *OpenAPI) Observe(r *output.Record) {
	var method string
	switch r.Type {
	case "form":
		if r.Form == nil {
			return
		}
		method = r.Form.Method
	case "url":
		switch r.Disposition {
		case output.Fetched:
			if h, _, _, ok := splitURL(r.URL); ok {
				o.crawled[h] = true
			}
			if r.Soft404 || r.Status == 404 || r.Status == 410 || r.Status == 0 {
				return
			}
			apiLike := r.Kind == "api" || strings.Contains(r.ContentType, "json") || strings.Contains(r.ContentType, "xml") && !strings.Contains(r.ContentType, "html")
			if !apiLike && !o.All {
				return
			}
		case output.Method, output.Template:
		case output.DepthLimit, output.Budget, output.ParamCap:
			if r.Kind != "api" {
				return
			}
		default:
			return
		}
		method = r.Method
	default:
		return
	}
	if notAPI(r) {
		return
	}
	if method == "" {
		method = "GET"
	}
	method = strings.ToLower(method)
	switch method {
	case "get", "put", "post", "delete", "options", "head", "patch", "trace":
	default:
		return
	}
	host, path, query, ok := splitURL(r.URL)
	if !ok {
		return
	}
	tpath, params := templatePath(path)
	key := host + "\x00" + tpath + "\x00" + method
	op := o.ops[key]
	if op == nil {
		op = &oaOp{host: host, path: tpath, method: method, pathParams: params,
			query: map[string]bool{}, headers: map[string]bool{}, bodyKeys: map[string]bool{},
			fields: map[string]string{}, statuses: map[int]string{}, sources: map[string]bool{}}
		o.ops[key] = op
	}
	for _, kv := range strings.Split(query, "&") {
		if n, _, _ := strings.Cut(kv, "="); n != "" {
			op.query[n] = true
		}
	}
	for _, h := range r.HeaderNames {
		if l := strings.ToLower(h); !boringHeaders[l] && !strings.HasPrefix(l, "sec-") && !strings.HasPrefix(l, ":") {
			op.headers[h] = true
		}
	}
	for _, k := range r.BodyKeys {
		op.bodyKeys[k] = true
	}
	if r.Form != nil {
		op.bodyType = r.Form.Enctype
		for _, f := range r.Form.Fields {
			if f.Name != "" {
				op.fields[f.Name] = f.Type
			}
		}
	}
	if r.Status != 0 {
		op.statuses[r.Status] = r.ContentType
		op.requested = true
	}
	src := r.Source
	if r.Tag != "" {
		src += ":" + r.Tag
	}
	if src != "" {
		op.sources[src] = true
	}
	if confRank(r.Confidence) > confRank(op.confidence) {
		op.confidence = r.Confidence
	}
}

// notAPI reports whether r is a file of the site's front end (an image, a
// style sheet, a script, a source map), whatever its content type says: an
// SVG is served as XML and a source map as JSON.
func notAPI(r *output.Record) bool {
	switch r.Kind {
	case "resource", "script", "sourcemap", "style", "font", "image", "media":
		return true
	}
	ct := strings.ToLower(r.ContentType)
	return strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "font/") || strings.HasPrefix(ct, "audio/") ||
		strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "text/css") || strings.Contains(ct, "javascript")
}

func confRank(c string) int {
	switch c {
	case "observed":
		return 3
	case "declared":
		return 2
	case "inferred":
		return 1
	}
	return 0
}

// splitURL cuts an absolute URL without parsing it: template URLs hold
// {placeholders} that a strict parser would escape.
func splitURL(raw string) (host, path, query string, ok bool) {
	i := strings.Index(raw, "://")
	if i < 0 {
		return
	}
	rest := raw[i+3:]
	if j := strings.IndexByte(rest, '#'); j >= 0 {
		rest = rest[:j]
	}
	if j := strings.IndexByte(rest, '?'); j >= 0 {
		rest, query = rest[:j], rest[j+1:]
	}
	j := strings.IndexByte(rest, '/')
	if j < 0 {
		return raw[:i+3] + rest, "/", query, rest != ""
	}
	return raw[:i+3] + rest[:j], rest[j:], query, j > 0
}

// templatePath turns value-looking segments into OpenAPI path parameters.
func templatePath(p string) (string, []oaParam) {
	segs := strings.Split(p, "/")
	var params []oaParam
	used := map[string]int{}
	name := func(base string) string {
		used[base]++
		if used[base] > 1 {
			return base + strconv.Itoa(used[base])
		}
		return base
	}
	for i, s := range segs {
		if s == "" {
			continue
		}
		core, ext := s, ""
		if j := strings.LastIndexByte(s, '.'); j > 0 && len(s)-j <= 6 {
			core, ext = s[:j], s[j:]
		}
		var pr oaParam
		switch {
		case strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") && len(s) > 2:
			// A placeholder left by static JavaScript analysis.
			core, ext = s, ""
			n := strings.Map(func(r rune) rune {
				if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
					return r
				}
				return -1
			}, s)
			if n == "" {
				n = "param"
			}
			pr = oaParam{name(n), "string", ""}
		case strings.ContainsAny(s, "{}"):
			// Partly templated segment: one parameter for the whole segment.
			core, ext = s, ""
			pr = oaParam{name("param"), "string", ""}
		case isDigits(core):
			pr = oaParam{name("id"), "integer", ""}
		case isUUID(core):
			pr = oaParam{name("uuid"), "string", "uuid"}
		case len(core) == 10 && core[4] == '-' && core[7] == '-' && isDigits(core[:4]+core[5:7]+core[8:]):
			pr = oaParam{name("date"), "string", "date"}
		case len(core) >= 16 && isHex(core):
			pr = oaParam{name("hash"), "string", ""}
		default:
			continue
		}
		params = append(params, pr)
		segs[i] = "{" + pr.name + "}" + ext
	}
	return strings.Join(segs, "/"), params
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if s[i] != '-' {
				return false
			}
		} else if !isHex(s[i : i+1]) {
			return false
		}
	}
	return true
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Len returns the number of operations collected.
func (o *OpenAPI) Len() int { return len(o.kept()) }

// kept returns the keys of the operations to write, sorted: those on hosts
// the crawl fetched from (all of them when it fetched nothing).
func (o *OpenAPI) kept() []string {
	var keys []string
	for _, k := range sortedKeys(o.ops) {
		if len(o.crawled) == 0 || o.crawled[o.ops[k].host] {
			keys = append(keys, k)
		}
	}
	return keys
}

// Write emits the document as JSON. The host with the most operations is the
// document's server; operations on other hosts carry their own server.
func (o *OpenAPI) Write(w io.Writer, title, version string) error {
	keys := o.kept()
	count := map[string]int{}
	for _, k := range keys {
		count[o.ops[k].host]++
	}
	primary := ""
	for _, h := range sortedKeys(count) {
		if primary == "" || count[h] > count[primary] {
			primary = h
		}
	}
	paths := map[string]any{}
	for _, k := range keys {
		op := o.ops[k]
		pkey := op.path
		if op.host != primary {
			// Path keys must be unique in one document; a second host's
			// paths are kept apart by a server override on the path item.
			pkey = op.path
			if item, clash := paths[pkey].(map[string]any); clash {
				if sv, _ := item["x-pauk-host"].(string); sv != op.host {
					pkey = op.path + "#" + op.host
				}
			}
		}
		item, _ := paths[pkey].(map[string]any)
		if item == nil {
			item = map[string]any{}
			if op.host != primary {
				item["servers"] = []any{map[string]any{"url": op.host}}
				item["x-pauk-host"] = op.host
			}
			paths[pkey] = item
		} else if h, _ := item["x-pauk-host"].(string); h != op.host && !(h == "" && op.host == primary) {
			pkey = op.path + "#" + op.host
			item = map[string]any{"servers": []any{map[string]any{"url": op.host}}, "x-pauk-host": op.host}
			paths[pkey] = item
		}
		item[op.method] = op.document()
	}
	doc := map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       title,
			"version":     version,
			"description": "Generated by PAUK from a crawl. It lists what was observed, not what the server implements; types and bodies are incomplete.",
		},
		"paths": paths,
	}
	if primary != "" {
		doc["servers"] = []any{map[string]any{"url": primary}}
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

func (op *oaOp) document() map[string]any {
	params := []any{}
	for _, p := range op.pathParams {
		sch := map[string]any{"type": p.typ}
		if p.format != "" {
			sch["format"] = p.format
		}
		params = append(params, map[string]any{"name": p.name, "in": "path", "required": true, "schema": sch})
	}
	bodyless := op.method == "get" || op.method == "head" || op.method == "delete"
	query := map[string]bool{}
	for k := range op.query {
		query[k] = true
	}
	if bodyless {
		for k := range op.fields {
			query[k] = true
		}
	}
	for _, q := range sortedKeys(query) {
		params = append(params, map[string]any{"name": q, "in": "query", "schema": map[string]any{"type": "string"}})
	}
	for _, h := range sortedKeys(op.headers) {
		params = append(params, map[string]any{"name": h, "in": "header", "schema": map[string]any{"type": "string"}})
	}
	d := map[string]any{}
	if len(params) > 0 {
		d["parameters"] = params
	}
	if !bodyless && (len(op.bodyKeys) > 0 || len(op.fields) > 0) {
		props := map[string]any{}
		for k := range op.bodyKeys {
			props[k] = map[string]any{}
		}
		ct := "application/json"
		if len(op.fields) > 0 {
			ct = "application/x-www-form-urlencoded"
			if strings.Contains(op.bodyType, "multipart") {
				ct = "multipart/form-data"
			}
			for k, t := range op.fields {
				p := map[string]any{"type": "string"}
				switch t {
				case "number", "range":
					p["type"] = "number"
				case "checkbox":
					p["type"] = "boolean"
				case "file":
					p["format"] = "binary"
				case "password", "email", "date":
					p["format"] = t
				}
				props[k] = p
			}
		}
		d["requestBody"] = map[string]any{"content": map[string]any{ct: map[string]any{
			"schema": map[string]any{"type": "object", "properties": props}}}}
	}
	resp := map[string]any{}
	for st, ct := range op.statuses {
		r := map[string]any{"description": "observed"}
		if ct != "" {
			r["content"] = map[string]any{ct: map[string]any{}}
		}
		resp[strconv.Itoa(st)] = r
	}
	if len(resp) == 0 {
		resp["default"] = map[string]any{"description": "not requested by the crawler"}
	}
	d["responses"] = resp
	d["x-pauk"] = map[string]any{"sources": sortedKeys(op.sources), "confidence": op.confidence, "requested": op.requested}
	return d
}
