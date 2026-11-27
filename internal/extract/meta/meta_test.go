package meta

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func urls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

func TestRobots(t *testing.T) {
	base, _ := url.Parse("http://e.com/robots.txt")
	body := "User-agent: *\nDisallow: /admin/ # secret\nAllow: /pub/*.html$\nDisallow: /\nDisallow:\nSitemap: /sm.xml\nsitemap: http://e.com/other.xml\n"
	var got []string
	for _, c := range Robots([]byte(body), base) {
		got = append(got, c.URL+"|"+string(c.Kind))
	}
	urls(t, got, "http://e.com/admin/|link", "http://e.com/pub/|link", "http://e.com/sm.xml|meta", "http://e.com/other.xml|meta")
}

func TestSitemap(t *testing.T) {
	base, _ := url.Parse("http://e.com/sitemap.xml")
	body := `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc> http://e.com/a </loc></url><url><loc>/b?x=1&amp;y=2</loc></url></urlset>`
	var got []string
	for _, c := range Sitemap([]byte(body), base, 10) {
		got = append(got, c.URL+"|"+string(c.Kind))
	}
	urls(t, got, "http://e.com/a|link", "http://e.com/b?x=1&y=2|link")

	idx := `<sitemapindex><sitemap><loc>http://e.com/s1.xml</loc></sitemap></sitemapindex>`
	c := Sitemap([]byte(idx), base, 10)
	if len(c) != 1 || c[0].Kind != "meta" {
		t.Errorf("index: %+v", c)
	}
	if !LooksLikeSitemap([]byte(body)) || LooksLikeSitemap([]byte("<html>")) {
		t.Error("LooksLikeSitemap")
	}
}

func TestHeadersAndCSS(t *testing.T) {
	base, _ := url.Parse("http://e.com/dir/page")
	h := http.Header{}
	h.Add("Link", `</next.html>; rel="next", <style.css>; rel=preload; as=style`)
	h.Set("Refresh", "5; url=/r.html")
	var got []string
	for _, c := range Headers(h, base) {
		got = append(got, c.URL+"|"+string(c.Kind))
	}
	urls(t, got, "http://e.com/next.html|link", "http://e.com/dir/style.css|resource", "http://e.com/r.html|link")

	got = nil
	for _, c := range CSS([]byte(`a{background:url( "img/x.png" )} @import '/b.css'; b{background:url(data:image/png;base64,AA)}`), base) {
		got = append(got, c.URL)
	}
	urls(t, got, "http://e.com/dir/img/x.png", "http://e.com/b.css")
}

func TestSourceMapSources(t *testing.T) {
	got := SourceMapSources(strings.NewReader(`{"version":3,"sourcesContent":["fetch('/api/a')",null,"x"]}`), 10)
	if len(got) != 2 || string(got[0]) != "fetch('/api/a')" {
		t.Errorf("%q", got)
	}
}

func TestOpenAPIDocuments(t *testing.T) {
	doc, _ := url.Parse("https://x.example/docs/openapi.json")
	cs := OpenAPI([]byte(`{"swagger":"2.0","basePath":"/v1","paths":{"/a":{"get":{},"put":{}},"/a/{id}":{"get":{}}}}`), doc, 100)
	got := map[string]bool{}
	for _, c := range cs {
		got[c.Method+" "+c.URL] = c.Template
	}
	for k, tmpl := range map[string]bool{" https://x.example/v1/a": false, "PUT https://x.example/v1/a": false, " https://x.example/v1/a/{id}": true} {
		if v, ok := got[k]; !ok || v != tmpl {
			t.Errorf("%q: present=%v template=%v; have %v", k, ok, v, got)
		}
	}
	// No server and no base path: paths hang off the origin, not off the document.
	cs = OpenAPI([]byte(`{"openapi":"3.0.1","paths":{"/orders":{"post":{}}}}`), doc, 100)
	if len(cs) != 1 || cs[0].URL != "https://x.example/orders" || cs[0].Method != "POST" {
		t.Errorf("origin-rooted path: %+v", cs)
	}
	js := []byte(`window.onload = function() { var options = {"swaggerDoc": {"openapi":"3.0.0","servers":[{"url":"/b2b/v2"}],"paths":{"/orders":{"post":{"summary":"a } brace in a string"}}}}, "customOptions": {}}; }`)
	emb := EmbeddedOpenAPI(js)
	if emb == nil {
		t.Fatal("embedded document not found")
	}
	cs = OpenAPI(emb, doc, 100)
	if len(cs) != 1 || cs[0].URL != "https://x.example/b2b/v2/orders" {
		t.Errorf("embedded document: %+v", cs)
	}
	if EmbeddedOpenAPI([]byte(`var x = {"swaggerDoc": {"unterminated": `)) != nil {
		t.Error("an unterminated object was accepted")
	}
}

