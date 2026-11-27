package jsx

import (
	"bytes"
	"net/url"
	"strings"
	"testing"

	"github.com/theLabXHQ/pauk/internal/discover"
)

var fuzzSeeds = []string{
	``,
	`fetch("/api/users")`,
	`fetch("/api/login", {method: "post", headers: {"Content-Type": "application/json"}, body: JSON.stringify({user: u})})`,
	"fetch(`${BASE}/v1/things/${thing.id}?q=${encodeURIComponent(q)}`)",
	`const api = axios.create({baseURL: "https://api.example.com/v2"}); api.get("/users"); api.post("orders", {sku: s})`,
	`var x = new XMLHttpRequest(); x.open("POST", "/xhr/save", true); x.setRequestHeader("X-CSRF", t)`,
	`$.ajax({url: "/jq/ajax", type: "POST", data: {q: 1}}); $.getJSON("/jq/json")`,
	`new WebSocket("wss://" + location.host + "/ws"); new EventSource("/events"); navigator.sendBeacon("/b", d)`,
	`import("./chunk-a.js"); new Worker("w.js"); navigator.serviceWorker.register("/sw.js"); importScripts("a.js")`,
	`location.href = "/l2"; window.open("/l8"); history.pushState({}, "", "/l9")`,
	`const routes = [{path: "/users/:id", component: U, children: [{path: "edit"}]}, {path: "about", component: A}]`,
	`const a = b + "/x"; const b = a + "/y"; fetch("/api/c/" + a)`,
	`fetch(new URL("/nu/a", location.origin)); fetch(new URL("./c.wasm", import.meta.url)); fetch(["/api", id].join("/"))`,
	`r.u=function(e){return"static/js/"+({12:"vendors"}[e]||e)+"."+{12:"aaa",56:"ccc"}[e]+".chunk.js"},r.p="/assets/"`,
	`d.u=function(e){return 4712===e?"static/chunks/4712-0a.js":"static/chunks/"+(({1:"fw"})[e]||e)+"."+({1:"x1"})[e]+".js"},d.p="/_next/";`,
	`self.__BUILD_MANIFEST=function(s,a){return{__rewrites:{afterFiles:[{source:"/o/:s"}]},"/":[s,"static/chunks/pages/index.js"],"/b/[slug]":[s,a],sortedPages:["/","/_app"]}}("static/chunks/s.js","static/css/a.css")`,
	`self.__SSG_MANIFEST=new Set(["/blog/[slug]"])`,
	`const __vite__mapDeps=(i,m=__vite__mapDeps,d=(m.f||(m.f=["assets/S-C3.js","assets/S-E5.css"])))=>i.map(i=>d[i]);`,
	"var a = 'oops\nvar b = \"/api/after\"; var c = `unclosed ${ \"/api/in/template\" ",
	"var a = ` ; var b = '/api/after/backtick';",
	`var r=/["'\/]+/g, s="/after/re", q = a / b / c; x = y++ / 2;`,
	`<!DOCTYPE html><html><script>var u = "/api/from/html"; it's broken</script></html>`,
	"var a=1;\n//# sourceMappingURL=main.js.map\n/*# sourceMappingURL=x.map */",
	`var s = "text/html", d = "1/2/2024", r = "a/b", ok = "api/v1/users", z = "//cdn.example.com/x.js";`,
	"var t3 = `outer ${`/inner/${x}/y`} z`; class A { #p = `/c/${this.#p}`; static { fetch(A.x) } }",
	`fetch(a ? b ? "/1/a" : "/2/b" : c ? "/3/c" : "/4/d"); fetch((x || "/api/d") + "/p")`,
	`x = {get a(){return fetch("/g")}, [k]: "/computed/key", ...rest}; ({a = "/def/ault"} = y); [p, q = "/arr/def"] = z;`,
	`for (const k in o) fetch("/f/" + k); for (var i = 0; i < 3; i++) fetch("/f/" + i); label: while(1) break label;`,
	"\x00\x00fetch('/nul\x00/x')\x00",
	`fetch("http://[::1]:8080/v6"); fetch("//"); fetch("http://%zz"); fetch("%zz"); fetch("{a}/{b}"); fetch("/a/{b}")`,
	`"\u{110000}\u{}\x\u12" + '\` + "`",
	strings.Repeat("(", 300) + `"/api/deep"` + strings.Repeat(")", 300),
	strings.Repeat("`${", 200),
	strings.Repeat("=/[", 500),
}

func FuzzAnalyze(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add([]byte(s), "https://cdn.example.com/static/js/main.js", "https://app.example.com/dash/home")
	}
	f.Add([]byte(`fetch("/x"); import("./y.js")`), "", "")
	f.Add([]byte(`fetch("x")`), "/relative/base.js", "mailto:someone@example.com")
	f.Fuzz(func(t *testing.T, src []byte, script, page string) {
		var su, pu *url.URL
		if script != "" {
			su, _ = url.Parse(script)
		}
		if page != "" {
			pu, _ = url.Parse(page)
		}
		backing := make([]byte, len(src)+8)
		copy(backing, src)
		copy(backing[len(src):], "TRAILING")
		in := backing[:len(src)]

		for _, opt := range []Options{{}, {NoAST: true}} {
			r := Analyze(in, su, pu, opt)
			if r == nil {
				t.Fatal("nil result")
			}
			if r.Tier != "A" && r.Tier != "B" {
				t.Fatalf("tier %q", r.Tier)
			}
			if opt.NoAST && r.Tier != "A" {
				t.Fatalf("NoAST gave tier %q", r.Tier)
			}
			if strings.HasPrefix(r.ParseError, "internal error") || strings.HasPrefix(r.ParseError, "string scan") || strings.HasPrefix(r.ParseError, "ast analysis") {
				t.Fatalf("recovered panic: %s", r.ParseError)
			}
			seen := map[string]bool{}
			for _, c := range r.Candidates {
				if c.URL == "" || len(c.URL) > maxURLLen {
					t.Fatalf("bad URL length %d", len(c.URL))
				}
				if c.Source != "js" || c.Tag == "" || c.Kind == "" {
					t.Fatalf("incomplete candidate %+v", c)
				}
				if strings.IndexByte(c.URL, 0) >= 0 {
					t.Fatalf("NUL in URL %q", c.URL)
				}
				if c.Template && c.Conf != discover.Inferred {
					t.Fatalf("template with confidence %v: %+v", c.Conf, c)
				}
				if !c.Template {
					u, err := url.Parse(c.URL)
					if err != nil || !u.IsAbs() || u.Host == "" {
						t.Fatalf("non-template candidate is not an absolute URL: %q", c.URL)
					}
				}
				key := c.URL + "\x00" + c.Method + "\x00" + c.Tag
				if seen[key] {
					t.Fatalf("duplicate %q", key)
				}
				seen[key] = true
			}
		}
		if !bytes.Equal(backing[:len(src)], src) || string(backing[len(src):]) != "TRAILING" {
			t.Fatal("input modified")
		}
	})
}
