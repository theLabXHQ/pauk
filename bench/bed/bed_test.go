package bed

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// get performs an in-process request and returns the recorded response.
func get(t *testing.T, h http.Handler, uri string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, uri, nil))
	return rec
}

func TestInventoryIsServed(t *testing.T) {
	s := New(300, 7)
	seen := make(map[string]bool)
	for _, e := range s.Inventory() {
		if seen[e.Path] {
			t.Errorf("duplicate inventory path %s", e.Path)
		}
		seen[e.Path] = true
		if e.Technique == "" || (e.Kind != KindPage && e.Kind != KindAsset && e.Kind != KindAPI) {
			t.Errorf("%s: bad entry %+v", e.Path, e)
		}
		rec := get(t, s, e.Path)
		if rec.Code == http.StatusNotFound {
			t.Errorf("%s (%s): served 404", e.Path, e.Technique)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("%s: empty body", e.Path)
		}
	}
}

func TestEveryTechniqueHasATarget(t *testing.T) {
	s := New(10, 1)
	have := make(map[string]int)
	bodies := make(map[string]string)
	for _, e := range s.Inventory() {
		have[e.Technique]++
		if e.Technique == TechStructure || e.Technique == TechTree {
			continue
		}
		body := get(t, s, e.Path).Body.String()
		if other, dup := bodies[body]; dup {
			t.Errorf("%s and %s share a body", e.Path, other)
		}
		bodies[body] = e.Path
	}
	labels := Techniques()
	if len(labels) != 40 {
		t.Errorf("got %d technique labels, want 40", len(labels))
	}
	for _, label := range append(labels, TechStructure, TechTree, TechTrapCal, TechSoft404Real, TechDupParams) {
		if have[label] == 0 {
			t.Errorf("technique %q has no inventory entry", label)
		}
	}
	if have[TechTree] != 10 || have[TechTrapCal] != 3 || have[TechSoft404Real] != 3 || have[TechDupParams] != 1 {
		t.Errorf("unexpected counts: %v", have)
	}
}

// A technique target must not be referenced verbatim from more than one
// resource, otherwise a second technique could discover it.
func TestTargetsReferencedAtMostOnce(t *testing.T) {
	s := New(10, 1)
	for _, e := range s.Inventory() {
		if !slices.Contains(Techniques(), e.Technique) {
			continue
		}
		refs := 0
		for path, res := range s.static {
			if path != strings.SplitN(e.Path, "?", 2)[0] && bytes.Contains(res.body, []byte(e.Path)) {
				refs++
			}
		}
		if refs > 1 {
			t.Errorf("%s is referenced from %d resources", e.Path, refs)
		}
	}
}

func TestSpecificResponses(t *testing.T) {
	s := New(10, 1)

	if rec := get(t, s, "/t/js-websocket/socket"); rec.Code != http.StatusUpgradeRequired {
		t.Errorf("websocket endpoint: status %d, want 426", rec.Code)
	}
	rec := get(t, s, "/t/redirect-location/go")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/t/redirect-location/target.html" {
		t.Errorf("redirect: status %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	if link := get(t, s, "/t/header-link/hub.html").Header().Get("Link"); link != `</t/header-link/target.html>; rel="next"` {
		t.Errorf("Link header = %q", link)
	}
	// The naive resolution of the base-href anchor must not exist.
	if rec := get(t, s, "/t/base-href/hub/target.html"); rec.Code != http.StatusNotFound {
		t.Errorf("naive base-href resolution: status %d, want 404", rec.Code)
	}
	// A srcset split on the comma inside the query must miss.
	if rec := get(t, s, "/t/img-srcset/target-1x.html?crop=10"); rec.Code != http.StatusNotFound {
		t.Errorf("truncated srcset URL: status %d, want 404", rec.Code)
	}
	if rec := get(t, s, "/t/img-srcset/target-1x.html?crop=10%2C20"); rec.Code != http.StatusOK {
		t.Errorf("encoded srcset URL: status %d, want 200", rec.Code)
	}
	// The dynamic import resolved against the page instead of the script.
	if rec := get(t, s, "/t/chunk-abc.js"); rec.Code != http.StatusNotFound {
		t.Errorf("naive js-import resolution: status %d, want 404", rec.Code)
	}

	js := get(t, s, "/t/js/app.js").Body.String()
	for _, want := range []string{
		`fetch("/t/js-fetch/target.json")`,
		`axios.get("/t/js-axios/target.json")`,
		`open("POST", "/t/js-xhr/target.json")`,
		`concatBase + "target.json"`,
		"`${templateBase}/target.json`",
		`import("./chunk-abc.js")`,
		`new WebSocket("wss://" + location.host + "/t/js-websocket/socket")`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js lacks %s", want)
		}
	}
	if !strings.HasSuffix(js, "//# sourceMappingURL=app.js.map\n") {
		t.Error("app.js does not end with the sourceMappingURL comment")
	}
	var sm map[string]any
	if err := json.Unmarshal(get(t, s, "/t/js/app.js.map").Body.Bytes(), &sm); err != nil {
		t.Errorf("source map is not JSON: %v", err)
	}

	hub := get(t, s, "/t/index.html").Body.String()
	if !strings.Contains(hub, `"\/t\/json-script\/target.html"`) {
		t.Error("hub lacks the JSON-escaped json-script URL")
	}
	if n := strings.Count(get(t, s, "/t/deep-nesting/hub.html").Body.String(), "<div>"); n != 600 {
		t.Errorf("deep nesting: %d divs, want 600", n)
	}

	robots := get(t, s, "/robots.txt").Body.String()
	if !strings.Contains(robots, "Disallow: /t/robots-disallow/target.html\n") || !strings.Contains(robots, "Sitemap: /sitemap-extra.xml\n") {
		t.Errorf("robots.txt = %q", robots)
	}
	// Sitemap locations are absolute and follow the request's Host.
	req := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	req.Host = "127.0.0.1:4242"
	smRec := httptest.NewRecorder()
	s.ServeHTTP(smRec, req)
	if !strings.Contains(smRec.Body.String(), "<loc>http://127.0.0.1:4242/t/sitemap-xml/target.html</loc>") {
		t.Errorf("sitemap.xml = %q", smRec.Body.String())
	}
}