func TestXMLAndTextLinks(t *testing.T) {
	base, _ := url.Parse("https://x.example/feed/")
	atom := `<feed xmlns="http://www.w3.org/2005/Atom"><link href="/atom-self"/><entry><link rel="alternate" href="https://x.example/post/1"/><id>urn:uuid:1</id></entry></feed>`
	got := map[string]bool{}
	for _, c := range XMLLinks([]byte(atom), base, 100) {
		got[c.URL] = true
	}
	if !got["https://x.example/atom-self"] || !got["https://x.example/post/1"] || len(got) != 2 {
		t.Errorf("atom: %v", got)
	}
	got = map[string]bool{}
	for _, c := range TextURLs([]byte("Contact: https://x.example/security/report.\nPolicy: https://x.example/policy\n/plain/path.txt\nnot /a path\n"), base, 100) {
		got[c.URL] = true
	}
	for _, u := range []string{"https://x.example/security/report", "https://x.example/policy", "https://x.example/plain/path.txt"} {
		if !got[u] {
			t.Errorf("text: missing %s in %v", u, got)
		}
	}
	if len(got) != 3 {
		t.Errorf("text: %v", got)
	}
	if z, ok := Gunzip([]byte("plain"), 100); ok || z != nil {
		t.Error("plain bytes taken for gzip")
	}
}

func TestRobotsRules(t *testing.T) {
	body := []byte(`# comment
User-agent: googlebot
Disallow: /

User-agent: *
User-agent: other
Disallow: /admin
Allow: /admin/public
Disallow: /*.pdf$
Disallow: /search?*q=
Disallow: /exact$
Crawl-delay: 2.5

User-agent: PaukBot
Disallow: /only-pauk
`)
	r := ParseRobots(body, "something")
	for p, want := range map[string]bool{
		"/": true, "/admin": false, "/admin/x": false, "/admin/public/a": true,
		"/a/b.pdf": false, "/a/b.pdf?x=1": true, "/search?a=1&q=2": false, "/search?a=1": true,
		"/exact": false, "/exact/more": true, "/administrator": false,
	} {
		if got := r.Allowed(p); got != want {
			t.Errorf("Allowed(%q) = %v, want %v", p, got, want)
		}
	}
	if r.Delay != 2500*time.Millisecond {
		t.Errorf("delay %v", r.Delay)
	}
	own := ParseRobots(body, "Mozilla/5.0 (compatible; paukbot/1.0)")
	if own.Allowed("/only-pauk") || !own.Allowed("/admin") {
		t.Error("the group naming the agent was not chosen")
	}
	if !ParseRobots([]byte("User-agent: x\nDisallow: /"), "pauk").Allowed("/a") {
		t.Error("a file without a matching group must allow everything")
	}
	if !ParseRobots([]byte("User-agent: *\nDisallow:"), "pauk").Allowed("/a") {
		t.Error("an empty Disallow allows everything")
	}
}

func TestYAMLOpenAPIIsConvertedAndBounded(t *testing.T) {
	doc, ok := YAMLOpenAPI([]byte("openapi: 3.0.0\nbase: &b {summary: s}\npaths:\n  /users/{id}:\n    get:\n      <<: *b\n      responses:\n        200: {description: ok}\n  /users/{id}:\n    delete: {}\n"))
	if !ok || !strings.Contains(string(doc), `"/users/{id}":{"delete":{}}`) || !strings.Contains(string(doc), `"openapi":"3.0.0"`) {
		t.Fatalf("converted: %v %s", ok, doc)
	}
	// Each of these cost seconds or hundreds of megabytes before.
	cases := map[string]string{
		"repeated keys":  "openapi: 3.0.0\npaths:\n" + strings.Repeat("  /a:\n    get: {}\n", 3000),
		"long flow list": "openapi: 3.0.0\npaths: {}\nx: [" + strings.Repeat("a,", 1_500_000) + "a]\n",
		"alias fan-out":  "openapi: 3.0.0\npaths: {}\na: &a [x,x,x,x,x,x,x,x,x,x]\nb: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a,*a]\nc: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b,*b]\nd: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c,*c]\ne: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d,*d]\nf: [*e,*e,*e,*e,*e,*e,*e,*e,*e,*e]\n",
	}
	for name, body := range cases {
		start := time.Now()
		YAMLOpenAPI([]byte(body))
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s: %v", name, d)
		}
	}
}

// A style sheet's source map is named in a comment; other comments load
// nothing.
func TestCSSSourceMapComment(t *testing.T) {
	base, _ := url.Parse("http://x.test/lib/css/bootstrap.min.css")
	css := []byte(`/*! Bootstrap */ /* url(/not.png) */ .a{background:url(img/a.png)}
/*# sourceMappingURL=bootstrap.min.css.map */`)
	var got []string
	for _, c := range CSS(css, base) {
		got = append(got, string(c.Kind)+" "+c.URL)
	}
	urls(t, got, "sourcemap http://x.test/lib/css/bootstrap.min.css.map", "resource http://x.test/lib/css/img/a.png")
}
