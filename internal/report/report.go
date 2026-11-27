// Package report turns a crawl's records into an attack-surface report:
// what a tester looks at first, with where each item was found.
package report

import (
	"fmt"
	"html"
	"io"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/theLabXHQ/pauk/internal/output"
)

// maxRows bounds each section; the totals still count everything.
const maxRows = 2000

// endpoint is one API-like URL and what is known about the request.
type endpoint struct {
	method, url, status, found string
	query, headers, body       []string
	hidden                     bool
}

type form struct {
	method, action, page string
	fields               []string
}

type param struct {
	name    string
	where   map[string]bool
	example string
	count   int
}

// Builder collects records. Observe is called from one goroutine (the
// output writer's tap); Write after the crawl.
type Builder struct {
	seeds     []string
	started   time.Time
	domains   map[string]bool // registrable domains of the seeds
	endpoints map[string]*endpoint
	templates map[string]string // template -> where found
	forms     map[string]*form
	graphql   map[string]string // "type name (fields)" -> where found
	realtime  map[string]string
	routes    map[string]bool
	files     map[string]string // interesting file -> why
	params    map[string]*param
	hosts     map[string]int  // in-scope host -> URLs listed
	related   map[string]bool // out-of-scope hosts under a target's domain
	external  map[string]int  // other hosts referenced
	pages     int
	prev      map[string]bool   // URLs of the previous run (--diff), or nil
	fresh     map[string]string // URLs not in the previous run -> where found
	mined     [][3]string       // endpoint, parameter, evidence (--params)
	queryPage map[string]bool   // pages answered 200 that carry a query string
}

// SetPrevious gives the URLs of an earlier run: those not among them are
// reported as new.
func (b *Builder) SetPrevious(urls map[string]bool) {
	b.prev = urls
	b.fresh = map[string]string{}
}

// New starts a report for the given target URLs.
func New(seeds []string) *Builder {
	b := &Builder{seeds: seeds, started: time.Now(), domains: map[string]bool{},
		endpoints: map[string]*endpoint{}, templates: map[string]string{}, forms: map[string]*form{},
		graphql: map[string]string{}, realtime: map[string]string{}, routes: map[string]bool{},
		files: map[string]string{}, params: map[string]*param{}, hosts: map[string]int{},
		related: map[string]bool{}, external: map[string]int{}, queryPage: map[string]bool{}}
	for _, s := range seeds {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			b.domains[regDomain(u.Hostname())] = true
		}
	}
	return b
}

func regDomain(h string) string {
	if d, err := publicsuffix.EffectiveTLDPlusOne(h); err == nil {
		return d
	}
	return h
}

// codeSources are sources that read URLs out of code or data rather than
// out of links a visitor can follow.
var codeSources = map[string]bool{"js": true, "sourcemap": true, "comment": true, "config": true, "realtime": true,
	"wasm": true, "json": true, "rest": true, "graphql": true, "inline": true, "learned": true}

func where(r *output.Record) string {
	s := r.Source
	if r.Tag != "" && r.Source != "seed" {
		s += ":" + r.Tag
	}
	if r.Parent != "" {
		s += " in " + r.Parent
	}
	return s
}

