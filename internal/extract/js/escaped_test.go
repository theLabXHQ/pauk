package jsx

import (
	"net/url"
	"strings"
	"testing"
)

// URLs in serialized state: slashes escaped as /, and JSON kept in a
// string for JSON.parse.
func TestSerializedState(t *testing.T) {
	u, _ := url.Parse("http://h/p/q")
	for src, want := range map[string]string{
		`window.__APOLLO_STATE__={"R:1":{"downloadUrl":"/api/v1/reports/9"}};`:                                  "http://h/api/v1/reports/9",
		`window.__S__=JSON.parse('{"session":{"user":null},"e":{"byId":{"7":{"href":"\/svc\/exports\/7"}}}}');`: "http://h/svc/exports/7",
		`var s = JSON.parse("[{\"u\":\"/files/a.pdf\",\"n\":\"a b\"}]");`:                                       "http://h/files/a.pdf",
	} {
		r := Analyze([]byte(src), u, u, Options{})
		var got []string
		for _, c := range r.Candidates {
			got = append(got, c.URL)
		}
		if !strings.Contains(strings.Join(got, " "), want) {
			t.Errorf("%s: want %s, got %v", src, want, got)
		}
	}
}

func TestIssuerDocuments(t *testing.T) {
	u, _ := url.Parse("https://app.example/x")
	src := `const msalConfig = {auth: {clientId: "c1", authority: "https://login.example/tenants/acme"}};`
	got := map[string]bool{}
	for _, c := range Analyze([]byte(src), u, u, Options{}).Candidates {
		got[c.URL] = true
	}
	for _, w := range []string{"https://login.example/tenants/acme/.well-known/openid-configuration",
		"https://login.example/.well-known/oauth-authorization-server/tenants/acme"} {
		if !got[w] {
			t.Errorf("missing %s in %v", w, got)
		}
	}
}

func TestLoaders(t *testing.T) {
	u, _ := url.Parse("http://h/app/page")
	s, _ := url.Parse("http://h/static/js/main.js")
	for src, want := range map[string]string{
		`require.config({baseUrl: "/static/js", paths: {charts: "vendor/charts-1.2"}}); require(["charts"], function(c){});`: "http://h/static/js/vendor/charts-1.2.js",
		`define(["./util/fmt", "require"], function(f){ return f; });`:                                                       "http://h/static/js/util/fmt.js",
		`audioContext.audioWorklet.addModule("/worklets/meter.js");`:                                                         "http://h/worklets/meter.js",
		`const u = import.meta.resolve("./data/table.json");`:                                                                "http://h/static/js/data/table.json",
		`var d = "/legacy"; document.write('<scr' + 'ipt src="' + d + '/ads.js"></scr' + 'ipt>');`:                           "http://h/legacy/ads.js",
		`$.ajaxSetup({url: "api/rates", dataType: "json"}); $.ajax();`:                                                       "http://h/app/api/rates",
	} {
		r := Analyze([]byte(src), s, u, Options{})
		var got []string
		for _, c := range r.Candidates {
			got = append(got, c.URL)
		}
		if !strings.Contains(strings.Join(got, " ")+" ", want+" ") {
			t.Errorf("%s:\n  want %s, got %v", src, want, got)
		}
	}
}

// A call is followed into the function it calls: the wrapper's base and
// the caller's path make the URL.
func TestWrappersAreFollowed(t *testing.T) {
	u, _ := url.Parse("http://h/app/page")
	for src, want := range map[string]string{
		`class Api{static BASE="/svc/v3";static request(p,o){return fetch(Api.BASE+p,o)}}Api.request("/notes/open");`:                                                                                        "http://h/svc/v3/notes/open",
		`const BASE = "/api/v2"; function api(path, opts) { return fetch(BASE + path, opts); } api("/users/me");`:                                                                                            "http://h/api/v2/users/me",
		`const http = { get: (p) => fetch("/gw" + p), post(p, b) { return fetch("/gw" + p, {method: "POST", body: b}); } }; http.get("/orders");`:                                                            "http://h/gw/orders",
		`const i18n={init(o){const u=o.backend.loadPath.replace("{{lng}}",o.lng).replace("{{ns}}","translation");return fetch(u)}};i18n.init({lng:"en",backend:{loadPath:"/locales/{{lng}}/{{ns}}.json"}});`: "http://h/locales/en/translation.json",
		`class S { base = "/v1"; load(id) { return fetch(this.base + "/items/" + id); } run() { this.load("abc"); } }`:                                                                                       "http://h/v1/items/abc",
		`const CHUNKS={a:"a-1F9C",b:"b-927B"};const v=document.body.dataset.v;import(` + "`./chunks/${CHUNKS[v]}.js`" + `);`:                                                                                 "http://h/app/chunks/b-927B.js",
	} {
		r := Analyze([]byte(src), u, u, Options{})
		var got []string
		for _, c := range r.Candidates {
			got = append(got, c.URL)
		}
		if !strings.Contains(strings.Join(got, " ")+" ", want+" ") {
			t.Errorf("%s:\n  want %s, got %v", src, want, got)
		}
	}
}

