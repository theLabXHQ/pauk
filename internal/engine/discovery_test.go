package engine

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/theLabXHQ/pauk/internal/output"
)

type reqLog struct {
	mu   sync.Mutex
	seen []string
	body map[string]string
}

func (l *reqLog) note(r *http.Request) string {
	b, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	defer l.mu.Unlock()
	k := r.Method + " " + r.URL.RequestURI()
	l.seen = append(l.seen, k)
	if l.body == nil {
		l.body = map[string]string{}
	}
	l.body[k] = string(b)
	return string(b)
}

func (l *reqLog) count(k string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, s := range l.seen {
		if s == k {
			n++
		}
	}
	return n
}

// POST forms are submitted only with SubmitPOST, once each, with their
// hidden fields; forms that sign in, sign out or destroy are left alone.
func TestPostForms(t *testing.T) {
	var log reqLog
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`
<form method="post" action="/feedback"><input type="hidden" name="csrf" value="tok123"><input name="subject"><input type="email" name="mail"><textarea name="text"></textarea><input type="submit" value="Send"></form>
<form method="post" action="/login"><input name="user"><input type="password" name="pass"></form>
<form method="post" action="/account/delete"><input name="confirm"></form>
<form method="post" action="/cart"><input name="item" value="5"><input type="submit" name="act" value="Remove all"></form>
<form method="post" action="/upload" enctype="multipart/form-data"><input type="file" name="f"></form>
<form method="post" action="/profile" enctype="multipart/form-data"><input name="nick" value="bob"></form>
<a href="/page2">again</a>`))
		case "/page2":
			fmt.Fprint(w, htmlPage(`<form method="post" action="/feedback"><input name="subject"></form>`))
		case "/feedback":
			if r.Method == http.MethodPost {
				http.Redirect(w, r, "/thanks", http.StatusSeeOther)
				return
			}
			http.NotFound(w, r)
		case "/thanks":
			fmt.Fprint(w, htmlPage(`<a href="/after-form">only reachable through the form</a>`))
		case "/after-form", "/profile":
			fmt.Fprint(w, htmlPage("<p>ok "+r.URL.Path+"</p>"))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Soft404 = false })
	for _, k := range log.seen {
		if strings.HasPrefix(k, "POST") {
			t.Fatalf("a POST was sent without SubmitPOST: %s", k)
		}
	}
	log.seen = nil
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Soft404 = false; c.SubmitGET, c.SubmitPOST = true, true })
	if n := log.count("POST /feedback"); n != 1 {
		t.Errorf("POST /feedback sent %d times, want 1", n)
	}
	if b := log.body["POST /feedback"]; !strings.Contains(b, "csrf=tok123") || !strings.Contains(b, "mail=test%40example.com") || !strings.Contains(b, "subject=test") {
		t.Errorf("form body: %q", b)
	}
	if b := log.body["POST /profile"]; !strings.Contains(b, `name="nick"`) || !strings.Contains(b, "bob") {
		t.Errorf("multipart body: %q", b)
	}
	for _, k := range []string{"POST /login", "POST /account/delete", "POST /cart", "POST /upload"} {
		if log.count(k) != 0 {
			t.Errorf("%s was sent", k)
		}
	}
	got := byPath(recs, srv.URL)
	if got["/after-form"].Status != 200 {
		t.Errorf("the page behind the form was not reached: %+v", got["/after-form"])
	}
	if sum.Dispositions["form-not-submitted"] != 4 {
		t.Errorf("forms left alone: %d, want 4", sum.Dispositions["form-not-submitted"])
	}
}