// Observe takes one record.
func (b *Builder) Observe(r *output.Record) {
	switch r.Type {
	case "form":
		if r.Form == nil {
			return
		}
		k := r.Form.Method + " " + r.Form.Action
		if _, ok := b.forms[k]; ok || len(b.forms) >= maxRows {
			return
		}
		f := &form{method: r.Form.Method, action: r.Form.Action, page: r.Parent}
		for _, fl := range r.Form.Fields {
			if fl.Name == "" {
				continue
			}
			f.fields = append(f.fields, fl.Name+" ("+fl.Type+")")
			b.param(fl.Name, "form", r.Form.Action)
		}
		b.forms[k] = f
		return
	case "graphql":
		op := strings.TrimSpace(r.Tag + " " + r.Attr)
		if len(r.BodyKeys) > 0 {
			op += " { " + strings.Join(r.BodyKeys, " ") + " }"
		}
		if _, ok := b.graphql[op]; !ok && len(b.graphql) < maxRows {
			b.graphql[op] = r.URL
		}
		for _, k := range r.BodyKeys {
			b.param(k, "graphql", r.URL)
		}
		return
	case "param":
		if len(b.mined) < maxRows {
			b.mined = append(b.mined, [3]string{r.Parent, r.Attr, r.Reason})
		}
		if r.Attr != "*" {
			b.param(r.Attr, "probed", r.Parent)
		}
		return
	case "url":
	default:
		return
	}
	u, err := url.Parse(r.URL)
	if err != nil || u.Host == "" {
		return
	}
	if r.Disposition == output.OutOfScope {
		h := u.Hostname()
		if b.domains[regDomain(h)] {
			b.related[h] = true
		} else {
			b.external[h]++
		}
		return
	}
	if r.Disposition == output.Template {
		if _, ok := b.templates[r.URL]; !ok && len(b.templates) < maxRows {
			b.templates[r.URL] = where(r)
		}
		return
	}
	if r.Kind == "route" {
		b.routes[r.URL] = true
		return
	}
	if !r.Printable() {
		return
	}
	b.hosts[u.Host]++
	if b.prev != nil && !b.prev[r.URL] && len(b.fresh) < maxRows {
		if _, ok := b.fresh[r.URL]; !ok {
			b.fresh[r.URL] = where(r)
		}
	}
	for k := range u.Query() {
		b.param(k, "query", r.URL)
	}
	for _, k := range r.BodyKeys {
		b.param(k, "body", r.URL)
	}
	for _, k := range r.QueryKeys {
		b.param(k, "query", r.URL)
	}
	if r.Status == 200 && strings.Contains(r.ContentType, "html") {
		b.pages++
		if u.RawQuery != "" && len(b.queryPage) < maxRows {
			b.queryPage[r.URL] = true
		}
	}
	switch {
	case r.Kind == "websocket" || r.Disposition == output.WebSocket || strings.Contains(r.ContentType, "event-stream"):
		b.realtime[r.URL] = where(r)
		return
	case r.Kind == "api" || r.Disposition == output.Method || strings.Contains(r.ContentType, "json") && r.Kind != "meta":
		m := r.Method
		if m == "" {
			m = "GET"
		}
		// One row per method and path: /api/x and /api/x/ are one
		// endpoint to a reader, and the query parameters of all the URLs
		// seen for it are its parameters.
		base := strings.TrimSuffix(u.Scheme+"://"+u.Host+u.EscapedPath(), "/")
		k := m + " " + base
		e := b.endpoints[k]
		if e == nil {
			if len(b.endpoints) >= maxRows {
				return
			}
			e = &endpoint{method: m, url: base, found: where(r), hidden: codeSources[r.Source]}
			if e.url == u.Scheme+"://"+u.Host {
				e.url += "/"
			}
			b.endpoints[k] = e
		}
		var qk []string
		for _, kv := range strings.Split(u.RawQuery, "&") {
			if n, _, _ := strings.Cut(kv, "="); n != "" {
				qk = append(qk, n)
			}
		}
		e.query = union(e.query, union(qk, r.QueryKeys))
		if r.Status > 0 {
			e.status = fmt.Sprint(r.Status)
		} else if r.Disposition == output.Method {
			e.status = "not sent"
		}
		e.headers = union(e.headers, r.HeaderNames)
		e.body = union(e.body, r.BodyKeys)
	}
	if why := interesting(u, r); why != "" && len(b.files) < maxRows {
		if _, ok := b.files[r.URL]; !ok {
			b.files[r.URL] = why
		}
	}
}

func (b *Builder) param(name, kind, example string) {
	if name == "" || len(name) > 64 {
		return
	}
	p := b.params[name]
	if p == nil {
		if len(b.params) >= maxRows {
			return
		}
		p = &param{name: name, where: map[string]bool{}, example: example}
		b.params[name] = p
	}
	p.where[kind] = true
	p.count++
}

