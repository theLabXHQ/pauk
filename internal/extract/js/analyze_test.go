package jsx

import (
	"bytes"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/theLabXHQ/pauk/internal/discover"
)

const (
	testScript = "https://cdn.example.com/static/js/main.js"
	testPage   = "https://app.example.com/dash/home"
)

func mustURL(t testing.TB, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func analyze(t testing.TB, src string, opt Options) *Result {
	t.Helper()
	return Analyze([]byte(src), mustURL(t, testScript), mustURL(t, testPage), opt)
}

// want describes one expected candidate. Empty Tag matches any tag.
type want struct {
	url    string
	tag    string
	method string
	kind   discover.Kind
	conf   discover.Confidence
	tmpl   bool
	hdr    []string
	body   []string
}

func find(r *Result, u, tag string) *discover.Candidate {
	for i := range r.Candidates {
		c := &r.Candidates[i]
		if c.URL == u && (tag == "" || c.Tag == tag) {
			return c
		}
	}
	return nil
}

func dump(r *Result) string {
	var b strings.Builder
	b.WriteString("tier=" + r.Tier + " err=" + r.ParseError + "\n")
	for _, c := range r.Candidates {
		b.WriteString("  " + string(c.Kind) + " [" + c.Method + "] " + c.Tag + " " + c.Conf.String() + " " + c.URL + "\n")
	}
	return b.String()
}

func check(t *testing.T, r *Result, ws []want) {
	t.Helper()
	for _, w := range ws {
		c := find(r, w.url, w.tag)
		if c == nil {
			t.Errorf("missing %s (tag %q)\n%s", w.url, w.tag, dump(r))
			continue
		}
		if c.Source != "js" {
			t.Errorf("%s: Source = %q", w.url, c.Source)
		}
		if c.Method != w.method {
			t.Errorf("%s: Method = %q, want %q", w.url, c.Method, w.method)
		}
		if w.kind != "" && c.Kind != w.kind {
			t.Errorf("%s: Kind = %q, want %q", w.url, c.Kind, w.kind)
		}
		if c.Conf != w.conf {
			t.Errorf("%s: Conf = %v, want %v", w.url, c.Conf, w.conf)
		}
		if c.Template != w.tmpl {
			t.Errorf("%s: Template = %v, want %v", w.url, c.Template, w.tmpl)
		}
		if w.hdr != nil && !reflect.DeepEqual(c.HeaderNames, w.hdr) {
			t.Errorf("%s: HeaderNames = %v, want %v", w.url, c.HeaderNames, w.hdr)
		}
		if w.body != nil && !reflect.DeepEqual(c.BodyKeys, w.body) {
			t.Errorf("%s: BodyKeys = %v, want %v", w.url, c.BodyKeys, w.body)
		}
	}
}

const (
	app = "https://app.example.com"
	cdn = "https://cdn.example.com"
)

func TestSinks(t *testing.T) {
	D, I := discover.Declared, discover.Inferred
	tests := []struct {
		name string
		src  string
		want []want
	}{
		{"fetch plain", `fetch("/api/users")`,
			[]want{{url: app + "/api/users", tag: "fetch", kind: discover.KindAPI, conf: D}}},
		{"fetch relative resolves against page", `fetch("data.json")`,
			[]want{{url: app + "/dash/data.json", tag: "fetch", kind: discover.KindAPI, conf: D}}},
		{"fetch options", `fetch("/api/login", {method: "post", headers: {"Content-Type": "application/json", Authorization: tok}, body: JSON.stringify({user: u, pass: p})})`,
			[]want{{url: app + "/api/login", tag: "fetch", method: "POST", kind: discover.KindAPI, conf: D,
				hdr: []string{"Content-Type", "Authorization"}, body: []string{"user", "pass"}}}},
		{"fetch options via const", `const o = {method: "PUT", headers: new Headers({"X-A": "1"})}; window.fetch("/api/o", o)`,
			[]want{{url: app + "/api/o", tag: "fetch", method: "PUT", conf: D, hdr: []string{"X-A"}}}},
		{"new Request", `const r = new Request("/api/req", {method: "DELETE"}); fetch(r)`,
			[]want{{url: app + "/api/req", tag: "Request", method: "DELETE", kind: discover.KindAPI, conf: D}}},
		{"fetch(new Request) reported once", `fetch(new Request("/api/once", {method: "PATCH"}))`,
			[]want{{url: app + "/api/once", tag: "Request", method: "PATCH", conf: D}}},
		{"xhr", `var x = new XMLHttpRequest(); x.open("POST", "/xhr/save", true); x.setRequestHeader("X-CSRF", t); x.setRequestHeader("Accept", "*/*"); x.send(d)`,
			[]want{{url: app + "/xhr/save", tag: "xhr", method: "POST", kind: discover.KindAPI, conf: D, hdr: []string{"X-CSRF", "Accept"}}}},
		{"xhr get on member receiver", `this.req = new XMLHttpRequest; this.req.open("GET", "/xhr/get"); this.req.setRequestHeader("X-M", 1)`,
			[]want{{url: app + "/xhr/get", tag: "xhr", conf: D, hdr: []string{"X-M"}}}},
		{"axios call with url", `axios("/ax/a")`,
			[]want{{url: app + "/ax/a", tag: "axios", kind: discover.KindAPI, conf: D}}},
		{"axios config", `axios({url: "/ax/users", method: "put", baseURL: "https://api.example.com/v1/", data: {name: n}, headers: {"X-K": k}})`,
			[]want{{url: "https://api.example.com/v1/ax/users", tag: "axios", method: "PUT", conf: D, hdr: []string{"X-K"}, body: []string{"name"}}}},
		{"axios methods", `axios.get("/ax/g"); axios.post("/ax/p", {a: 1, b: 2}, {headers: {H: 1}}); axios.delete("/ax/d"); axios.patch("/ax/pa", data); axios.head("/ax/h"); axios.options("/ax/o"); axios.put("/ax/pu", {z: 1}); axios.request({url: "/ax/r", method: "POST"})`,
			[]want{
				{url: app + "/ax/g", tag: "axios.get", conf: D},
				{url: app + "/ax/p", tag: "axios.post", method: "POST", conf: D, hdr: []string{"H"}, body: []string{"a", "b"}},
				{url: app + "/ax/d", tag: "axios.delete", method: "DELETE", conf: D},
				{url: app + "/ax/pa", tag: "axios.patch", method: "PATCH", conf: D},
				{url: app + "/ax/h", tag: "axios.head", method: "HEAD", conf: D},
				{url: app + "/ax/o", tag: "axios.options", method: "OPTIONS", conf: D},
				{url: app + "/ax/pu", tag: "axios.put", method: "PUT", conf: D, body: []string{"z"}},
				{url: app + "/ax/r", tag: "axios.request", method: "POST", conf: D},
			}},
		{"axios instance with baseURL", `const api = axios.create({baseURL: "https://api.example.com/v2"}); api.get("/users"); api.post("orders", {sku: s}); api({url: "/cfg", method: "delete"})`,
			[]want{
				{url: "https://api.example.com/v2/users", tag: "axios.get", conf: D},
				{url: "https://api.example.com/v2/orders", tag: "axios.post", method: "POST", conf: D, body: []string{"sku"}},
				{url: "https://api.example.com/v2/cfg", tag: "axios", method: "DELETE", conf: D},
			}},
		{"axios instance minified alias and member", `var r = n(123), c = r.create({baseURL: "/backend"}); c.get("/me"); this.http = axios.create({baseURL: "/svc"}); this.http.put("/thing/" + id)`,
			[]want{
				{url: app + "/backend/me", tag: "axios.get", conf: D},
				{url: app + "/svc/thing/{id}", tag: "axios.put", method: "PUT", conf: I, tmpl: true},
			}},
		{"axios defaults", `axios.defaults.baseURL = "/root-api"; axios.get("items")`,
			[]want{{url: app + "/root-api/items", tag: "axios.get", conf: D}}},
		{"jquery", `$.ajax({url: "/jq/ajax", type: "POST", data: {q: 1, r: 2}, headers: {"X-J": 1}}); $.ajax("/jq/ajax2", {method: "DELETE"}); $.get("/jq/get"); $.post("/jq/post", {k: v}); jQuery.getJSON("/jq/json"); $.getScript("/jq/s.js")`,
			[]want{
				{url: app + "/jq/ajax", tag: "$.ajax", method: "POST", conf: D, hdr: []string{"X-J"}, body: []string{"q", "r"}},
				{url: app + "/jq/ajax2", tag: "$.ajax", method: "DELETE", conf: D},
				{url: app + "/jq/get", tag: "$.get", conf: D},
				{url: app + "/jq/post", tag: "$.post", method: "POST", conf: D, body: []string{"k"}},
				{url: app + "/jq/json", tag: "$.getJSON", conf: D},
				{url: app + "/jq/s.js", tag: "$.getScript", kind: discover.KindScript, conf: D},
			}},
		{"jquery minified alias", `k.ajax({url: "/jq/alias", method: "PUT"})`,
			[]want{{url: app + "/jq/alias", tag: "$.ajax", method: "PUT", conf: D}}},
		{"jquery as function parameter", `(function($){ $.get("/jq/param"); $.post("save.php", {a: 1}) })(jQuery)`,
			[]want{
				{url: app + "/jq/param", tag: "$.get", conf: D},
				{url: app + "/dash/save.php", tag: "$.post", method: "POST", conf: D, body: []string{"a"}},
			}},
		{"sendBeacon", `navigator.sendBeacon("/collect", JSON.stringify({ev: e}))`,
			[]want{{url: app + "/collect", tag: "sendBeacon", method: "POST", kind: discover.KindAPI, conf: D, body: []string{"ev"}}}},
		{"websocket", `new WebSocket("wss://rt.example.com/socket"); new WebSocket("/ws/live"); new EventSource("/events")`,
			[]want{
				{url: "wss://rt.example.com/socket", tag: "WebSocket", kind: discover.KindWebSocket, conf: D},
				{url: "wss://app.example.com/ws/live", tag: "WebSocket", kind: discover.KindWebSocket, conf: D},
				{url: app + "/events", tag: "EventSource", kind: discover.KindWebSocket, conf: D},
			}},
		{"dynamic import resolves against script", `import("./chunk-a.js"); import("../lib/b.mjs"); import("react")`,
			[]want{
				{url: cdn + "/static/js/chunk-a.js", tag: "import", kind: discover.KindScript, conf: D},
				{url: cdn + "/static/lib/b.mjs", tag: "import", kind: discover.KindScript, conf: D},
			}},
		{"static import and re-export", `import a from "./dep.js"; export * from "./other.js"; import "side-effect"`,
			[]want{
				{url: cdn + "/static/js/dep.js", tag: "import", kind: discover.KindScript, conf: D},
				{url: cdn + "/static/js/other.js", tag: "import", kind: discover.KindScript, conf: D},
			}},
		{"import template", "import(`./locale/${lang}.js`)",
			[]want{{url: cdn + "/static/js/locale/{lang}.js", tag: "import", kind: discover.KindScript, conf: I, tmpl: true}}},
		{"workers", `new Worker("/w/worker.js"); new SharedWorker("shared.js"); navigator.serviceWorker.register("/sw.js"); importScripts("a.js", "/b.js")`,
			[]want{
				{url: app + "/w/worker.js", tag: "Worker", kind: discover.KindScript, conf: D},
				{url: app + "/dash/shared.js", tag: "SharedWorker", kind: discover.KindScript, conf: D},
				{url: app + "/sw.js", tag: "serviceWorker.register", kind: discover.KindScript, conf: D},
				{url: cdn + "/static/js/a.js", tag: "importScripts", kind: discover.KindScript, conf: D},
				{url: cdn + "/b.js", tag: "importScripts", kind: discover.KindScript, conf: D},
			}},
		{"location", `location = "/l1"; location.href = "/l2"; window.location = "/l3"; window.location.href = "/l4"; document.location.href = "/l5"; location.assign("/l6"); window.location.replace("/l7"); window.open("/l8"); history.pushState({}, "", "/l9"); history.replaceState(null, "", "/l10")`,
			[]want{
				{url: app + "/l1", tag: "location", kind: discover.KindLink, conf: D},
				{url: app + "/l2", tag: "location", conf: D},
				{url: app + "/l3", tag: "location", conf: D},
				{url: app + "/l4", tag: "location", conf: D},
				{url: app + "/l5", tag: "location", conf: D},
				{url: app + "/l6", tag: "location.assign", conf: D},
				{url: app + "/l7", tag: "location.replace", conf: D},
				{url: app + "/l8", tag: "window.open", conf: D},
				{url: app + "/l9", tag: "history.pushState", conf: D},
				{url: app + "/l10", tag: "history.replaceState", conf: D},
			}},
		{"route table", `const routes = [{path: "/users/:id", component: U, children: [{path: "edit", component: E}, {path: "", component: X}]}, {path: "about", component: A}, {path: "*", component: N}]`,
			[]want{
				{url: app + "/users/{id}", tag: "route", kind: discover.KindLink, conf: I, tmpl: true},
				{url: app + "/users/{id}/edit", tag: "route", conf: I, tmpl: true},
				{url: app + "/about", tag: "route", conf: I},
			}},
		{"route object outside array", `jsx(Route, {path: "/settings/profile", element: jsx(P, {})})`,
			[]want{{url: app + "/settings/profile", tag: "route", conf: I}}},
		{"generic client", `this.http.get("/api/v1/items"); client.post("/api/v1/items", {name: n}, {headers: {"X-G": 1}}); svc.delete("api/v1/items/" + id); e.request({url: "/api/v1/req", method: "PATCH"})`,
			[]want{
				{url: app + "/api/v1/items", tag: "call.get", kind: discover.KindAPI, conf: I},
				{url: app + "/api/v1/items", tag: "call.post", method: "POST", conf: I, hdr: []string{"X-G"}, body: []string{"name"}},
				{url: app + "/dash/api/v1/items/{id}", tag: "call.delete", method: "DELETE", conf: I, tmpl: true},
				{url: app + "/api/v1/req", tag: "call.request", method: "PATCH", conf: I},
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := analyze(t, tc.src, Options{})
			if r.Tier != "B" || r.ParseError != "" {
				t.Fatalf("tier %q, error %q", r.Tier, r.ParseError)
			}
			check(t, r, tc.want)
		})
	}
}

func TestSinkNegatives(t *testing.T) {
	src := `
m.get("content-type"); params.get("id"); cache.delete(key); map.get("text/html"); s.get("a/b");
import("react"); import x from "lodash/fp";
x.open(a, b); dialog.open("big", "modal");
var location = "/not-a-nav"; function f(location){ location = "/also-not" }
fetch(u); fetch(a + b); axios.get(cfg.url); fetch(new URL(l.pathname + l.search, location.origin));
(function(){ var $ = new Map(); $.get("filename"); $.post("assetInfo") })();
var ids = ["next/dist/client/a.js", "next/dist/client/b.js"], errs = [{path: "email", message: "bad"}];
location.href = "javascript:void(0)"; location.href = "#top"; window.open("about:blank");
`
	r := analyze(t, src, Options{})
	if r.Tier != "B" {
		t.Fatalf("tier %q: %s", r.Tier, r.ParseError)
	}
	for _, c := range r.Candidates {
		if c.Tag != "string" {
			t.Errorf("unexpected sink candidate: %+v", c)
		}
		if strings.Contains(c.URL, "not") || strings.Contains(c.URL, "lodash") {
			// plain string candidates for these are acceptable, navigation is not
			if c.Tag == "location" {
				t.Errorf("unexpected navigation: %+v", c)
			}
		}
	}
}

func TestEvaluator(t *testing.T) {
	D, I := discover.Declared, discover.Inferred
	tests := []struct {
		name string
		src  string
		want []want
		not  []string
	}{
		{"string literal escapes", `fetch("\/api\/esc\x2fa/b")`,
			[]want{{url: app + "/api/esc/a/b", tag: "fetch", conf: D}}, nil},
		{"template without holes", "fetch(`/api/plain`)",
			[]want{{url: app + "/api/plain", tag: "fetch", conf: D}}, nil},
		{"template with holes", "fetch(`/api/users/${userId}/posts/${post.id}`)",
			[]want{{url: app + "/api/users/{userId}/posts/{id}", tag: "fetch", conf: I, tmpl: true}}, nil},
		{"concatenation", `fetch("/api/" + "v1" + "/users/" + id + "/posts")`,
			[]want{{url: app + "/api/v1/users/{id}/posts", tag: "fetch", conf: I, tmpl: true}},
			[]string{app + "/posts", app + "/users/", app + "/api/"}},
		{"parenthesised", `fetch(("/api/p") + ("/q"))`,
			[]want{{url: app + "/api/p/q", tag: "fetch", conf: D}}, nil},
		{"conditional gives two", `fetch(admin ? "/api/admin/list" : "/api/user/list")`,
			[]want{{url: app + "/api/admin/list", tag: "fetch", conf: D}, {url: app + "/api/user/list", tag: "fetch", conf: D}}, nil},
		{"conditional inside concatenation", `fetch("/api/" + (v2 ? "v2" : "v1") + "/items")`,
			[]want{{url: app + "/api/v2/items", tag: "fetch", conf: D}, {url: app + "/api/v1/items", tag: "fetch", conf: D}}, nil},
		{"const propagation", `const BASE = "https://api.example.com"; const V = BASE + "/v3"; function f(){ return fetch(V + "/things") }`,
			[]want{{url: "https://api.example.com/v3/things", tag: "fetch", conf: D}}, nil},
		{"var assigned once later", `var u; u = "/api/late"; fetch(u)`,
			[]want{{url: app + "/api/late", tag: "fetch", conf: D}}, nil},
		{"reassigned variable is a hole", `let p = "/api/a"; p = "/api/b"; fetch(p + "/x")`,
			[]want{{url: "{p}/x", tag: "fetch", conf: I, tmpl: true}}, []string{app + "/api/a/x", app + "/api/b/x"}},
		{"cyclic constants terminate", `const a = b + "/x"; const b = a + "/y"; fetch("/api/c/" + a)`,
			[]want{{url: app + "/api/c/{a}/y/x", tag: "fetch", conf: I, tmpl: true}}, nil},
		{"object member", `const API = {base: "/api/v2", paths: {users: "/users"}}; fetch(API.base + API.paths.users); fetch(API["base"] + "/idx")`,
			[]want{{url: app + "/api/v2/users", tag: "fetch", conf: D}, {url: app + "/api/v2/idx", tag: "fetch", conf: D}}, nil},
		{"unknown member becomes named hole", `fetch(config.apiRoot + "/api/things")`,
			[]want{
				{url: "{apiRoot}/api/things", tag: "fetch", conf: I, tmpl: true},
				{url: app + "/api/things", tag: "fetch", conf: I},
			}, nil},
		{"unknown base variable", `const baseUrl = getBase(); fetch(baseUrl + "/api/x/" + id)`,
			[]want{
				{url: "{baseUrl}/api/x/{id}", tag: "fetch", conf: I, tmpl: true},
				{url: app + "/api/x/{id}", tag: "fetch", conf: I, tmpl: true},
			}, nil},
		{"location origin and host", `fetch(location.origin + "/o1"); fetch(window.location.origin + "/o2"); fetch("https://" + location.host + "/o3"); new WebSocket("wss://" + window.location.host + "/o4"); fetch(location.protocol + "//" + location.hostname + "/o5")`,
			[]want{
				{url: app + "/o1", tag: "fetch", conf: D},
				{url: app + "/o2", tag: "fetch", conf: D},
				{url: app + "/o3", tag: "fetch", conf: D},
				{url: "wss://app.example.com/o4", tag: "WebSocket", conf: D},
				{url: app + "/o5", tag: "fetch", conf: D},
			}, nil},
		{"concat method", `fetch("/api/".concat(ver, "/list")); fetch("".concat("/api/c", "/d"))`,
			[]want{
				{url: app + "/api/{ver}/list", tag: "fetch", conf: I, tmpl: true},
				{url: app + "/api/c/d", tag: "fetch", conf: D},
			}, nil},
		{"array join", `fetch(["/api", "j", id].join("/"))`,
			[]want{{url: app + "/api/j/{id}", tag: "fetch", conf: I, tmpl: true}}, nil},
		{"new URL", `fetch(new URL("/nu/a", location.origin)); fetch(new URL("b.json", "https://data.example.com/dir/")); fetch(new URL("./c.wasm", import.meta.url)); fetch(new URL("/nu/d", base).href)`,
			[]want{
				{url: app + "/nu/a", tag: "fetch", conf: D},
				{url: "https://data.example.com/dir/b.json", tag: "fetch", conf: D},
				{url: cdn + "/static/js/c.wasm", tag: "fetch", conf: D},
				{url: "{base}/nu/d", tag: "fetch", conf: I, tmpl: true},
				{url: app + "/nu/d", tag: "fetch", conf: I},
			}, nil},
		{"encodeURIComponent keeps the name", `fetch("/api/search?q=" + encodeURIComponent(query) + "&p=" + String(page))`,
			[]want{{url: app + "/api/search?q={query}&p={page}", tag: "fetch", conf: I, tmpl: true}}, nil},
		{"logical or default", `fetch((window.API_URL || "/api/default") + "/ping")`,
			[]want{{url: app + "/api/default/ping", tag: "fetch", conf: D}}, nil},
		{"call result hole", `fetch("/api/item/" + getId() + "/" + this.kind)`,
			[]want{{url: app + "/api/item/{getId}/{kind}", tag: "fetch", conf: I, tmpl: true}}, nil},
		{"pure unknown is dropped", `fetch(url); fetch(a + b); fetch(x.y)`, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := analyze(t, tc.src, Options{})
			if r.Tier != "B" || r.ParseError != "" {
				t.Fatalf("tier %q, error %q", r.Tier, r.ParseError)
			}
			check(t, r, tc.want)
			for _, u := range tc.not {
				if c := find(r, u, ""); c != nil {
					t.Errorf("unexpected candidate %+v", *c)
				}
			}
			if tc.want == nil && len(r.Candidates) != 0 {
				t.Errorf("want no candidates, got\n%s", dump(r))
			}
		})
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		s    string
		want strClass
	}{
		// true positives
		{"https://example.com/a", clsAbs},
		{"http://localhost:8080/x", clsAbs},
		{"HTTPS://Example.COM", clsAbs},
		{"wss://rt.example.com/socket", clsAbs},
		{"ws://10.0.0.1:9000", clsAbs},
		{"//cdn.example.com/lib.js", clsProtoRel},
		{"/api/users", clsRoot},
		{"/api/users?id=1&x=(2)", clsRoot},
		{"/login", clsRoot},
		{"/users/:id/edit", clsRoot},
		{"/static/app.js", clsRoot},
		{"./chunk.js", clsRel},
		{"../img/logo.png", clsRel},
		{"./api", clsRel},
		{"main.js", clsRel},
		{"js/app.min.js", clsRel},
		{"data/config.json", clsRel},
		{"docs/changelog.txt", clsRel},
		// names of a source tree standing alone
		{"package.json", clsNone},
		{"CMakeLists.txt", clsNone},
		{"changelog.txt", clsNone},
		{"app.component.ts", clsNone},
		{"matomo.php", clsNone},
		{"index.php?id=3", clsRel},
		{"login.aspx", clsRel},
		{"do/submit.action", clsRel},
		{"submit.do", clsRel},
		{"schema.graphql", clsRel},
		{"app.js.map", clsRel},
		{"sitemap.xml", clsRel},
		{"page.jsp", clsRel},
		{"api/v1/users", clsAPI},
		{"api/users", clsAPI},
		{"rest/items/list", clsAPI},
		{"v2/accounts", clsAPI},
		{"wp-json/wp/v2/posts", clsAPI},
		{"api/v1/users?active=1", clsAPI},
		// false positives that must be rejected
		{"text/html", clsNone},
		{"application/json", clsNone},
		{"application/x-www-form-urlencoded", clsNone},
		{"application/graphql", clsNone},
		{"image/svg+xml", clsNone},
		{"multipart/form-data", clsNone},
		{"text/plain;charset=UTF-8", clsNone},
		{"1/2/2024", clsNone},
		{"2024/01/02", clsNone},
		{"MM/DD/YYYY", clsNone},
		{"dd/MM/yyyy", clsNone},
		{"a/b", clsNone},
		{"x/y/z", clsNone},
		{"n/a", clsNone},
		{"and/or", clsNone},
		{"/", clsNone},
		{"//", clsNone},
		{"/*", clsNone},
		{"// comment text", clsNone},
		{"//comment", clsNone},
		{"/a", clsNone},
		{"/^[a-z]+$/", clsNone},
		{"/\\d+/", clsNone},
		{"/(foo|bar)/", clsNone},
		{"/[^/]+/", clsNone},
		{"^/api/.*$", clsNone},
		{"/foo.*bar/", clsNone},
		{"/1/2", clsNone},
		{"div > a", clsNone},
		{".btn-primary", clsNone},
		{"#main .nav", clsNone},
		{"ul li a", clsNone},
		{"a.active", clsNone},
		{"input[type=text]", clsNone},
		{"</div>", clsNone},
		{"<a href='/x'>", clsNone},
		{"http://", clsNone},
		{"https://", clsNone},
		{"http://www.w3.org/2000/svg", clsNone},
		{"http://www.w3.org/1999/xlink", clsNone},
		{"node.js", clsNone},
		{"Vue.js", clsNone},
		{"1.2.3", clsNone},
		{"e.target.value", clsNone},
		{"foo.bar", clsNone},
		{"example.com", clsNone},
		{"lodash/fp/map", clsNone},
		{"common/errors/notFound", clsNone},
		{"@babel/runtime/helpers", clsNone},
		{"next/dist/compiled/@opentelemetry/api", clsNone},
		{"pkg/dist/api", clsNone},
		{"./node_modules/.pnpm/undici@6.21.0/node_modules/undici/lib/global.js", clsNone},
		{"node_modules/react/index.js", clsNone},
		{"M0 0L10 10z", clsNone},
		{"50%/2", clsNone},
		{"rgba(0,0,0,.5)", clsNone},
		{"a", clsNone},
		{"", clsNone},
		{"./", clsNone},
		{"../", clsNone},
		{"use strict", clsNone},
		{"Y/N", clsNone},
		{"km/h", clsNone},
	}
	for _, tc := range tests {
		if got := classify(tc.s); got != tc.want {
			t.Errorf("classify(%q) = %d, want %d", tc.s, got, tc.want)
		}
	}
}