func TestGraphQLOperationsAndIntrospection(t *testing.T) {
	var log reqLog
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body := log.note(r)
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<script src="/app.js"></script>`))
		case "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, "const Q = gql`query Orders($n: Int) { orders(first: $n) { id } }`;\nfetch('/api/graphql', {method: 'POST', body: JSON.stringify({query: Q})});\n")
		case "/api/graphql":
			if r.Method != http.MethodPost || !strings.Contains(body, "__schema") {
				http.Error(w, `{"errors":[{"message":"Must provide query string."}]}`, 400)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":{"__schema":{"queryType":{"name":"Query","fields":[{"name":"orders","args":[{"name":"first"}]},{"name":"secretReport","args":[]}]},"mutationType":{"name":"Mutation","fields":[{"name":"deleteUser","args":[{"name":"id"}]}]},"subscriptionType":null}}}`)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	ops := map[string]output.Record{}
	for _, r := range recs {
		if r.Type == "graphql" {
			ops[r.Tag+" "+r.Attr] = r
		}
	}
	if o, ok := ops["query Orders"]; !ok || o.URL != srv.URL+"/api/graphql" || strings.Join(o.BodyKeys, ",") != "orders" {
		t.Errorf("operation from code: %+v (have %d)", o, len(ops))
	}
	if log.count("POST /api/graphql") != 0 {
		t.Error("introspection was sent without the flag")
	}
	recs, _ = crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.GraphQLIntrospect = true })
	ops = map[string]output.Record{}
	for _, r := range recs {
		if r.Type == "graphql" {
			ops[r.Tag+" "+r.Attr] = r
		}
	}
	if log.count("POST /api/graphql") != 1 {
		t.Errorf("introspection sent %d times", log.count("POST /api/graphql"))
	}
	for _, want := range []string{"query secretReport", "mutation deleteUser"} {
		if o, ok := ops[want]; !ok || o.Source != "introspection" {
			t.Errorf("%s not reported from the schema: %+v", want, o)
		}
	}
	if o := ops["mutation deleteUser"]; strings.Join(o.HeaderNames, ",") != "id" {
		t.Errorf("arguments: %v", o.HeaderNames)
	}
}

func TestSocketIONextAndYAML(t *testing.T) {
	var log reqLog
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<div id="__next"></div><script src="/socket.io/socket.io.js"></script>
<script src="/_next/static/chunks/main-abc.js"></script>
<script id="__NEXT_DATA__" type="application/json">{"props":{},"page":"/","buildId":"bUiLd_42","runtimeConfig":{}}</script>
<a href="/openapi.yaml">api</a>`))
		case "/socket.io/socket.io.js", "/_next/static/chunks/main-abc.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, "var x=1;")
		case "/socket.io/":
			if r.URL.Query().Get("EIO") == "" {
				http.Error(w, `{"code":0,"message":"Transport unknown"}`, 400)
				return
			}
			fmt.Fprint(w, `0{"sid":"abc","upgrades":["websocket"],"pingInterval":25000}`)
		case "/_next/static/bUiLd_42/_buildManifest.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `self.__BUILD_MANIFEST={"/":["static/chunks/pages/index-1.js"],"/hidden/admin":["static/chunks/pages/admin-2.js"],sortedPages:["/","/_app","/hidden/admin"]};self.__BUILD_MANIFEST_CB&&self.__BUILD_MANIFEST_CB()`)
		case "/hidden/admin":
			fmt.Fprint(w, htmlPage("<p>admin</p>"))
		case "/_next/data/bUiLd_42/hidden/admin.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"pageProps":{}}`)
		case "/openapi.yaml":
			w.Header().Set("Content-Type", "application/yaml")
			fmt.Fprint(w, "openapi: 3.0.0\ninfo:\n  title: t\n  version: '1'\npaths:\n  /v1/widgets:\n    get:\n      responses:\n        200:\n          description: ok\n    post:\n      responses:\n        201:\n          description: made\n  /v1/widgets/{id}:\n    get:\n      responses:\n        200:\n          description: ok\n")
		case "/v1/widgets":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/socket.io/?EIO=4&transport=polling", "/hidden/admin", "/_next/data/bUiLd_42/hidden/admin.json", "/v1/widgets"} {
		if got[p].Status != 200 {
			t.Errorf("%s: %+v", p, got[p])
		}
	}
	var post, tmpl bool
	for _, r := range recs {
		if r.URL == srv.URL+"/v1/widgets" && r.Method == "POST" {
			post = true
		}
		if r.URL == srv.URL+"/v1/widgets/{id}" && r.Disposition == output.Template {
			tmpl = true
		}
	}
	if !post || !tmpl {
		t.Errorf("YAML description: POST operation %v, template %v", post, tmpl)
	}
}

