package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/render"
)

// hashApp is a small hash-routed single-page application. Every path is
// built with atob, so nothing here can be found without running the page.
const hashAppJS = `
const P = (s) => atob(s);
const API = P('L2FwaS8=');                       // "/api/"
const app = document.getElementById('app');
const token = () => localStorage.getItem('token');
const get = (p, auth) => fetch(API + p, auth && token() ? {headers: {Authorization: 'Bearer ' + token()}} : {}).then((r) => r.ok ? r.json() : []).catch(() => []);
const views = {
  '/': async () => {
    app.innerHTML = '<a href="#/' + P('cHJvZHVjdHM=') + '">Products</a> <a href="#/login">Login</a>' +
      (token() ? ' <a href="#/' + P('YWNjb3VudA==') + '">Account</a> <a href="/' + P('bG9nb3V0') + '">Sign out</a>' : '') +
      ' <button id="stats">Stats</button>';
    document.getElementById('stats').onclick = () => get(P('c3RhdHM='));
  },
  '/products': async () => {
    const ids = await get(P('cHJvZHVjdHM='));
    app.innerHTML = ids.map((i) => '<a href="#/product/' + i + '">p' + i + '</a>').join(' ');
  },
  '/account': async () => {
    await get(P('YWNjb3VudA=='), true);
    app.innerHTML = '<a href="/' + P('c2VjcmV0L3BhZ2UuaHRtbA==') + '">Secret</a>';
  },
  '/login': async () => {
    app.innerHTML = '<input id="email"><input id="password" type="password"><button id="loginButton">Log in</button>';
    document.getElementById('loginButton').onclick = async () => {
      const r = await fetch(API + 'login', {method: 'POST', headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({email: email.value, password: password.value})});
      if (r.ok) { localStorage.setItem('token', (await r.json()).token); location.hash = '#/'; }
    };
  },
};
const route = () => {
  const h = location.hash.replace(/^#/, '') || '/';
  const m = h.match(/^\/product\/(\d+)$/);
  if (m) { get(P('cHJvZHVjdC8=') + m[1]); app.innerHTML = '<p>product ' + m[1] + '</p>'; return; }
  (views[h] || views['/'])();
};
addEventListener('hashchange', route);
route();
`