func TestTierAStrings(t *testing.T) {
	src := `var a = "https://api.example.com/v1/ping", b = '//static.example.com/x.js', c = "/admin/panel",
d = "partials/menu.html", e = "api/v2/orders", f = "text/html", g = "1/2/2024", h = "a/b", i = "./rel/x.json",
j = "/users/:id/files", k = "\/escaped\/path", l = "ws://sock.example.com/ws";
var t = ` + "`/api/users/${u.id}/avatar`" + `, t2 = ` + "`${host}/api/tmpl/${id}`" + `, t3 = ` + "`outer ${`/inner/${x}/y`} z`" + `;
var re = /"\/not\/a\/string"/g, q = x / 2 / y, s = "/after/regex";`
	r := analyze(t, src, Options{NoAST: true})
	if r.Tier != "A" || r.ParseError != "" {
		t.Fatalf("tier %q, error %q", r.Tier, r.ParseError)
	}
	D, I := discover.Declared, discover.Inferred
	check(t, r, []want{
		{url: "https://api.example.com/v1/ping", tag: "string", kind: discover.KindAPI, conf: D},
		{url: "https://static.example.com/x.js", tag: "string", kind: discover.KindScript, conf: I},
		{url: app + "/admin/panel", tag: "string", kind: discover.KindLink, conf: I},
		{url: app + "/dash/partials/menu.html", tag: "string", conf: I},
		{url: app + "/api/v2/orders", tag: "string", kind: discover.KindAPI, conf: I},
		{url: app + "/dash/rel/x.json", tag: "string", conf: I},
		{url: app + "/users/{id}/files", tag: "string", conf: I, tmpl: true},
		{url: app + "/escaped/path", tag: "string", conf: I},
		{url: "ws://sock.example.com/ws", tag: "string", kind: discover.KindWebSocket, conf: D},
		{url: app + "/api/users/{id}/avatar", tag: "string", kind: discover.KindAPI, conf: I, tmpl: true},
		{url: "{host}/api/tmpl/{id}", tag: "string", conf: I, tmpl: true},
		{url: app + "/api/tmpl/{id}", tag: "string", conf: I, tmpl: true},
		{url: app + "/inner/{x}/y", tag: "string", conf: I, tmpl: true},
		{url: app + "/after/regex", tag: "string", conf: I},
	})
	if len(r.Candidates) != 14 {
		t.Errorf("want 14 candidates, got %d\n%s", len(r.Candidates), dump(r))
	}
}