// Archive results are guesses: what still exists is listed, what is gone is
// not, and the archive is asked only when named.
func TestPassiveArchives(t *testing.T) {
	var site *httptest.Server
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage("<p>home</p>"))
		case "/old/still-here", "/api/v0/legacy":
			fmt.Fprint(w, htmlPage("<p>"+r.URL.Path+"</p>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()
	host := strings.TrimPrefix(site.URL, "http://")
	asked := 0
	arch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		switch r.URL.Path {
		case "/cdx":
			if r.URL.Query().Get("url") != "127.0.0.1" || r.Header.Get("Cookie") != "" {
				http.Error(w, "bad query", 400)
				return
			}
			fmt.Fprintf(w, "http://%s/old/still-here\nhttp://%s/old/gone\nhttp://other.example/x\n", host, host)
		case "/collinfo.json":
			fmt.Fprintf(w, `[{"id":"CC-1","cdx-api":"http://%s/cc-index"}]`, r.Host)
		case "/cc-index":
			fmt.Fprintf(w, "{\"url\": \"http://%s/api/v0/legacy\"}\n{\"url\": \"http://%s/old/still-here\"}\n", host, host)
		}
	}))
	defer arch.Close()
	oldW, oldC := waybackCDX, commonCrawlInfo
	waybackCDX, commonCrawlInfo = arch.URL+"/cdx", arch.URL+"/collinfo.json"
	defer func() { waybackCDX, commonCrawlInfo = oldW, oldC }()

	mod := func(c *Config) {
		c.KnownFiles = false
		c.AllowPrivate = true // the stand-in archive is on loopback
		c.Headers = http.Header{"Cookie": {"sid=secret"}}
		c.AllowInsecureAuth = true
	}
	crawl(t, site.URL, mod)
	if asked != 0 {
		t.Fatal("an archive was asked without being named")
	}
	recs, _ := crawl(t, site.URL, func(c *Config) { mod(c); c.Passive = []string{"wayback", "commoncrawl"} })
	got := byPath(recs, site.URL)
	for _, p := range []string{"/old/still-here", "/api/v0/legacy"} {
		if r := got[p]; r.Status != 200 || r.Source != "archive" || !r.Printable() {
			t.Errorf("%s: %+v", p, r)
		}
	}
	if r := got["/old/gone"]; r.Printable() {
		t.Errorf("a URL that no longer exists is listed: %+v", r)
	}
	if asked != 3 {
		t.Errorf("archive requests: %d, want 3", asked)
	}
}