func TestNotFoundBodiesDiffer(t *testing.T) {
	s := New(10, 1)
	a, b := get(t, s, "/nope/a"), get(t, s, "/nope/b")
	if a.Code != http.StatusNotFound || b.Code != http.StatusNotFound {
		t.Fatalf("status %d, %d; want 404", a.Code, b.Code)
	}
	if a.Body.String() == b.Body.String() {
		t.Error("404 bodies are identical")
	}
	for _, p := range []string{"/p/10.html", "/p/01.html", "/p/x.html", "/p/-1.html", "/p/", "/trap/cal", "/trap/cal?y=2024&m=13", "/trap/dup", "/trap/dup?id=8"} {
		if rec := get(t, s, p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, rec.Code)
		}
	}
}

func TestTree(t *testing.T) {
	s := New(50, 3)
	body := get(t, s, "/p/2.html").Body.String()
	for _, child := range []string{"/p/9.html", "/p/10.html", "/p/11.html", "/p/12.html"} {
		if !strings.Contains(body, `<a href="`+child+`">`) {
			t.Errorf("page 2 lacks a link to %s", child)
		}
	}
	// 4 children + 2 cross links.
	if n := strings.Count(body, "<a href="); n != 6 {
		t.Errorf("page 2 has %d links, want 6", n)
	}
	if again := get(t, New(50, 3), "/p/2.html").Body.String(); again != body {
		t.Error("same seed produced a different page")
	}
	differs := false
	other := New(50, 4)
	for i := range 50 {
		p := "/p/" + strconv.Itoa(i) + ".html"
		if get(t, s, p).Body.String() != get(t, other, p).Body.String() {
			differs = true
		}
	}
	if !differs {
		t.Error("a different seed produced identical cross links on every page")
	}
}

func TestInventoryDeterministic(t *testing.T) {
	a, b := New(500, 42).Inventory(), New(500, 42).Inventory()
	if !reflect.DeepEqual(a, b) {
		t.Fatal("same seed produced different inventories")
	}
	var buf bytes.Buffer
	if err := New(500, 42).WriteInventory(&buf); err != nil {
		t.Fatal(err)
	}
	back, err := ReadInventory(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, back) {
		t.Error("inventory does not survive a write/read round trip")
	}
}

var anchorRE = regexp.MustCompile(`(?is)<a(?:\s[^>]*?)?\shref="([^"]*)"`)