func TestSourceMap(t *testing.T) {
	tests := []struct {
		src  string
		want string
	}{
		{"var a=1;\n//# sourceMappingURL=main.js.map", cdn + "/static/js/main.js.map"},
		{"var a=1;\n//@ sourceMappingURL=/maps/old.map\n", cdn + "/maps/old.map"},
		{"var a=1;\n/*# sourceMappingURL=https://maps.example.com/m.map */", "https://maps.example.com/m.map"},
		{"var a=1;\n//# sourceMappingURL=data:application/json;base64,e30=", ""},
		{"var s = '//# sourceMappingURL=fake.map';", ""},
		{"broken ( {\n//# sourceMappingURL=b.map", cdn + "/static/js/b.map"},
	}
	for _, tc := range tests {
		r := analyze(t, tc.src, Options{})
		var got string
		for _, c := range r.Candidates {
			if c.Kind == discover.KindSourceMap {
				got = c.URL
				if c.Conf != discover.Declared {
					t.Errorf("%q: Conf = %v", tc.src, c.Conf)
				}
			}
		}
		if got != tc.want {
			t.Errorf("%q: source map = %q, want %q", tc.src, got, tc.want)
		}
	}
}

func TestWebpackChunks(t *testing.T) {
	I := discover.Inferred
	tests := []struct {
		name   string
		script string
		src    string
		want   []string
		not    []string
	}{
		{"webpack 5 function form", testScript,
			`(()=>{var r={};r.u=function(e){return"static/js/"+({12:"vendors",34:"admin"}[e]||e)+"."+{12:"aaa111",34:"bbb222",56:"ccc333"}[e]+".chunk.js"},r.miniCssF=function(e){return"static/css/"+e+"."+{34:"ddd444"}[e]+".css"},r.p="/assets/"})();`,
			[]string{app + "/assets/static/js/vendors.aaa111.chunk.js", app + "/assets/static/js/admin.bbb222.chunk.js", app + "/assets/static/js/56.ccc333.chunk.js", app + "/assets/static/css/34.ddd444.css"},
			[]string{app + "/assets/static/css/12.undefined.css"}},
		{"webpack 5 arrow form, absolute public path", testScript,
			`var __webpack_require__={};__webpack_require__.p="https://cdn.example.com/build/";__webpack_require__.u=e=>""+e+"."+{101:"h1",202:"h2"}[e]+".js";`,
			[]string{cdn + "/build/101.h1.js", cdn + "/build/202.h2.js"}, nil},
		{"next.js style with special-cased id", testScript,
			`d.u=function(e){return 4712===e?"static/chunks/4712-0a1b.js":"static/chunks/"+(({1:"framework",2:"main"})[e]||e)+"."+({1:"x1",2:"x2",3:"x3"})[e]+".js"},d.p="/_next/";`,
			[]string{app + "/_next/static/chunks/4712-0a1b.js", app + "/_next/static/chunks/framework.x1.js", app + "/_next/static/chunks/main.x2.js", app + "/_next/static/chunks/3.x3.js"}, nil},
		{"webpack 4 jsonpScriptSrc", testScript,
			`function jsonpScriptSrc(chunkId){return __webpack_require__.p+""+({"0":"about","1":"contact"}[chunkId]||chunkId)+"."+{"0":"abc","1":"def"}[chunkId]+".js"} __webpack_require__.p="/dist/";`,
			[]string{app + "/dist/about.abc.js", app + "/dist/contact.def.js"}, nil},
		{"webpack 4 minified inline", testScript,
			`!function(){function o(e){var t=document.createElement("script");t.src=function(e){return i.p+"js/"+({3:"lazy"}[e]||e)+"."+{3:"9f9f",4:"8e8e"}[e]+".js"}(e)}var i={};i.p="/public/"}();`,
			[]string{app + "/public/js/lazy.9f9f.js", app + "/public/js/4.8e8e.js"}, nil},
		{"automatic public path falls back to the script directory", testScript,
			`var r={};r.u=e=>e+"."+{7:"aa",8:"bb"}[e]+".js";var s=document.currentScript.src;r.p=s.replace(/\/[^\/]+$/,"/");`,
			[]string{cdn + "/static/js/7.aa.js", cdn + "/static/js/8.bb.js"}, nil},
		{"automatic public path with nested output dir", testScript,
			`var r={};r.u=e=>"static/js/"+e+"."+{7:"aa"}[e]+".chunk.js";r.p=auto;`,
			[]string{cdn + "/static/js/7.aa.chunk.js"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := Analyze([]byte(tc.src), mustURL(t, tc.script), mustURL(t, testPage), Options{})
			if r.Tier != "B" || r.ParseError != "" {
				t.Fatalf("tier %q, error %q", r.Tier, r.ParseError)
			}
			for _, u := range tc.want {
				kind := discover.KindScript
				if strings.HasSuffix(u, ".css") {
					kind = discover.KindResource
				}
				check(t, r, []want{{url: u, tag: "webpack-chunk", kind: kind, conf: I}})
			}
			for _, u := range tc.not {
				if find(r, u, "") != nil {
					t.Errorf("unexpected %s", u)
				}
			}
			n := 0
			for _, c := range r.Candidates {
				if c.Tag == "webpack-chunk" {
					n++
				}
			}
			if n != len(tc.want) {
				t.Errorf("want %d chunks, got %d\n%s", len(tc.want), n, dump(r))
			}
		})
	}
}