// The URL of an endpoint found with another method is asked for with GET,
// which is not an invocation, unless the endpoint deletes or its URL names
// a destructive action.
func TestMethodProbe(t *testing.T) {
	var log reqLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<script>
fetch("/api/orders", {method: "POST", body: "{}"});
fetch("/api/profile", {method: "PUT", body: "{}"});
fetch("/api/items/5", {method: "DELETE"});
fetch("/api/account/delete", {method: "POST"});
fetch("/api/nothing", {method: "POST"});
</script><form method="post" action="/api/payload-intake"><input name="payload"></form>`))
		case "/api/orders":
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `[{"id":1,"href":"/api/orders/1/invoice"}]`)
				return
			}
		case "/api/profile", "/api/payload-intake":
			w.Header().Set("Allow", "PUT, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		case "/api/orders/1/invoice":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	for _, k := range log.seen {
		if !strings.HasPrefix(k, "GET ") {
			t.Fatalf("a request other than GET was sent: %s", k)
		}
	}
	for _, k := range []string{"GET /api/items/5", "GET /api/account/delete"} {
		if log.count(k) != 0 {
			t.Errorf("%s was sent", k)
		}
	}
	for _, k := range []string{"GET /api/orders", "GET /api/profile", "GET /api/payload-intake", "GET /api/nothing"} {
		if log.count(k) != 1 {
			t.Errorf("%s sent %d times, want 1", k, log.count(k))
		}
	}
	got := byPath(recs, srv.URL)
	if got["/api/orders/1/invoice"].Status != 200 {
		t.Errorf("what the probe's answer named was not followed: %+v", got["/api/orders/1/invoice"])
	}
	var probe405, method bool
	for _, r := range recs {
		if r.URL == srv.URL+"/api/profile" {
			if r.Status == 405 && r.Tag == "method-probe" && r.Printable() {
				probe405 = true
			}
			if r.Method == "PUT" && r.Disposition == output.Method {
				method = true
			}
		}
	}
	if !probe405 || !method {
		t.Errorf("/api/profile: probe record %v, method record %v", probe405, method)
	}
	log.seen = nil
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.NoMethodProbe = true })
	if log.count("GET /api/orders") != 0 {
		t.Error("the probe was sent although turned off")
	}
}

func TestEngineIOURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://h/socket.io/?EIO=4&transport=polling&t=fh9g4064":                    "http://h/socket.io/?EIO=4&transport=polling",
		"http://h/socket.io/?EIO=4&transport=polling&t=fgyvipxc&sid=pT4KPtW7axno6b": "http://h/socket.io/?EIO=4&transport=polling",
		"ws://h/socket.io/?EIO=4&transport=websocket&sid=pT4KPtW7axno6bUIAAAH":      "ws://h/socket.io/?EIO=4&transport=websocket",
		"http://h/rt/?room=a&EIO=3&t=1&transport=polling&b64=1":                     "http://h/rt/?room=a&EIO=3&transport=polling&b64=1",
		"http://h/socket.io/?EIO=4&transport=polling":                               "http://h/socket.io/?EIO=4&transport=polling",
		// Not engine.io: a t parameter elsewhere is left alone.
		"http://h/api/items?t=5&sid=7":          "http://h/api/items?t=5&sid=7",
		"http://h/api/items?EIO=4&t=5":          "http://h/api/items?EIO=4&t=5",
		"http://h/a?transport=bus&t=1":          "http://h/a?transport=bus&t=1",
		"http://h/socket.io/socket.io.js?v=2.1": "http://h/socket.io/socket.io.js?v=2.1",
	} {
		if got := engineIOURL(in); got != want {
			t.Errorf("engineIOURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// A catch-all server answers made-up paths with its main page. The page's
// relative links, read again at those paths, would name files that exist
// nowhere ("/chatbot/assets/icon.ico"); the copy is not read twice.
func TestCatchAllCopyIsNotReadAgain(t *testing.T) {
	var log reqLog
	page := `<html><head><link rel="icon" href="assets/icon.ico"></head><body>
<a href="/chatbot">chat</a> <a href="/deep/er/page">deep</a> <a href="/about">about</a></body></html>`
	about := `<html><body><a href="team.html">team</a></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		switch r.URL.Path {
		case "/assets/icon.ico":
			w.Header().Set("Content-Type", "image/x-icon")
			w.Write([]byte{0, 0, 1, 0})
		case "/about":
			fmt.Fprint(w, about)
		case "/team.html":
			fmt.Fprint(w, "<html><body>team</body></html>")
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, page)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, nil)
	got := byPath(recs, srv.URL)
	for _, p := range []string{"/assets/icon.ico", "/team.html"} {
		if _, ok := got[p]; !ok {
			t.Errorf("%s not listed", p)
		}
	}
	for p := range got {
		if strings.HasSuffix(p, "/icon.ico") && p != "/assets/icon.ico" {
			t.Errorf("a relative link of a catch-all copy was listed: %s", p)
		}
	}
	if n := log.count("GET /deep/er/assets/icon.ico"); n != 0 {
		t.Errorf("requested a relative link of a catch-all copy %d times", n)
	}
}