func TestRuntimeBaseWithBareFile(t *testing.T) {
	s, _ := url.Parse("http://h/dist/index.8fa0.js")
	p, _ := url.Parse("http://h/page/x")
	src := `function getBundleURL(){try{throw new Error}catch(e){var m=(""+e.stack).match(/https?:\/\/[^)\n]+/g);if(m)return m[0].replace(/\/[^/]+$/,"")+"/"}return"/"}
var bundleURL=getBundleURL();function loadJS(u){var s=document.createElement("script");s.src=u;document.head.appendChild(s)}
loadJS(bundleURL+"Gamma.c1f8.js");`
	for _, c := range Analyze([]byte(src), s, p, Options{}).Candidates {
		if c.URL == "http://h/dist/Gamma.c1f8.js" {
			return
		}
	}
	t.Error("the chunk was not resolved against the script's directory")
}

// Query parameter names passed beside a URL are reported with it.
func TestQueryKeys(t *testing.T) {
	u, _ := url.Parse("http://h/app/")
	for src, want := range map[string]string{
		`axios.get("/api/search", {params: {q: term, page: 2, sort: "asc"}});`:                               "q,page,sort",
		`this.http.get("/rest/products/search", {params: new HttpParams().set("q", s).append("limit", n)});`: "q,limit",
		`const p = new URLSearchParams({from: a, to: b}); axios.get("/api/report", {params: p});`:            "from,to",
		`$.get("/api/items", {category: c, tag: t});`:                                                        "category,tag",
	} {
		var got []string
		for _, c := range Analyze([]byte(src), u, u, Options{}).Candidates {
			if c.Kind == "api" && len(c.QueryKeys) > 0 {
				got = c.QueryKeys
			}
		}
		if strings.Join(got, ",") != want {
			t.Errorf("%s:\n  query keys %v, want %s", src, got, want)
		}
	}
	// In the URL itself: fetch(url + "?" + new URLSearchParams({...})).
	src := `fetch("/api/export?" + new URLSearchParams({format: f, range: r}));`
	found := false
	for _, c := range Analyze([]byte(src), u, u, Options{}).Candidates {
		if strings.Contains(c.URL, "format={format}") && strings.Contains(c.URL, "range={range}") {
			found = true
		}
	}
	if !found {
		t.Error("URLSearchParams in a URL did not give a template with its names")
	}
}

// A constructor's options name where the object sends its requests.
func TestConstructorOptionURL(t *testing.T) {
	u, _ := url.Parse("http://h/app/")
	for src, want := range map[string]string{
		"var j$={hostServer:\".\"};uploader=new js({url:j$.hostServer+`/file-upload`,allowedMimeType:[`application/pdf`],maxFileSize:1e5});": "POST http://h/app/file-upload",
		`new Dropzone("#zone", {url: "/api/attachments", maxFilesize: 2});`:                                                                  "POST http://h/api/attachments",
		`const client = new ApiClient({endpoint: "/api/v3/graph"});`:                                                                         " http://h/api/v3/graph",
	} {
		var got []string
		for _, c := range Analyze([]byte(src), u, u, Options{}).Candidates {
			got = append(got, c.Method+" "+c.URL)
		}
		if !strings.Contains(strings.Join(got, "|")+"|", want+"|") {
			t.Errorf("%s:\n  want %q, got %v", src, want, got)
		}
	}
	// "target" and "action" are ordinary words: a value that is not an
	// endpoint is not reported.
	for _, c := range Analyze([]byte(`new Tooltip({target: "#help", action: "hover"});`), u, u, Options{}).Candidates {
		t.Errorf("reported %s", c.URL)
	}
}