func TestNextBuildManifest(t *testing.T) {
	I := discover.Inferred
	script := "https://assets.example.com/prefix/_next/static/BUILDID/_buildManifest.js"
	plain := `self.__BUILD_MANIFEST={__rewrites:{beforeFiles:[],afterFiles:[{source:"/old-blog/:slug",destination:"/blog/:slug"}],fallback:[]},"/":["static/chunks/pages/index-1a2b.js"],"/_error":["static/chunks/pages/_error-3c4d.js"],"/blog/[slug]":["static/chunks/shared-9z.js","static/css/blog-5e6f.css","static/chunks/pages/blog/[slug]-7g8h.js"],"/docs/[...path]":["static/chunks/pages/docs-aa.js"],sortedPages:["/","/_app","/_error","/blog/[slug]","/docs/[...path]","/pricing"]},self.__BUILD_MANIFEST_CB&&self.__BUILD_MANIFEST_CB();`
	iife := `self.__BUILD_MANIFEST=function(s,a){return{__rewrites:{beforeFiles:[],afterFiles:[],fallback:[]},"/":[s,"static/chunks/pages/index-1a2b.js"],"/account":[s,a,"static/chunks/pages/account-zz.js"],sortedPages:["/","/_app","/account"]}}("static/chunks/shared-9z.js","static/css/acct-11.css"),self.__BUILD_MANIFEST_CB&&self.__BUILD_MANIFEST_CB();`
	ssg := `self.__SSG_MANIFEST=new Set(["/blog/[slug]","/pricing"]);self.__SSG_MANIFEST_CB&&self.__SSG_MANIFEST_CB()`
	next := "https://assets.example.com/prefix/_next/"

	t.Run("plain object", func(t *testing.T) {
		r := Analyze([]byte(plain), mustURL(t, script), mustURL(t, testPage), Options{})
		if r.Tier != "B" || r.ParseError != "" {
			t.Fatalf("tier %q, error %q", r.Tier, r.ParseError)
		}
		check(t, r, []want{
			{url: app + "/", tag: "next-route", kind: discover.KindLink, conf: I},
			{url: app + "/blog/{slug}", tag: "next-route", conf: I, tmpl: true},
			{url: app + "/docs/{path}", tag: "next-route", conf: I, tmpl: true},
			{url: app + "/pricing", tag: "next-route", conf: I},
			{url: app + "/old-blog/{slug}", tag: "next-route", conf: I, tmpl: true},
			{url: next + "static/chunks/pages/index-1a2b.js", tag: "next-chunk", kind: discover.KindScript, conf: I},
			{url: next + "static/chunks/pages/_error-3c4d.js", tag: "next-chunk", kind: discover.KindScript, conf: I},
			{url: next + "static/chunks/shared-9z.js", tag: "next-chunk", conf: I},
			{url: next + "static/css/blog-5e6f.css", tag: "next-chunk", kind: discover.KindResource, conf: I},
			{url: next + "static/chunks/pages/blog/[slug]-7g8h.js", tag: "next-chunk", conf: I},
			{url: next + "static/chunks/pages/docs-aa.js", tag: "next-chunk", conf: I},
		})
		for _, c := range r.Candidates {
			if strings.HasSuffix(c.URL, "/_app") || strings.HasSuffix(c.URL, "/_error") {
				t.Errorf("internal page reported: %s", c.URL)
			}
			if c.Tag == "string" {
				t.Errorf("string-tier duplicate not suppressed: %s", c.URL)
			}
		}
	})
	t.Run("iife with shared chunks", func(t *testing.T) {
		r := Analyze([]byte(iife), mustURL(t, script), mustURL(t, testPage), Options{})
		if r.Tier != "B" || r.ParseError != "" {
			t.Fatalf("tier %q, error %q", r.Tier, r.ParseError)
		}
		check(t, r, []want{
			{url: app + "/", tag: "next-route", conf: I},
			{url: app + "/account", tag: "next-route", conf: I},
			{url: next + "static/chunks/shared-9z.js", tag: "next-chunk", conf: I},
			{url: next + "static/css/acct-11.css", tag: "next-chunk", kind: discover.KindResource, conf: I},
			{url: next + "static/chunks/pages/account-zz.js", tag: "next-chunk", conf: I},
			{url: next + "static/chunks/pages/index-1a2b.js", tag: "next-chunk", conf: I},
		})
	})
	t.Run("ssg manifest, no _next in script URL", func(t *testing.T) {
		r := analyze(t, ssg+";"+plain, Options{})
		check(t, r, []want{
			{url: app + "/blog/{slug}", tag: "next-route", conf: I, tmpl: true},
			{url: app + "/pricing", tag: "next-route", conf: I},
			{url: app + "/_next/static/chunks/pages/index-1a2b.js", tag: "next-chunk", conf: I},
		})
	})
}