func TestAnswerSigCutsTheNameOnlyAsAWord(t *testing.T) {
	page := func(name string) []byte {
		return []byte("<title>Unexpected path: /rest/" + name + "</title><p>No route " + name + ".</p><li>at /home/administrator/app/build/routes/angular.js:18:18</li>")
	}
	a, _ := url.Parse("http://h/rest/admin")
	b, _ := url.Parse("http://h/rest/q7zk2mw9")
	if answerSig(a, page("admin")) != answerSig(b, page("q7zk2mw9")) {
		t.Error("the same error page differs once the requested name is taken out")
	}
	if string(cutWord([]byte("x admin, administrator /admin/ admin"), []byte("admin"))) != "x , administrator // " {
		t.Errorf("cutWord: %q", cutWord([]byte("x admin, administrator /admin/ admin"), []byte("admin")))
	}
}

// A host that has answered made-up names with a real 404 five times, and
// never otherwise, is not probed again for pages that only look like pages
// elsewhere on it (one page per directory, the host-wide trigger).
func TestHonestHostIsNotProbedForever(t *testing.T) {
	var probes atomic.Int64
	var links strings.Builder
	for d := 0; d < 60; d++ {
		fmt.Fprintf(&links, `<a href="/d%d/p0">x</a>`, d)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			fmt.Fprint(w, "<html><body>"+links.String()+"</body></html>")
			return
		}
		var d, p int
		// Exactly /dN/pM: a made-up name such as "p7xk2q" must not pass.
		if n, _ := fmt.Sscanf(r.URL.Path, "/d%d/p%d", &d, &p); n == 2 && r.URL.Path == fmt.Sprintf("/d%d/p%d", d, p) {
			// The same structure in every directory: each looks suspicious.
			fmt.Fprint(w, "<html><body><p>page</p></body></html>")
			return
		}
		probes.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false; c.Concurrency = 1 })
	if n := probes.Load(); n > 8 {
		t.Errorf("%d made-up names asked of a host that answers them all with 404", n)
	}
	listed := 0
	for _, r := range recs {
		if strings.Contains(r.URL, "/d") && r.Printable() {
			listed++
		}
	}
	if listed != 60 {
		t.Errorf("%d of 60 pages listed", listed)
	}
}

// The trust does not cover a directory with evidence of its own: on a host
// that answers made-up names with 404, one directory that answers every
// name with the same page is still probed, and its pages are not listed.
func TestHonestHostStillProbesASuspectDirectory(t *testing.T) {
	var links strings.Builder
	for d := 0; d < 10; d++ {
		fmt.Fprintf(&links, `<a href="/d%d/p0">x</a>`, d)
	}
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&links, `<a href="/soft/item-%d.html">s</a>`, i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, "<html><body>"+links.String()+"</body></html>")
		case strings.HasPrefix(r.URL.Path, "/soft/"):
			fmt.Fprint(w, "<html><body><p>whatever you asked for</p></body></html>")
		case strings.HasSuffix(r.URL.Path, "/p0") && strings.Count(r.URL.Path, "/") == 2:
			fmt.Fprintf(w, "<html><body><p>page %s</p></body></html>", r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for i := 0; i < 5; i++ {
		recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false })
		for _, r := range recs {
			if strings.Contains(r.URL, "/soft/item-") && r.Printable() {
				t.Fatalf("a page of a catch-all directory listed: %s", r.URL)
			}
		}
	}
}

// The app router states its build id only in the flight payload; the build
// manifest it leads to names the pages router's routes, linked from nowhere.
func TestNextAppRouterBuildID(t *testing.T) {
	for _, row := range []string{
		`0:{\"P\":null,\"b\":\"aPp_ID-15\",\"p\":\"\",\"c\":[\"\",\"\"]}`,
		`0:[\"aPp_ID-15\",[[\"children\",\"__PAGE__\"]]]`,
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/":
				fmt.Fprint(w, htmlPage(`<script src="/_next/static/chunks/main-app-1.js" async></script>
<script>self.__next_f.push([1,"`+row+`\n"])</script>`))
			case "/_next/static/chunks/main-app-1.js":
				w.Header().Set("Content-Type", "application/javascript")
				fmt.Fprint(w, "var x=1;")
			case "/_next/static/aPp_ID-15/_buildManifest.js":
				w.Header().Set("Content-Type", "application/javascript")
				fmt.Fprint(w, `self.__BUILD_MANIFEST={"/users":["static/chunks/pages/users-1.js"],sortedPages:["/_app","/_error","/users"]};self.__BUILD_MANIFEST_CB&&self.__BUILD_MANIFEST_CB()`)
			case "/users":
				fmt.Fprint(w, htmlPage("<p>users</p>"))
			default:
				http.NotFound(w, r)
			}
		})
		srv := httptest.NewServer(mux)
		recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
		if got := byPath(recs, srv.URL); got["/users"].Status != 200 {
			t.Errorf("%s: /users not reached: %+v", row[:12], got["/users"])
		}
		srv.Close()
	}
}