// interesting names the files a tester opens first.
func interesting(u *url.URL, r *output.Record) string {
	p := strings.ToLower(u.Path)
	base := path.Base(p)
	if r.Kind == "resource" || staticExt[strings.TrimPrefix(path.Ext(base), ".")] {
		return "" // an image or a font under an interesting path is not itself interesting
	}
	switch {
	case r.Kind == "sourcemap" || strings.HasSuffix(p, ".map"):
		return "source map: the original source code"
	case strings.Contains(p, "swagger") || strings.Contains(p, "openapi") || strings.Contains(p, "api-docs") || strings.HasSuffix(p, ".wadl") || strings.HasSuffix(p, ".wsdl") || strings.Contains(p, "$metadata"):
		return "API description"
	case strings.Contains(p, "/.well-known/"):
		return "well-known document"
	case base == "robots.txt" || base == "security.txt" || base == "llms.txt" || base == "humans.txt":
		return "site description file"
	case r.Tag == "disallow":
		return "listed as disallowed in robots.txt"
	case strings.Contains(p, "graphql") || strings.Contains(p, "graphiql"):
		return "GraphQL endpoint"
	case strings.HasSuffix(p, ".env") || strings.HasSuffix(p, ".bak") || strings.HasSuffix(p, ".old") || strings.HasSuffix(p, ".sql") || strings.HasSuffix(p, ".zip") || strings.HasSuffix(p, ".tar.gz") || strings.Contains(p, "/.git/"):
		return "backup, archive or configuration file"
	case strings.Contains(p, "admin") || strings.Contains(p, "debug") || strings.Contains(p, "internal") || strings.Contains(p, "staging") || strings.Contains(p, "actuator"):
		return "administrative or diagnostic path"
	case r.Source == "config":
		return "built from a value in the site's configuration"
	}
	return ""
}