func TestHashRoutedAppWithSignIn(t *testing.T) {
	if _, err := render.FindBrowser(); err != nil {
		t.Skip(err)
	}
	var mu sync.Mutex
	hits := map[string]int{}
	mux := http.NewServeMux()
	json200 := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<!doctype html><html><body><div id="app"></div><script src="/app.js"></script></body></html>`)
	})
	mux.HandleFunc("/app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		fmt.Fprint(w, hashAppJS)
	})
	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) { json200(w, `{"n":1}`) })
	mux.HandleFunc("/api/products", func(w http.ResponseWriter, r *http.Request) { json200(w, `[1,2,3]`) })
	mux.HandleFunc("/api/product/", func(w http.ResponseWriter, r *http.Request) { json200(w, `{"id":0}`) })
	mux.HandleFunc("/api/login", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Email, Password string }
		json.NewDecoder(r.Body).Decode(&in)
		if r.Method != http.MethodPost || in.Password != "pw-123" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s1", Path: "/"})
		json200(w, `{"token":"jwt-token-0001"}`)
	})
	mux.HandleFunc("/api/account", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer jwt-token-0001" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		json200(w, `{"me":true}`)
	})
	mux.HandleFunc("/secret/page.html", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("sid"); err != nil || c.Value != "s1" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, "<html><body>secret</body></html>")
	})
	mux.HandleFunc("/logout", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "bye") })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.Method+" "+r.URL.Path]++
		mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	t.Setenv("PAUK_TEST_PW", "pw-123")
	flow, err := render.ParseFlow([]byte(`{"title":"sign in","steps":[
	  {"type":"navigate","url":"` + srv.URL + `/#/login"},
	  {"type":"change","value":"a@b.c","selectors":[["#email"]]},
	  {"type":"change","value":"${PAUK_TEST_PW}","selectors":[["#password"]]},
	  {"type":"click","selectors":[["#loginButton"]]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	run := func(noSandbox bool) ([]output.Record, *Summary, error) {
		var buf bytes.Buffer
		w := output.New(output.Options{JSON: &buf})
		e, err := New(Config{Seeds: []string{srv.URL}, MaxDepth: 6, FetchInferred: true, Soft404: true, ParamCap: 50, Out: w,
			Render: "auto", Interact: true, AuthFlow: flow, NoSandbox: noSandbox, RenderTimeout: 15 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
		defer cancel()
		sum, err := e.Run(ctx)
		w.Close()
		var recs []output.Record
		dec := json.NewDecoder(&buf)
		for dec.More() {
			var r output.Record
			if dec.Decode(&r) != nil {
				break
			}
			recs = append(recs, r)
		}
		return recs, sum, err
	}
	recs, sum, err := run(false)
	if err != nil && strings.Contains(err.Error(), "--no-sandbox") {
		mu.Lock()
		hits = map[string]int{}
		mu.Unlock()
		recs, sum, err = run(true)
	}
	if err != nil {
		t.Skipf("browser unavailable: %v", err)
	}
	t.Logf("%d pages rendered in %s", sum.Rendered, sum.Duration.Round(time.Millisecond))
	type seen struct {
		disp   string
		status int
		listed bool
	}
	got := map[string]seen{}
	for i := range recs {
		r := &recs[i]
		if r.Type != "url" {
			continue
		}
		k := strings.TrimPrefix(r.URL, srv.URL)
		if r.Method != "" {
			k = r.Method + " " + k
		}
		got[k] = seen{r.Disposition, r.Status, r.Printable()}
	}
	for _, want := range []string{"/#/products", "/#/product/1", "/#/product/3", "/#/account", "/#/login"} {
		if g := got[want]; g.disp != output.Route || !g.listed {
			t.Errorf("route %s: %+v", want, g)
		}
	}
	for _, want := range []string{"/api/stats", "/api/products", "/api/product/1", "/api/account", "/secret/page.html"} {
		if g := got[want]; g.disp != output.Fetched || g.status != 200 {
			t.Errorf("%s: %+v, want fetched with status 200", want, g)
		}
	}
	if g := got["POST /api/login"]; g.disp != output.Method {
		t.Errorf("POST /api/login: %+v, want reported as a method finding", g)
	}
	if g := got["/logout"]; g.disp != output.SessionKeep {
		t.Errorf("/logout: %+v, want %s", g, output.SessionKeep)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits["GET /logout"] != 0 {
		t.Error("the crawler signed itself out")
	}
	if hits["POST /api/login"] != 1 {
		t.Errorf("POST /api/login reached the server %d times, want exactly the one sign-in", hits["POST /api/login"])
	}
	for k, n := range hits {
		if !strings.HasPrefix(k, "GET ") && !strings.HasPrefix(k, "HEAD ") && k != "POST /api/login" {
			t.Errorf("%s reached the server %d times", k, n)
		}
	}
}

// routeTableJS is a hash-routed application whose views are reachable only
// through its route table: nothing in the DOM links to them.
const routeTableJS = `
const P = (s) => atob(s);
const app = document.getElementById('app');
const C = (api) => () => { fetch(P('L2FwaS8=') + api).catch(() => {}); app.innerHTML = '<p>view</p>'; };
const routes = [
  {path: 'home', component: () => { app.innerHTML = '<a href="#/home">Home</a>'; }},
  {path: 'reports', component: C('reports'), canActivate: [1]},
  {path: 'settings', component: C('settings')},
  {path: 'billing', component: C('billing')},
  {path: 'user/:id', component: C('user')},
  {path: '**', component: () => { app.innerHTML = '<a href="#/home">Home</a>'; }},
];
const go = () => {
  const h = location.hash.replace(/^#\//, '');
  (routes.find((r) => r.path === h) || routes[routes.length - 1]).component();
};
addEventListener('hashchange', go);
go();
`

func TestRouteTableNamesAreTriedAsFragmentRoutesOnACatchAllServer(t *testing.T) {
	if _, err := render.FindBrowser(); err != nil {
		t.Skip(err)
	}
	const shell = `<!doctype html><html><head><title>app</title></head><body><div id="app"></div><script src="/app.js"></script></body></html>`
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		switch {
		case r.URL.Path == "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, routeTableJS)
		case strings.HasPrefix(r.URL.Path, "/api/"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{}`)
		default:
			// Catch-all: every other path gets the application shell.
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, shell)
		}
	}))
	defer srv.Close()
	run := func(noSandbox bool) ([]output.Record, *Summary, error) {
		var buf bytes.Buffer
		w := output.New(output.Options{JSON: &buf})
		e, err := New(Config{Seeds: []string{srv.URL}, MaxDepth: 5, KnownFiles: true, FetchInferred: true, Soft404: true, ParamCap: 50,
			Out: w, Render: "auto", NoSandbox: noSandbox, RenderTimeout: 15 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
		defer cancel()
		sum, err := e.Run(ctx)
		w.Close()
		var recs []output.Record
		dec := json.NewDecoder(&buf)
		for dec.More() {
			var r output.Record
			if dec.Decode(&r) != nil {
				break
			}
			recs = append(recs, r)
		}
		return recs, sum, err
	}
	recs, sum, err := run(false)
	if err != nil && strings.Contains(err.Error(), "--no-sandbox") {
		recs, sum, err = run(true)
	}
	if err != nil {
		t.Skipf("browser unavailable: %v", err)
	}
	listed := map[string]bool{}
	byURL := map[string]output.Record{}
	for i := range recs {
		k := strings.TrimPrefix(recs[i].URL, srv.URL)
		byURL[k] = recs[i]
		if recs[i].Printable() {
			listed[k] = true
		}
	}
	for _, want := range []string{"/", "/#/home", "/#/reports", "/#/settings", "/#/billing", "/api/reports", "/api/settings", "/api/billing"} {
		if !listed[want] {
			t.Errorf("%s is not listed (%+v)", want, byURL[want].Disposition)
		}
	}
	if r := byURL["/#/user/{id}"]; r.Disposition != output.Template {
		t.Errorf("the parameterised route was not reported as a template: %+v", r)
	}
	for _, shellPath := range []string{"/reports", "/settings", "/billing", "/sitemap.xml"} {
		if listed[shellPath] {
			t.Errorf("%s is listed although the server only answered it with the catch-all page", shellPath)
		}
		if byURL[shellPath].Rendered {
			t.Errorf("%s was rendered", shellPath)
		}
	}
	if sum.Rendered > 8 {
		t.Errorf("%d pages rendered; want the root and the routes only", sum.Rendered)
	}
}

// When the signed-in session ends in the middle of a crawl, the sign-in flow
// is replayed and the crawl goes on signed in.
func TestSessionEndsAndIsRenewed(t *testing.T) {
	if _, err := render.FindBrowser(); err != nil {
		t.Skip(err)
	}
	var mu sync.Mutex
	gen, member, okAfter := 1, 0, 0
	expired := false
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			r.ParseForm()
			if r.Form.Get("user") != "tester" {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			mu.Lock()
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: fmt.Sprint("g", gen), Path: "/"})
			mu.Unlock()
			http.Redirect(w, r, "/m/0", http.StatusSeeOther)
			return
		}
		fmt.Fprint(w, `<html><body><form method="post" action="/login"><input id="user" name="user"><button id="go" type="submit">Sign in</button></form></body></html>`)
	})
	mux.HandleFunc("/m/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		member++
		if member == 40 && !expired {
			expired = true
			gen++ // every session issued so far is void
		}
		c, err := r.Cookie("sid")
		ok := err == nil && c.Value == fmt.Sprint("g", gen)
		if ok && expired {
			okAfter++
		}
		mu.Unlock()
		if !ok {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		var id int
		fmt.Sscanf(r.URL.Path, "/m/%d", &id)
		var b strings.Builder
		for i := id*3 + 1; i <= id*3+3 && i < 400; i++ {
			fmt.Fprintf(&b, `<a href="/m/%d">x</a>`, i)
		}
		fmt.Fprint(w, "<html><body>"+b.String()+fmt.Sprintf("<i>%d</i>", id)+"</body></html>")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<html><body><a href="/m/0">members</a></body></html>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	flow, err := render.ParseFlow([]byte(`{"title":"sign in","steps":[
	  {"type":"navigate","url":"` + srv.URL + `/login"},
	  {"type":"change","value":"tester","selectors":[["#user"]]},
	  {"type":"click","selectors":[["#go"]]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	run := func(noSandbox bool) (*Summary, error) {
		var buf bytes.Buffer
		w := output.New(output.Options{JSON: &buf})
		e, err := New(Config{Seeds: []string{srv.URL}, MaxDepth: 12, Soft404: false, Out: w, Concurrency: 2,
			AuthFlow: flow, NoSandbox: noSandbox, RenderTimeout: 15 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		sum, err := e.Run(ctx)
		w.Close()
		return sum, err
	}
	sum, err := run(false)
	if err != nil && strings.Contains(err.Error(), "--no-sandbox") {
		mu.Lock()
		gen, member, okAfter, expired = 1, 0, 0, false
		mu.Unlock()
		sum, err = run(true)
	}
	if err != nil {
		t.Skipf("browser unavailable: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if sum.Relogins != 1 {
		t.Errorf("sign-in replayed %d times, want 1", sum.Relogins)
	}
	if okAfter < 50 {
		t.Errorf("only %d member pages were served after the session was renewed", okAfter)
	}
	t.Logf("%d member requests, %d served after renewal", member, okAfter)
}

// Without a browser, a route table is still listed in its fragment form when
// a script configures routing by fragment, also for a name whose path was
// met before from a link; without that configuration the route names are
// not given a fragment form at all.
func TestRouteTableHashRoutingReadFromCode(t *testing.T) {
	// The page links to /billing as well, so that path is met before the
	// route table names it.
	const shell = `<!doctype html><html><head><title>app</title></head><body><a href="/billing">billing</a><div id="app"></div><script src="/app.js"></script></body></html>`
	for _, hashConfigured := range []bool{true, false} {
		js := routeTableJS
		if hashConfigured {
			js += "\nconst cfg = RouterModule.forRoot(routes, {useHash: !0});\n"
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/app.js":
				w.Header().Set("Content-Type", "application/javascript")
				fmt.Fprint(w, js)
			case strings.HasPrefix(r.URL.Path, "/api/"):
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{}`)
			default:
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, shell)
			}
		}))
		var buf bytes.Buffer
		w := output.New(output.Options{JSON: &buf})
		e, err := New(Config{Seeds: []string{srv.URL}, MaxDepth: 5, KnownFiles: true, Soft404: true, FetchInferred: true, Out: w, Render: "off"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		_, err = e.Run(ctx)
		cancel()
		w.Close()
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		byURL := map[string]output.Record{}
		dec := json.NewDecoder(&buf)
		for dec.More() {
			var r output.Record
			if dec.Decode(&r) != nil {
				break
			}
			byURL[strings.TrimPrefix(r.URL, srv.URL)] = r
		}
		if !hashConfigured {
			for k := range byURL {
				if strings.Contains(k, "#/") {
					t.Errorf("no fragment routing configured, yet %s is listed", k)
				}
			}
			// Routed by path: the route names are the application's URLs,
			// though the catch-all server answers each with the shell.
			for _, want := range []string{"/home", "/reports", "/settings"} {
				if r, ok := byURL[want]; !ok || !r.Printable() || r.Reason != "client-route" {
					t.Errorf("path-routed application: %s %+v (present %v), want a listed client route", want, r, ok)
				}
			}
			continue
		}
		for _, want := range []string{"/#/home", "/#/reports", "/#/settings", "/#/billing"} {
			r, ok := byURL[want]
			if !ok || !r.Printable() || r.Disposition != output.Route || r.Rendered {
				t.Errorf("%s: %+v (present %v), want a listed, unrendered route", want, r, ok)
			}
		}
		if r := byURL["/#/user/{id}"]; r.Disposition != output.Template {
			t.Errorf("the parameterised route was not reported as a template: %+v", r)
		}
		if r, ok := byURL["/user/{id}"]; ok {
			t.Errorf("a fragment-routed application's route was listed as a path too: %+v", r)
		}
	}
}