func TestViteDeps(t *testing.T) {
	I := discover.Inferred
	src := `const __vite__mapDeps=(i,m=__vite__mapDeps,d=(m.f||(m.f=["assets/Settings-C3d4.js","assets/vendor-A1b2.js","assets/Settings-E5f6.css"])))=>i.map(i=>d[i]);
const S=()=>__vitePreload(()=>import("./Settings-C3d4.js"),__vite__mapDeps([0,1,2]));
const notDeps=["a.js","b.js"], mixed=["assets/x.js", 1];`
	t.Run("script inside assets dir", func(t *testing.T) {
		r := Analyze([]byte(src), mustURL(t, "https://app.example.com/sub/assets/index-Zz99.js"), mustURL(t, "https://app.example.com/sub/"), Options{})
		if r.Tier != "B" || r.ParseError != "" {
			t.Fatalf("tier %q, error %q", r.Tier, r.ParseError)
		}
		check(t, r, []want{
			{url: app + "/sub/assets/Settings-C3d4.js", tag: "vite-dep", kind: discover.KindScript, conf: I},
			{url: app + "/sub/assets/vendor-A1b2.js", tag: "vite-dep", kind: discover.KindScript, conf: I},
			{url: app + "/sub/assets/Settings-E5f6.css", tag: "vite-dep", kind: discover.KindResource, conf: I},
			{url: app + "/sub/assets/Settings-C3d4.js", tag: "import", kind: discover.KindScript, conf: discover.Declared},
		})
		for _, c := range r.Candidates {
			if strings.Contains(c.URL, "/assets/assets/") {
				t.Errorf("doubled directory: %s", c.URL)
			}
			if c.Tag == "vite-dep" && (strings.HasSuffix(c.URL, "/a.js") || strings.HasSuffix(c.URL, "/x.js")) {
				t.Errorf("non-dependency array reported: %s", c.URL)
			}
		}
	})
	t.Run("script elsewhere resolves from origin root", func(t *testing.T) {
		r := Analyze([]byte(src), mustURL(t, "https://app.example.com/entry.js"), nil, Options{})
		check(t, r, []want{{url: app + "/assets/vendor-A1b2.js", tag: "vite-dep", conf: I}})
	})
}