func union(a, b []string) []string {
	for _, x := range b {
		found := false
		for _, y := range a {
			found = found || x == y
		}
		if !found && len(a) < 64 {
			a = append(a, x)
		}
	}
	return a
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// section is one table of the report.
type section struct {
	title, note string
	head        []string
	rows        [][]string
	total       int
}

func (b *Builder) sections() []section {
	var out []section
	if b.prev != nil {
		s := section{title: "New since the previous run", note: "URLs this run listed that the previous run's output did not hold.",
			head: []string{"URL", "Found in"}, total: len(b.fresh)}
		for _, k := range sortedKeys(b.fresh) {
			s.rows = append(s.rows, []string{k, b.fresh[k]})
		}
		out = append(out, s)
	}
	if len(b.mined) > 0 {
		s := section{title: "Parameters found by probing", note: "Names the endpoint acts on, found by asking with GET (--params): a value that comes back in the answer, or a change in status or size.",
			head: []string{"Endpoint", "Parameter", "Evidence"}, total: len(b.mined)}
		for _, m := range b.mined {
			s.rows = append(s.rows, []string{m[0], m[1], m[2]})
		}
		out = append(out, s)
	}
	var eps, hidden []string
	for _, k := range sortedKeys(b.endpoints) {
		eps = append(eps, k)
		if b.endpoints[k].hidden {
			hidden = append(hidden, k)
		}
	}
	epRow := func(k string) []string {
		e := b.endpoints[k]
		shape := ""
		if len(e.query) > 0 {
			shape = "query: " + strings.Join(e.query, ", ")
		}
		if len(e.headers) > 0 {
			if shape != "" {
				shape += "; "
			}
			shape += "headers: " + strings.Join(e.headers, ", ")
		}
		if len(e.body) > 0 {
			if shape != "" {
				shape += "; "
			}
			shape += "body: " + strings.Join(e.body, ", ")
		}
		return []string{e.method, e.url, e.status, shape, e.found}
	}
	s := section{title: "Endpoints found only in code", note: "Read out of scripts, source maps, comments or data, not linked from any page: the part of the surface a visitor does not see.",
		head: []string{"Method", "URL", "Status", "Request", "Found in"}, total: len(hidden)}
	for _, k := range hidden {
		s.rows = append(s.rows, epRow(k))
	}
	out = append(out, s)
	s = section{title: "All API endpoints", note: "Requests made by code, JSON answers, and endpoints of other methods (listed, not sent).",
		head: []string{"Method", "URL", "Status", "Request", "Found in"}, total: len(eps)}
	for _, k := range eps {
		s.rows = append(s.rows, epRow(k))
	}
	out = append(out, s)
	s = section{title: "URL templates", note: "Endpoints whose path code builds at run time; the {placeholders} take values.", head: []string{"Template", "Found in"}, total: len(b.templates)}
	for _, k := range sortedKeys(b.templates) {
		s.rows = append(s.rows, []string{k, b.templates[k]})
	}
	out = append(out, s)
	s = section{title: "Parameters", note: "Every parameter name seen, and where: query strings, forms, request bodies, GraphQL.", head: []string{"Name", "Seen in", "Times", "Example"}, total: len(b.params)}
	names := sortedKeys(b.params)
	sort.SliceStable(names, func(i, j int) bool { return b.params[names[i]].count > b.params[names[j]].count })
	for _, n := range names {
		p := b.params[n]
		s.rows = append(s.rows, []string{n, strings.Join(sortedKeys(p.where), ", "), fmt.Sprint(p.count), p.example})
	}
	out = append(out, s)
	s = section{title: "Forms", head: []string{"Method", "Action", "Fields", "Page"}, total: len(b.forms)}
	for _, k := range sortedKeys(b.forms) {
		f := b.forms[k]
		s.rows = append(s.rows, []string{f.method, f.action, strings.Join(f.fields, ", "), f.page})
	}
	out = append(out, s)
	s = section{title: "GraphQL operations", head: []string{"Operation", "Endpoint"}, total: len(b.graphql)}
	for _, k := range sortedKeys(b.graphql) {
		s.rows = append(s.rows, []string{k, b.graphql[k]})
	}
	out = append(out, s)
	s = section{title: "WebSocket and event streams", head: []string{"URL", "Found in"}, total: len(b.realtime)}
	for _, k := range sortedKeys(b.realtime) {
		s.rows = append(s.rows, []string{k, b.realtime[k]})
	}
	out = append(out, s)
	s = section{title: "Files worth opening", head: []string{"URL", "Why"}, total: len(b.files)}
	for _, k := range sortedKeys(b.files) {
		s.rows = append(s.rows, []string{k, b.files[k]})
	}
	out = append(out, s)
	s = section{title: "Client-side routes", head: []string{"Route"}, total: len(b.routes)}
	for _, k := range sortedKeys(b.routes) {
		s.rows = append(s.rows, []string{k})
	}
	out = append(out, s)
	s = section{title: "Hosts", note: "Hosts crawled, other hosts of the targets' domains that pages refer to (not crawled: outside the scope), and the most referenced third parties.",
		head: []string{"Host", "Role", "URLs"}}
	for _, h := range sortedKeys(b.hosts) {
		s.rows = append(s.rows, []string{h, "crawled", fmt.Sprint(b.hosts[h])})
	}
	for _, h := range sortedKeys(b.related) {
		s.rows = append(s.rows, []string{h, "same domain, out of scope", ""})
	}
	ext := sortedKeys(b.external)
	sort.SliceStable(ext, func(i, j int) bool { return b.external[ext[i]] > b.external[ext[j]] })
	if len(ext) > 25 {
		ext = ext[:25]
	}
	for _, h := range ext {
		s.rows = append(s.rows, []string{h, "third party", fmt.Sprint(b.external[h])})
	}
	s.total = len(s.rows)
	out = append(out, s)
	for i := range out {
		if len(out[i].rows) > maxRows {
			out[i].rows = out[i].rows[:maxRows]
		}
	}
	return out
}

// summary is the line under the title.
func (b *Builder) summary() []string {
	hidden := 0
	for _, e := range b.endpoints {
		if e.hidden {
			hidden++
		}
	}
	var lines []string
	if b.prev != nil {
		lines = append(lines, fmt.Sprintf("%d URLs new since the previous run", len(b.fresh)))
	}
	return append(lines,
		fmt.Sprintf("%d API endpoints, %d of them found only in code", len(b.endpoints), hidden),
		fmt.Sprintf("%d URL templates, %d parameters, %d forms, %d GraphQL operations, %d push channels", len(b.templates), len(b.params), len(b.forms), len(b.graphql), len(b.realtime)),
		fmt.Sprintf("%d pages, %d hosts crawled, %d more hosts of the same domains referred to", b.pages, len(b.hosts), len(b.related)),
	)
}

// Write renders the report: HTML when html is set, else Markdown.
func (b *Builder) Write(w io.Writer, asHTML bool, version string) error {
	if asHTML {
		return b.writeHTML(w, version)
	}
	return b.writeMarkdown(w, version)
}

// mdCell makes site-supplied text inert in a Markdown table cell: no
// control characters (a terminal showing the file would act on them), HTML
// written as text, and the characters that make links, images and emphasis
// escaped.
func mdCell(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return mdEscape.Replace(s)
}

var mdEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "|", `\|`, "\\", `\\`, "`", "\\`",
	"*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`)

func (b *Builder) writeMarkdown(w io.Writer, version string) error {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Attack surface: %s\n\n", mdCell(strings.Join(b.seeds, ", ")))
	fmt.Fprintf(&sb, "PAUK %s, %s.\n\n", version, b.started.Format("2006-01-02 15:04"))
	for _, l := range b.summary() {
		fmt.Fprintf(&sb, "- %s\n", l)
	}
	for _, s := range b.sections() {
		if s.total == 0 {
			continue
		}
		fmt.Fprintf(&sb, "\n## %s (%d)\n\n", s.title, s.total)
		if s.note != "" {
			sb.WriteString(s.note + "\n\n")
		}
		sb.WriteString("| " + strings.Join(s.head, " | ") + " |\n|" + strings.Repeat("---|", len(s.head)) + "\n")
		for _, r := range s.rows {
			cells := make([]string, len(r))
			for i, c := range r {
				cells[i] = mdCell(c)
			}
			sb.WriteString("| " + strings.Join(cells, " | ") + " |\n")
		}
		if s.total > len(s.rows) {
			fmt.Fprintf(&sb, "\n%d more not shown; the JSON output (-j) has every record.\n", s.total-len(s.rows))
		}
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

const css = `:root{--bg:#fff;--fg:#1d1f23;--dim:#6b7078;--line:#e3e5e8;--accent:#c4323b;--chip:#f3f4f6}
@media (prefers-color-scheme:dark){:root{--bg:#121417;--fg:#e6e7e9;--dim:#9096a0;--line:#2a2e34;--accent:#f0525c;--chip:#1c1f24}}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--fg);font:14px/1.5 system-ui,-apple-system,Segoe UI,sans-serif}
main{max-width:1200px;margin:0 auto;padding:24px 16px 64px}h1{font-size:22px;margin:0 0 4px}h2{font-size:17px;margin:32px 0 6px}
.meta,.note{color:var(--dim)}ul.sum{padding-left:18px}nav{display:flex;flex-wrap:wrap;gap:6px;margin:16px 0}
nav a{background:var(--chip);color:var(--fg);text-decoration:none;padding:3px 10px;border-radius:12px;font-size:13px}
.wrap{overflow-x:auto;border:1px solid var(--line);border-radius:8px}table{border-collapse:collapse;width:100%}
th,td{text-align:left;padding:6px 10px;border-bottom:1px solid var(--line);vertical-align:top}th{font-weight:600;background:var(--chip);position:sticky;top:0}
td{word-break:break-all}td.m{font-weight:600;color:var(--accent);white-space:nowrap;word-break:normal}input{width:100%;max-width:420px;padding:6px 10px;border:1px solid var(--line);border-radius:6px;background:var(--bg);color:var(--fg);margin:4px 0 8px}
tr:last-child td{border-bottom:0}td.ok{color:#1f8a4c}td.auth{color:#b7791f;font-weight:600}td.err{color:var(--accent);font-weight:600}
@media (prefers-color-scheme:dark){td.ok{color:#4cc38a}td.auth{color:#f0b429}}`

const filterJS = `document.querySelectorAll('input[data-t]').forEach(function(i){i.addEventListener('input',function(){var q=i.value.toLowerCase();document.querySelectorAll('#'+i.dataset.t+' tbody tr').forEach(function(r){r.style.display=r.textContent.toLowerCase().indexOf(q)<0?'none':''})})})`

func (b *Builder) writeHTML(w io.Writer, version string) error {
	e := html.EscapeString
	var sb strings.Builder
	sb.WriteString("<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">")
	fmt.Fprintf(&sb, "<title>Attack surface: %s</title><style>%s</style></head><body><main>", e(strings.Join(b.seeds, ", ")), css)
	fmt.Fprintf(&sb, "<h1>Attack surface: %s</h1><div class=\"meta\">PAUK %s · %s</div><ul class=\"sum\">", e(strings.Join(b.seeds, ", ")), e(version), b.started.Format("2006-01-02 15:04"))
	for _, l := range b.summary() {
		fmt.Fprintf(&sb, "<li>%s</li>", e(l))
	}
	sb.WriteString("</ul><nav>")
	secs := b.sections()
	for i, s := range secs {
		if s.total > 0 {
			fmt.Fprintf(&sb, "<a href=\"#s%d\">%s (%d)</a>", i, e(s.title), s.total)
		}
	}
	sb.WriteString("</nav>")
	for i, s := range secs {
		if s.total == 0 {
			continue
		}
		fmt.Fprintf(&sb, "<h2 id=\"s%d\">%s (%d)</h2>", i, e(s.title), s.total)
		if s.note != "" {
			fmt.Fprintf(&sb, "<div class=\"note\">%s</div>", e(s.note))
		}
		if len(s.rows) > 15 {
			fmt.Fprintf(&sb, "<input placeholder=\"Filter\" data-t=\"t%d\">", i)
		}
		fmt.Fprintf(&sb, "<div class=\"wrap\"><table id=\"t%d\"><thead><tr>", i)
		for _, h := range s.head {
			fmt.Fprintf(&sb, "<th>%s</th>", e(h))
		}
		sb.WriteString("</tr></thead><tbody>")
		for _, r := range s.rows {
			sb.WriteString("<tr>")
			for j, c := range r {
				cls := ""
				switch {
				case j == 0 && s.head[0] == "Method":
					cls = " class=\"m\""
				case s.head[j] == "Status":
					// Asking for a session (401, 403) or failing (5xx) is
					// what a tester looks at first.
					switch {
					case c == "401" || c == "403":
						cls = " class=\"auth\""
					case strings.HasPrefix(c, "5"):
						cls = " class=\"err\""
					case strings.HasPrefix(c, "2"):
						cls = " class=\"ok\""
					}
				}
				fmt.Fprintf(&sb, "<td%s>%s</td>", cls, e(c))
			}
			sb.WriteString("</tr>")
		}
		sb.WriteString("</tbody></table></div>")
		if s.total > len(s.rows) {
			fmt.Fprintf(&sb, "<div class=\"note\">%d more not shown; the JSON output (-j) has every record.</div>", s.total-len(s.rows))
		}
	}
	fmt.Fprintf(&sb, "</main><script>%s</script></body></html>\n", filterJS)
	_, err := io.WriteString(w, sb.String())
	return err
}

// staticExt are files whose content is not worth a tester's first look.
var staticExt = map[string]bool{"png": true, "jpg": true, "jpeg": true, "gif": true, "svg": true, "ico": true, "webp": true,
	"avif": true, "bmp": true, "woff": true, "woff2": true, "ttf": true, "otf": true, "eot": true, "css": true, "mp4": true, "webm": true, "mp3": true}

// Endpoints returns how many API endpoints were seen, and how many of them
// only in code.
func (b *Builder) Endpoints() (all, hidden int) {
	for _, e := range b.endpoints {
		all++
		if e.hidden {
			hidden++
		}
	}
	return all, hidden
}

// MineTargets returns the URLs worth probing for parameters: GET API
// endpoints that answered 200, then pages with a query string, at most max.
func (b *Builder) MineTargets(max int) []string {
	var out []string
	for _, k := range sortedKeys(b.endpoints) {
		e := b.endpoints[k]
		if e.method == "GET" && e.status == "200" && len(out) < max {
			out = append(out, e.url)
		}
	}
	for _, k := range sortedKeys(b.queryPage) {
		if len(out) >= max {
			break
		}
		if u, err := url.Parse(k); err == nil {
			u.RawQuery = ""
			out = append(out, u.String())
		}
	}
	return out
}

// Names returns the parameter names seen on the site, most frequent first.
func (b *Builder) Names() []string {
	names := sortedKeys(b.params)
	sort.SliceStable(names, func(i, j int) bool { return b.params[names[i]].count > b.params[names[j]].count })
	return names
}