func TestTrapPredicate(t *testing.T) {
	s := New(20, 1)
	inv := make(map[string]bool)
	for _, e := range s.Inventory() {
		inv[Canonical(e.Path)] = true
		if IsTrap(e.Path) || s.IsTrap(e.Path) {
			t.Errorf("inventory path %s is classified as a trap", e.Path)
		}
	}

	// Every link on the trap index is either valid or a trap, and all of them
	// answer 200.
	var valid, traps int
	for _, m := range anchorRE.FindAllStringSubmatch(get(t, s, "/trap/index.html").Body.String(), -1) {
		uri := html.UnescapeString(m[1])
		if rec := get(t, s, uri); rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", uri, rec.Code)
		}
		switch isInv, isTrap := inv[Canonical(uri)], IsTrap(uri); {
		case isInv && !isTrap:
			valid++
		case !isInv && isTrap:
			traps++
		default:
			t.Errorf("%s: inventory=%v trap=%v", uri, isInv, isTrap)
		}
	}
	// 1 calendar + 3 real + 1 canonical dup; 5 soft-404 + 19 dup variants.
	if valid != 5 || traps != 24 {
		t.Errorf("trap index: %d valid and %d trap links, want 5 and 24", valid, traps)
	}

	for uri, want := range map[string]bool{
		"/trap/cal?y=2024&m=01":         false,
		"/trap/cal?y=2024&m=03":         false,
		"/trap/cal?y=2024&m=03#top":     false,
		"/trap/cal?y=2024&m=04":         true,
		"/trap/cal?y=2023&m=12":         true,
		"/trap/cal?m=01&y=2024":         true,
		"/trap/soft/real-2.html":        false,
		"/trap/soft/anything/at/all":    true,
		"/trap/dup?id=7":                false,
		"/trap/dup?id=7&sid=abc":        true,
		"/trap/dup?sid=abc&id=7":        true,
		"/trap/index.html":              false,
		"/p/0.html":                     false,
		"/t/img-srcset/target-2x.html":  false,
		"/definitely/not/here":          false,
		"/trap/soft/real-2.html?utm=1":  false,
		"/trap/soft/real-20.html":       true,
		"/trap/soft/":                   true,
		"/trap/cal?y=2024&m=01&extra=1": true,
	} {
		if got := IsTrap(uri); got != want {
			t.Errorf("IsTrap(%q) = %v, want %v", uri, got, want)
		}
	}

	// The calendar never ends: each month links onwards.
	uri := "/trap/cal?y=2024&m=01"
	for range 30 {
		body := get(t, s, uri).Body.String()
		links := anchorRE.FindAllStringSubmatch(body, -1)
		if len(links) != 2 {
			t.Fatalf("%s: %d links, want 2", uri, len(links))
		}
		uri = html.UnescapeString(links[1][1])
	}
	if uri != "/trap/cal?y=2026&m=07" {
		t.Errorf("after 30 months reached %s", uri)
	}

	// Soft-404 pages share a template; real pages do not.
	strip := func(p string) string {
		return strings.ReplaceAll(get(t, s, p).Body.String(), html.EscapeString(p), "")
	}
	if strip("/trap/soft/item-1.html") != strip("/trap/soft/whatever") {
		t.Error("soft-404 pages differ beyond the echoed path")
	}
	if strings.Contains(get(t, s, "/trap/soft/real-1.html").Body.String(), "could not find") {
		t.Error("real page uses the soft-404 template")
	}
	// Duplicate URLs all serve the same body.
	if get(t, s, "/trap/dup?id=7").Body.String() != get(t, s, "/trap/dup?sid=zz&id=7").Body.String() {
		t.Error("duplicate URLs serve different bodies")
	}
}

func TestCanonical(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "/",
		"/a":                "/a",
		"/a?":               "/a",
		"/a#frag":           "/a",
		"/a?b=1&a=2#frag":   "/a?b=1&a=2",
		"/a?x=1,2":          "/a?x=1%2C2",
		"/a?x=1%2C2":        "/a?x=1%2C2",
		"/a?x=1%2c2":        "/a?x=1%2C2",
		"/a?flag&k=v":       "/a?flag&k=v",
		"/a?&k=v&":          "/a?k=v",
		"/a?k=a+b":          "/a?k=a+b",
		"/a?k=a%20b":        "/a?k=a+b",
		"/a?k=%zz":          "/a?k=%25zz",
		"/a?u=http://x/y?z": "/a?u=http%3A%2F%2Fx%2Fy%3Fz",
	} {
		if got := Canonical(in); got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}
}