func TestMinifiedOneLine(t *testing.T) {
	src := `!function(e,t){"use strict";var n="/api/v1",r=function(e){return fetch(n+"/users/"+e+"/profile",{method:"GET",headers:{Accept:"application/json"}})},o=/["'\/]+/g,i=t?"/a/b/c":"/d/e/f";e.x=function(a){return a.replace(o,"")/2},e.load=function(){return import("./lazy.7f3a.js")},e.s=function(u){var x=new XMLHttpRequest;x.open("POST",n+"/submit"),x.setRequestHeader("X-Requested-With","XMLHttpRequest"),x.send(u)},fetch(i)}(window,document);
//# sourceMappingURL=app.min.js.map`
	for _, noAST := range []bool{false, true} {
		r := analyze(t, src, Options{NoAST: noAST})
		if r.ParseError != "" {
			t.Fatalf("NoAST=%v: %s", noAST, r.ParseError)
		}
		if noAST {
			if r.Tier != "A" {
				t.Fatalf("tier %q", r.Tier)
			}
			check(t, r, []want{
				{url: app + "/api/v1", tag: "string", conf: discover.Inferred},
				{url: app + "/a/b/c", tag: "string", conf: discover.Inferred},
				{url: app + "/d/e/f", tag: "string", conf: discover.Inferred},
				{url: cdn + "/static/js/lazy.7f3a.js", tag: "string", conf: discover.Inferred},
				{url: cdn + "/static/js/app.min.js.map", tag: "sourceMappingURL", kind: discover.KindSourceMap, conf: discover.Declared},
			})
			continue
		}
		if r.Tier != "B" {
			t.Fatalf("tier %q", r.Tier)
		}
		check(t, r, []want{
			{url: app + "/api/v1/users/{e}/profile", tag: "fetch", conf: discover.Inferred, tmpl: true, hdr: []string{"Accept"}},
			{url: app + "/a/b/c", tag: "fetch", conf: discover.Declared},
			{url: app + "/d/e/f", tag: "fetch", conf: discover.Declared},
			{url: cdn + "/static/js/lazy.7f3a.js", tag: "import", conf: discover.Declared},
			{url: app + "/api/v1/submit", tag: "xhr", method: "POST", conf: discover.Declared, hdr: []string{"X-Requested-With"}},
			{url: app + "/api/v1", tag: "string", conf: discover.Inferred},
			{url: cdn + "/static/js/app.min.js.map", tag: "sourceMappingURL", kind: discover.KindSourceMap, conf: discover.Declared},
		})
		for _, bad := range []string{app + "/users/", app + "/profile", app + "/submit"} {
			if find(r, bad, "") != nil {
				t.Errorf("concatenation fragment reported: %s", bad)
			}
		}
	}
}

func TestBrokenInputFallsBack(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{"truncated", `function load(){ return fetch("/api/truncated/list").then(function(r){ return r.json(`, []string{app + "/api/truncated/list"}},
		{"html served as js", `<!DOCTYPE html><html><body><script>var u = "/api/from/html"; it's broken</script><a href='/x/y'>don't</a></body></html>`, []string{app + "/api/from/html"}},
		{"jsx", `const A = () => <a href="/jsx/link">x</a>; fetch("/api/jsx");`, []string{app + "/api/jsx", app + "/jsx/link"}},
		{"typescript", `let x: string = "/api/ts"; enum E { A }`, []string{app + "/api/ts"}},
		{"unterminated string then more", "var a = 'oops\nvar b = \"/api/after/unterminated\"; var c = `unclosed ${ \"/api/in/template\" ", []string{app + "/api/after/unterminated", app + "/api/in/template"}},
		{"stray backtick", "var a = ` ; var b = '/api/after/backtick'; var c = \"/api/second\";", []string{app + "/api/after/backtick", app + "/api/second"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := analyze(t, tc.src, Options{})
			if r.Tier != "A" {
				t.Errorf("tier = %q, want A", r.Tier)
			}
			if r.ParseError == "" {
				t.Errorf("ParseError is empty")
			}
			for _, u := range tc.want {
				if find(r, u, "string") == nil {
					t.Errorf("missing %s\n%s", u, dump(r))
				}
			}
		})
	}
}

func TestOptionsAndRobustness(t *testing.T) {
	src := `fetch("/api/opt"); var s = "/plain/string";`
	t.Run("NoAST", func(t *testing.T) {
		r := analyze(t, src, Options{NoAST: true})
		if r.Tier != "A" || r.ParseError != "" {
			t.Fatalf("tier %q err %q", r.Tier, r.ParseError)
		}
		if find(r, app+"/api/opt", "string") == nil || find(r, app+"/api/opt", "fetch") != nil {
			t.Errorf("unexpected result\n%s", dump(r))
		}
	})
	t.Run("MaxASTBytes", func(t *testing.T) {
		r := analyze(t, src, Options{MaxASTBytes: 10})
		if r.Tier != "A" || r.ParseError == "" {
			t.Fatalf("tier %q err %q", r.Tier, r.ParseError)
		}
		if find(r, app+"/api/opt", "string") == nil {
			t.Errorf("missing string candidate\n%s", dump(r))
		}
	})
	t.Run("expired budget", func(t *testing.T) {
		r := analyze(t, src, Options{ASTTimeout: 1})
		if r.Tier != "A" || !strings.Contains(r.ParseError, "budget") {
			t.Fatalf("tier %q err %q", r.Tier, r.ParseError)
		}
		if find(r, app+"/plain/string", "string") == nil {
			t.Errorf("missing string candidate\n%s", dump(r))
		}
	})
	t.Run("nil page URL means script URL", func(t *testing.T) {
		r := Analyze([]byte(src), mustURL(t, testScript), nil, Options{})
		if find(r, cdn+"/api/opt", "fetch") == nil {
			t.Errorf("missing\n%s", dump(r))
		}
	})
	t.Run("nil URLs keep absolute results only", func(t *testing.T) {
		r := Analyze([]byte(src+` fetch("https://x.example.com/abs"); fetch(location.origin + "/lo")`), nil, nil, Options{})
		if r.Tier != "B" {
			t.Fatalf("tier %q err %q", r.Tier, r.ParseError)
		}
		if len(r.Candidates) != 2 || find(r, "https://x.example.com/abs", "fetch") == nil || find(r, "{origin}/lo", "fetch") == nil {
			t.Errorf("unexpected\n%s", dump(r))
		}
	})
	t.Run("empty and nil source", func(t *testing.T) {
		for _, s := range [][]byte{nil, {}, []byte(" ")} {
			r := Analyze(s, mustURL(t, testScript), nil, Options{})
			if r == nil || len(r.Candidates) != 0 {
				t.Errorf("unexpected result %+v", r)
			}
		}
	})
	t.Run("source is not modified, even past len", func(t *testing.T) {
		backing := []byte(src + "X-sentinel-after-the-slice")
		in := backing[:len(src)]
		before := append([]byte(nil), backing...)
		Analyze(in, mustURL(t, testScript), nil, Options{})
		if !bytes.Equal(backing, before) {
			t.Errorf("backing array changed")
		}
	})
	t.Run("deep nesting does not crash", func(t *testing.T) {
		deep := strings.Repeat("(", 5000) + `"/api/deep"` + strings.Repeat(")", 5000)
		r := analyze(t, "x="+deep, Options{})
		if find(r, app+"/api/deep", "") == nil {
			t.Errorf("missing\n%s", dump(r))
		}
		long := `fetch("/api/long/"` + strings.Repeat(`+a+"/s"`, 400) + `)`
		r = analyze(t, long, Options{})
		if r.Tier != "B" {
			t.Errorf("tier %q err %q", r.Tier, r.ParseError)
		}
		// tdewolff rejects a single expression with more than about 1000
		// chained operators; the string tier still reports the literals.
		long = `fetch("/api/long/"` + strings.Repeat(`+a+"/s"`, 20000) + `)`
		r = analyze(t, long, Options{})
		if r.Tier != "A" || find(r, app+"/api/long/", "string") == nil {
			t.Errorf("tier %q err %q", r.Tier, r.ParseError)
		}
		nested := strings.Repeat("function f(){", 3000) + `fetch("/api/nested")` + strings.Repeat("}", 3000)
		r = analyze(t, nested, Options{})
		if find(r, app+"/api/nested", "") == nil {
			t.Errorf("missing\n%s", dump(r))
		}
		expo := "var a0='/api/e';"
		for i := 1; i < 60; i++ {
			expo += "var a" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "=a" + strings.TrimLeft(string(rune('0'+(i-1)/10)), "0") + string(rune('0'+(i-1)%10)) + "+a" + strings.TrimLeft(string(rune('0'+(i-1)/10)), "0") + string(rune('0'+(i-1)%10)) + ";"
		}
		analyze(t, expo+"fetch(a59)", Options{})
	})
}