func TestRoutePattern(t *testing.T) {
	for in, want := range map[string]string{
		"/users/[id]":                          "/users/{id}",
		"https://a.example/[locale]/[...path]": "https://a.example/{locale}/{path}",
		"https://a.example/docs/[[...slug]]?x": "https://a.example/docs/{slug}?x",
		"/p/[photoId]/edit#top":                "/p/{photoId}/edit#top",
	} {
		if got, ok := routePattern(in); !ok || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{
		"/_next/static/chunks/pages/users/[id]-0f93.js", "/pages/[slug].js", "/a/[0]", "/a/b",
		"/q?filter[name]=x", "https://[::1]/x", "/a/[b c]", "/a/[a][b]",
	} {
		if got, ok := routePattern(in); ok {
			t.Errorf("%s: %q, want no pattern", in, got)
		}
	}
}

// A route named in page data is listed as a template and never requested.
func TestRoutePatternNotRequested(t *testing.T) {
	var log reqLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		if r.URL.Path != "/" {
			http.Error(w, "boom", 500)
			return
		}
		fmt.Fprint(w, htmlPage(`<script id="__NEXT_DATA__" type="application/json">{"page":"/users/[id]","query":{"id":"7"}}</script>`))
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	tmpl := false
	for _, r := range recs {
		if r.URL == srv.URL+"/users/{id}" && r.Disposition == output.Template {
			tmpl = true
		}
	}
	if !tmpl {
		t.Errorf("no template /users/{id}")
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	for _, p := range log.seen {
		if strings.Contains(p, "[") || strings.Contains(p, "%5B") {
			t.Errorf("requested %s", p)
		}
	}
}

// Next.js server actions (the with-iron-session example): every form posts
// to the page itself, differing only by its $ACTION_ID_ field, and the
// logout button has no name, only the text "Log out". Both forms are
// reported; the logout form is not submitted, the other one is.
func TestServerActionFormsAndANamelessLogoutButton(t *testing.T) {
	var log reqLog
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		log.note(r)
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost {
			body := log.body["POST /"]
			if strings.Contains(body, "ACTION_ID_aa11") {
				http.SetCookie(w, &http.Cookie{Name: "app_session", MaxAge: -1})
			}
		}
		fmt.Fprint(w, htmlPage(`
<form action="" method="POST" encType="multipart/form-data"><input type="hidden" name="$ACTION_ID_bb22"/><input name="title"/><button type="submit">Add note</button></form>
<form action="" method="POST" encType="multipart/form-data"><input type="hidden" name="$ACTION_ID_aa11"/><button type="submit"><span>Log</span> out</button></form>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, sum := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Soft404 = false; c.SubmitPOST = true })
	forms := 0
	for _, r := range recs {
		if r.Type == "form" {
			forms++
		}
	}
	if forms != 2 {
		t.Errorf("%d forms reported, want 2", forms)
	}
	if n := log.count("POST /"); n != 1 {
		t.Errorf("%d POSTs, want 1 (Add note)", n)
	}
	if b := log.body["POST /"]; strings.Contains(b, "aa11") {
		t.Errorf("the logout form was submitted: %q", b)
	}
	if sum.Dispositions["form-not-submitted"] != 1 {
		t.Errorf("forms left alone: %d, want 1", sum.Dispositions["form-not-submitted"])
	}
}