// simpleCrawl is a breadth-first crawler that follows nothing but <a href>,
// the way a scripting-enabled HTML parser sees the page: comments, <script>
// and <noscript> contents are not markup, <base> is ignored, and redirects
// are not followed.
func simpleCrawl(t *testing.T, base string, skip func(string) bool) map[string]bool {
	t.Helper()
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	opaque := regexp.MustCompile(`(?is)<!--.*?-->|<script\b.*?</script>|<noscript\b.*?</noscript>`)
	root, err := url.Parse(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	visited := map[string]bool{"/": true}
	queue := []*url.URL{root}
	for len(queue) > 0 {
		page := queue[0]
		queue = queue[1:]
		resp, err := client.Get(page.String())
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
			continue
		}
		markup := opaque.ReplaceAllString(string(body), "")
		for _, m := range anchorRE.FindAllStringSubmatch(markup, -1) {
			next, err := page.Parse(html.UnescapeString(m[1]))
			if err != nil || next.Host != root.Host {
				continue
			}
			next.Fragment = ""
			key := next.RequestURI()
			if visited[key] || skip(key) {
				continue
			}
			visited[key] = true
			queue = append(queue, next)
		}
	}
	return visited
}

func TestTechniquesAreIsolated(t *testing.T) {
	s := New(200, 5)
	var log bytes.Buffer
	accessLog := NewAccessLog(&log)
	srv := httptest.NewServer(accessLog.Wrap(s))
	defer srv.Close()

	visited := simpleCrawl(t, srv.URL, IsTrap)

	found := make(map[string]int)
	total := make(map[string]int)
	for _, e := range s.Inventory() {
		total[e.Technique]++
		if visited[e.Path] {
			found[e.Technique]++
		}
	}
	// Reachable with plain anchors only. The deep-nesting target is a plain
	// anchor too; what it tests is a tree-building parser's depth limit, which
	// this tokenising crawler does not have.
	plain := []string{"a-href", "a-href-relative-dotdot", "deep-nesting"}
	for _, tech := range []string{"a-href", "a-href-relative-dotdot", "deep-nesting", TechTree, TechTrapCal, TechSoft404Real, TechDupParams} {
		if found[tech] != total[tech] {
			t.Errorf("%s: found %d of %d", tech, found[tech], total[tech])
		}
	}
	// Everything else needs its own technique. svg-a-href is the one
	// exception: its plain-href variant is an anchor, its xlink variant is not.
	for _, tech := range Techniques() {
		switch {
		case slices.Contains(plain, tech):
		case tech == "svg-a-href":
			if found[tech] != 1 {
				t.Errorf("svg-a-href: found %d, want 1 (href variant only)", found[tech])
			}
		default:
			if found[tech] != 0 {
				t.Errorf("%s: an a-href-only crawler found %d target(s)", tech, found[tech])
			}
		}
	}
	for _, tech := range []string{"noscript-a", "js-fetch", "base-href"} {
		if found[tech] != 0 {
			t.Errorf("%s must not be found by an a-href-only crawler", tech)
		}
	}

	// The access log holds one well-formed record per request.
	if err := accessLog.Flush(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != len(visited) {
		t.Errorf("access log has %d records, crawler made %d requests", len(lines), len(visited))
	}
	var rec struct {
		Method, URI string
		Status      int
	}
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil || rec.Method != "GET" || rec.URI != "/" || rec.Status != 200 {
		t.Errorf("first record %q decoded to %+v (err %v)", lines[0], rec, err)
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := RateLimit(ok, 3).(*rateLimiter)
	h.now = func() time.Time { return now }

	do := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for i := range 3 {
		if rec := do("10.0.0.1:1111"); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status %d", i, rec.Code)
		}
	}
	rec := do("10.0.0.1:2222")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Errorf("over limit: status %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if rec := do("10.0.0.2:1111"); rec.Code != http.StatusOK {
		t.Errorf("other client: status %d", rec.Code)
	}
	now = now.Add(time.Second)
	if rec := do("10.0.0.1:1111"); rec.Code != http.StatusOK {
		t.Errorf("next window: status %d", rec.Code)
	}
}

func TestAccessLogEscaping(t *testing.T) {
	var buf bytes.Buffer
	l := NewAccessLog(&buf)
	h := l.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.RequestURI = "/x?q=\"a\\b\"\x01"
	h.ServeHTTP(httptest.NewRecorder(), req)
	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Method, URI string
		Status      int
	}
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("%q: %v", buf.String(), err)
	}
	if rec.Method != "POST" || rec.URI != req.RequestURI || rec.Status != http.StatusTeapot {
		t.Errorf("decoded %+v", rec)
	}
}

func BenchmarkTreePage(b *testing.B) {
	s := New(1_000_000, 1)
	req := httptest.NewRequest(http.MethodGet, "/p/123456.html", nil)
	b.ReportAllocs()
	for b.Loop() {
		s.ServeHTTP(httptest.NewRecorder(), req)
	}
}