func TestDedupeAndMerge(t *testing.T) {
	src := `fetch("/api/dup"); fetch("/api/dup"); fetch("/api/dup", {method: "POST", headers: {A: 1}}); fetch("/api/dup", {method: "POST", headers: {B: 1}});
var keep = "/api/dup", abs = "https://api.example.com/abs"; this.c.get(abs); this.c.get("https://api.example.com/abs");`
	r := analyze(t, src, Options{})
	count := map[string]int{}
	for _, c := range r.Candidates {
		count[c.URL+"|"+c.Method+"|"+c.Tag]++
	}
	for k, n := range count {
		if n != 1 {
			t.Errorf("%s reported %d times", k, n)
		}
	}
	if count[app+"/api/dup||fetch"] != 1 || count[app+"/api/dup|POST|fetch"] != 1 {
		t.Errorf("missing fetch records\n%s", dump(r))
	}
	if find(r, app+"/api/dup", "string") != nil {
		t.Errorf("string record kept although a sink found the same URL")
	}
	check(t, r, []want{
		{url: app + "/api/dup", tag: "fetch", method: "", conf: discover.Declared},
		// the generic sink is Inferred, the absolute literal Declared: the
		// merged record keeps the sink detail and the higher confidence.
		{url: "https://api.example.com/abs", tag: "call.get", conf: discover.Declared},
	})
	for _, c := range r.Candidates {
		if c.URL == app+"/api/dup" && c.Method == "POST" && !reflect.DeepEqual(c.HeaderNames, []string{"A", "B"}) {
			t.Errorf("headers not merged: %v", c.HeaderNames)
		}
	}
}

func TestScannerResync(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
		not  []string
	}{
		{"regex with quotes", `var r=/["']/g, s="/after/re1";`, []string{"/after/re1"}, nil},
		{"regex with slash in class", `x=y.replace(/[/"]+/g,""); s="/after/re2";`, []string{"/after/re2"}, nil},
		{"division is not a regex", `a=b/c; s="/after/div"; d=e/f;`, []string{"/after/div"}, nil},
		{"division after paren", `a=(b)/2+"/after/paren".length/3;`, []string{"/after/paren"}, nil},
		{"regex after return", `function f(){return /'/.test(x)} s="/after/ret";`, []string{"/after/ret"}, nil},
		{"comment with quote", "// it's a comment\nvar s='/after/comment';", []string{"/after/comment"}, nil},
		{"block comment with quote", "/* don't */ var s='/after/block';", []string{"/after/block"}, nil},
		{"string inside comment is ignored", "// var s='/in/comment';\n/* '/in/block' */", nil, []string{"/in/comment", "/in/block"}},
		{"escaped quote", `var s='it\'s', u="/after/escape";`, []string{"/after/escape"}, nil},
		{"line continuation", "var s='/multi\\\n/line';", []string{"/multi/line"}, nil},
		{"template with object literal inside substitution", "var s=`/tpl/${f({a:{b:1}})}/end`;", []string{"/tpl/{expr}/end"}, nil},
		{"string inside substitution", "var s=`x ${g('/inside/sub')} y`;", []string{"/inside/sub"}, nil},
		{"postfix increment then division", `i++/2; s="/after/incr";`, []string{"/after/incr"}, nil},
		{"unterminated regex-looking slash", "a = b\n/ c; s='/after/slash';", []string{"/after/slash"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := analyze(t, tc.src, Options{NoAST: true})
			for _, p := range tc.want {
				if find(r, app+p, "") == nil {
					t.Errorf("missing %s\n%s", p, dump(r))
				}
			}
			for _, p := range tc.not {
				if find(r, app+p, "") != nil {
					t.Errorf("unexpected %s", p)
				}
			}
		})
	}
}

// TestResolveFastMatchesSlow checks that the allocation-saving fast path
// returns exactly what net/url would.
func TestResolveFastMatchesSlow(t *testing.T) {
	bases := []string{testPage, "http://h.example:8080/a/b?x=1#f", "https://u:p@h.example/", "ws://h.example/x", "/relative"}
	refs := []string{"/a", "/a/b.c/d-e_f", "/a//b", "/a/./b", "/a/../b", "/.well-known/x", "/a?x=1&y=2", "/a?x=/./b", "/a?x=1?y", "/a#frag",
		"/a b", "/a%20b", "/a/" + hole("id") + "/b", "/" + hole("a") + "?q=" + hole("q"), "/a:b", "/a/b/", "//host/x", "/ünï", "/a=b", "/a&b"}
	for _, bs := range bases {
		b := mustURL(t, bs)
		for _, ref := range refs {
			fast, ok := resolveFast(b, ref)
			if !ok {
				continue
			}
			r, ok2 := resolveRaw(b, ref)
			if !ok2 || render(r.raw) != fast {
				t.Errorf("base %q ref %q: fast %q, slow %v", bs, render(ref), fast, r)
			}
		}
	}
}

// Service classes of Angular-style applications keep their base path in a
// class field and build request URLs from it.
func TestClassFields(t *testing.T) {
	r := analyze(t, "var env={production:true};"+
		"var A=(()=>{class e{http=inject(H);hostServer=env.hostServer;host=this.hostServer+`/api/Feedbacks`;"+
		"find(a){return this.http.get(this.host+`/`,{params:a})}"+
		"del(a){return this.http.delete(`${this.host}/${a}`)}"+
		"save(a){return this.http.post(this.host+`/`,a)}}return e})();"+
		"class B{constructor(h){this.http=h;this.base='/v2/orders'}"+
		"list(){return this.http.get(this.base+'/open')}}"+
		"class C{constructor(h){this.http=h;this.base='/first'}"+
		"set(){this.base='/second'}"+
		"list(){return this.http.get(this.base+'/items')}}", Options{})
	check(t, r, []want{
		{url: "https://app.example.com/api/Feedbacks/", tag: "call.get", kind: discover.KindAPI},
		{url: "https://app.example.com/api/Feedbacks/", tag: "call.post", method: "POST", kind: discover.KindAPI},
		{url: "https://app.example.com/api/Feedbacks/{a}", tag: "call.delete", method: "DELETE", kind: discover.KindAPI, tmpl: true},
		{url: "https://app.example.com/v2/orders/open", tag: "call.get", kind: discover.KindAPI},
	})
	// A field written twice is not a constant: neither value may be used.
	for _, c := range r.Candidates {
		if strings.Contains(c.URL, "/first/items") || strings.Contains(c.URL, "/second/items") {
			t.Errorf("a field assigned twice was treated as constant: %s\n%s", c.URL, dump(r))
		}
	}
}

func TestGraphQLSignalRNextData(t *testing.T) {
	page := mustURL(t, "https://app.example.com/shop/")
	src := []byte("const Q = gql`\n  query Orders($first: Int, $after: String) {\n    orders(first: $first, after: $after) { edges { node { id total } } }\n    me: viewer { name }\n  }\n`;\n" +
		"const M = \"mutation AddItem($id: ID!) { addItem(id: $id) { ok } removeAll }\";\n" +
		"const D = {kind:\"Document\",definitions:[{kind:\"OperationDefinition\",operation:\"subscription\",name:{kind:\"Name\",value:\"OnOrder\"},selectionSet:{kind:\"SelectionSet\",selections:[{kind:\"Field\",name:{kind:\"Name\",value:\"orderPlaced\"}}]}}]};\n" +
		"const notGql = \"the query { is } not a document; it is prose\";\n" +
		"const c = new signalR.HubConnectionBuilder().withUrl(\"/hubs/chat\").build();\n")
	res := Analyze(src, mustURL(t, "https://app.example.com/static/app.js"), page, Options{})
	got := map[string]discover.Candidate{}
	for _, c := range res.Candidates {
		got[c.Method+" "+c.URL] = c
	}
	q, ok := got[" graphql:query:Orders"]
	if !ok || q.Kind != discover.KindGraphQL || strings.Join(q.BodyKeys, ",") != "orders,viewer" || strings.Join(q.HeaderNames, ",") != "first,after" {
		t.Errorf("query: %+v (found=%v)", q, ok)
	}
	if m := got[" graphql:mutation:AddItem"]; strings.Join(m.BodyKeys, ",") != "addItem,removeAll" {
		t.Errorf("mutation: %+v", m)
	}
	if d := got[" graphql:subscription:OnOrder"]; strings.Join(d.BodyKeys, ",") != "orderPlaced" {
		t.Errorf("pre-parsed document: %+v", d)
	}
	for k := range got {
		if strings.HasPrefix(k, " graphql:") && !strings.Contains(k, "Orders") && !strings.Contains(k, "AddItem") && !strings.Contains(k, "OnOrder") {
			t.Errorf("prose taken for GraphQL: %s", k)
		}
	}
	if c, ok := got[" wss://app.example.com/hubs/chat"]; !ok || c.Tag != "signalr" {
		t.Errorf("SignalR hub not found: %v", keysOf(got))
	}
	if _, ok := got["POST https://app.example.com/hubs/chat/negotiate?negotiateVersion=1"]; !ok {
		t.Errorf("SignalR negotiate not found: %v", keysOf(got))
	}

	man := []byte(`self.__BUILD_MANIFEST={"/":["static/chunks/pages/index-1.js"],"/about":["static/chunks/pages/about-2.js"],"/post/[slug]":["static/chunks/pages/post-3.js"],sortedPages:["/","/_app","/about","/post/[slug]"]};`)
	res = Analyze(man, mustURL(t, "https://app.example.com/_next/static/BUILD123/_buildManifest.js"), page, Options{})
	got = map[string]discover.Candidate{}
	for _, c := range res.Candidates {
		got[c.Method+" "+c.URL] = c
	}
	for _, want := range []string{" https://app.example.com/_next/data/BUILD123/index.json", " https://app.example.com/_next/data/BUILD123/about.json", " https://app.example.com/_next/data/BUILD123/post/{slug}.json"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %s in %v", want, keysOf(got))
		}
	}
}

func keysOf(m map[string]discover.Candidate) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Directives and fragment spreads are not fields: Apollo's
// `isLoggedIn @client` had been reported as the fields isLoggedIn and
// client.
func TestGraphQLFieldsSkipDirectivesAndSpreads(t *testing.T) {
	for _, c := range []struct{ doc, want string }{
		{"isLoggedIn @client\n}", "isLoggedIn"},
		{"cartItems @client\n me @include(if: $x) { id }\n}", "cartItems me"},
		{"...LaunchTile\n launch(id: $id) { id }\n}", "launch"},
		{"... on Query { a }\n b\n}", "b"},
		{"onlineUsers\n}", "onlineUsers"},
	} {
		got, ok := gqlFields(c.doc)
		if !ok || strings.Join(got, " ") != c.want {
			t.Errorf("%q: %v %v, want %q", c.doc, got, ok, c.want)
		}
	}
}

// A file's URL built from webpack's public path into a variable, as Create
// React App builds an imported image: the public path the bundle sets is its
// base, also in a module that receives the require function as a parameter.
func TestWebpackPublicPathInVariable(t *testing.T) {
	src := `(()=>{var n={};n.p="/";var m={5:(e,t,n)=>{"use strict";var lf=n.p+"static/media/dog-1.4e2b.png";var gf=[n.p+"static/media/galaxy.a1.jpg"];e.exports={lf:lf,gf:gf}}};})();`
	r := analyze(t, src, Options{})
	// A root-relative public path is relative to the page's origin; the
	// array's literal is also read by the string tier, against the script.
	for _, u := range []string{"https://app.example.com/static/media/dog-1.4e2b.png", "https://cdn.example.com/static/media/galaxy.a1.jpg"} {
		if find(r, u, "") == nil {
			t.Errorf("%s not found\n%s", u, dump(r))
		}
	}
}

// A string looked for in another is not a URL.
func TestPatternArgumentIsNotAURL(t *testing.T) {
	r := analyze(t, `function f(u){ if (u.indexOf("/negotiate?") === -1) { u = u.replace("/old/path", "/new/path"); } return fetch("/api/hub"); }`, Options{})
	for _, u := range []string{"https://app.example.com/negotiate?", "https://app.example.com/old/path"} {
		if find(r, u, "") != nil {
			t.Errorf("%s listed\n%s", u, dump(r))
		}
	}
	if find(r, "https://app.example.com/new/path", "") == nil || find(r, "https://app.example.com/api/hub", "") == nil {
		t.Errorf("the replacement or the request was lost\n%s", dump(r))
	}
}

// A file-system router's dynamic segments are template holes, never a path
// to request as written.
func TestBracketRouteSegments(t *testing.T) {
	r := analyze(t, `(window.__NEXT_P=window.__NEXT_P||[]).push(["/users/[id]",function(){return n(1)}]);
var a="/docs/[...slug]", b="/shop/[[...rest]]/cart";`, Options{})
	for _, c := range r.Candidates {
		if strings.Contains(c.URL, "[") || strings.Contains(c.URL, "%5B") {
			t.Errorf("bracketed segment kept: %s", c.URL)
		}
	}
	for _, u := range []string{app + "/users/{id}", app + "/docs/{slug}", app + "/shop/{rest}/cart"} {
		if c := find(r, u, ""); c == nil || !c.Template {
			t.Errorf("%s: not a template\n%s", u, dump(r))
		}
	}
	if got := colonParams("/a/[0]/b"); got != "/a/[0]/b" {
		t.Errorf("non-identifier segment: %s", got)
	}
}

// A public path assigned from itself (docs.requarks.io's bundle) must not
// recurse without end: it overflowed the stack and killed the crawl.
func TestWebpackPublicPathSelfReference(t *testing.T) {
	r := analyze(t, `var n={};n.p="/assets/";n.p=n.p+"v2/";var lf=n.p+"static/media/dog.png";fetch(lf)`, Options{})
	_ = r
	r = analyze(t, `var n={};n.p=n.p+"x/";var lf=n.p+"static/media/dog.png";fetch(lf)`, Options{})
	_ = r
}
