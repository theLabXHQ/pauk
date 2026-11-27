package render

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const clickPage = `<!doctype html><html><body style="min-height:3000px">
<button id="more">Load more</button>
<div id="card" style="cursor:pointer"><span>Open card</span></div>
<button id="menu">Menu</button>
<div id="items" style="display:none"><a href="#" id="settings">Settings</a></div>
<button id="del">Delete account</button>
<button id="leave">Go elsewhere</button>
<button id="after">After</button>
<a href="#/about">About</a>
<form id="f"><input name="q" required><input name="mail" type="email" required><input type="submit" value="Search"></form>
<span id="plain">plain text with a listener</span>
<button id="pop">Open report</button>
<script>
const get = (p) => fetch(p).catch(() => {});
more.onclick = () => get('/api/more');
card.addEventListener('click', () => get('/api/card'));
menu.onclick = () => { items.style.display = 'block'; };
settings.onclick = (e) => { e.preventDefault(); location.hash = '#/settings'; get('/api/settings'); };
del.onclick = () => get('/api/delete');
leave.onclick = () => { location.href = '/elsewhere?from=click'; };
after.onclick = () => get('/api/after');
f.onsubmit = (e) => { e.preventDefault(); fetch('/api/search', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({q: f.q.value, mail: f.mail.value})}).catch(() => {}); };
plain.addEventListener('click', () => get('/api/listener'));
pop.onclick = () => { const w = window.open('/popup/report?id=7'); if (w) get('/api/popup-opened'); };
let lazy = false;
addEventListener('scroll', () => { if (!lazy) { lazy = true; get('/api/lazy'); } });
</script></body></html>`

func TestInteractionClicksSafelyAndStaysOnThePage(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.Method+" "+r.URL.Path]++
		mu.Unlock()
		if r.URL.Path == "/" {
			fmt.Fprint(w, clickPage)
			return
		}
		fmt.Fprint(w, "{}")
	}))
	defer srv.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	b := launch(t, Options{
		Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 15 * time.Second, Interact: true,
		Decide: func(u *url.URL, method, rtype string, isNav bool) Verdict {
			if method != "GET" {
				return Block
			}
			return Allow
		},
	})
	u, _ := url.Parse(srv.URL + "/")
	start := time.Now()
	p, err := b.Render(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d clicks, %d skipped, %s", p.Clicks, p.Skipped, time.Since(start).Round(time.Millisecond))
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{"GET /api/more", "GET /api/card", "GET /api/settings", "GET /api/after", "GET /api/lazy", "GET /api/listener"} {
		if hits[want] == 0 {
			t.Errorf("%s was not triggered", want)
		}
	}
	for _, never := range []string{"GET /api/delete", "POST /api/search", "GET /elsewhere", "GET /popup/report", "GET /api/popup-opened"} {
		if hits[never] != 0 {
			t.Errorf("%s reached the server", never)
		}
	}
	if hits["GET /"] != 1 {
		t.Errorf("the page was loaded %d times", hits["GET /"])
	}
	if p.Skipped == 0 {
		t.Error("the destructive-looking control was not counted as skipped")
	}
	var sawNav, sawPost bool
	for _, r := range p.Requests {
		if strings.Contains(r.URL, "/elsewhere?from=click") && r.Type == "Document" && r.Blocked {
			sawNav = true
		}
		// The form has required fields: it only submits once they are filled.
		if strings.HasSuffix(r.URL, "/api/search") && r.Method == "POST" && r.Blocked && len(r.BodyKeys) == 2 {
			sawPost = true
		}
	}
	if !sawNav {
		t.Errorf("the navigation a click started was not recorded: %+v", p.Requests)
	}
	if !sawPost {
		t.Errorf("the form's POST was not recorded as a blocked request")
	}
	has := func(list []string, suffix string) bool {
		for _, s := range list {
			if strings.HasSuffix(s, suffix) {
				return true
			}
		}
		return false
	}
	if !has(p.Links, "/#/about") {
		t.Errorf("hash link missing from %v", p.Links)
	}
	if !has(p.Links, "/popup/report?id=7") {
		t.Errorf("the window a click tried to open is missing from %v", p.Links)
	}
	if !has(p.Routes, "/#/settings") {
		t.Errorf("hash route missing from %v", p.Routes)
	}
}

const loginPage = `<!doctype html><html><body>
<input id="user" aria-label="Username"><input id="pass" type="password">
<button id="go">Sign in</button>
<script>
go.onclick = async () => {
  const r = await fetch('/login', {method: 'POST', headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({user: user.value, pass: pass.value})});
  const d = await r.json();
  localStorage.setItem('token', d.token);
  await fetch('/api/me', {headers: {Authorization: 'Bearer ' + d.token}});
  document.body.insertAdjacentHTML('beforeend', '<p id="done">welcome</p>');
};
</script></body></html>`

func TestRecordedFlowSignsIn(t *testing.T) {
	var privateOK bool
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("/signin", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, loginPage) })
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 200)
		n, _ := r.Body.Read(buf)
		if r.Method != "POST" || !strings.Contains(string(buf[:n]), `"pass":"s3cret"`) {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc123", Path: "/", HttpOnly: true})
		fmt.Fprint(w, `{"token":"tok-1"}`)
	})
	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") })
	mux.HandleFunc("/private", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("session"); err == nil && c.Value == "abc123" {
			mu.Lock()
			privateOK = true
			mu.Unlock()
		}
		fmt.Fprint(w, "<p>private</p>")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	b := launch(t, Options{Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 15 * time.Second, TrustedHost: func(*url.URL) bool { return true }})

	t.Setenv("PAUK_TEST_PASSWORD", "s3cret")
	flow, err := ParseFlow([]byte(`{"title":"login","steps":[
	  {"type":"setViewport","width":1200,"height":800},
	  {"type":"navigate","url":"` + srv.URL + `/signin"},
	  {"type":"change","value":"alice","selectors":[["aria/Username"],["#user"]]},
	  {"type":"change","value":"${PAUK_TEST_PASSWORD}","selectors":[["#pass"]]},
	  {"type":"click","selectors":[["text/Sign in"],["#go"]]},
	  {"type":"waitForElement","selectors":[["#done"]]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := b.RunFlow(context.Background(), flow)
	if err != nil {
		t.Fatal(err)
	}
	var session string
	for _, c := range res.Cookies {
		if c.Name == "session" {
			session = c.Value
		}
	}
	if session != "abc123" {
		t.Errorf("session cookie not returned: %+v", res.Cookies)
	}
	if res.Authorization != "Bearer tok-1" {
		t.Errorf("Authorization header not captured: %q", res.Authorization)
	}
	u, _ := url.Parse(srv.URL + "/private")
	if _, err := b.Render(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !privateOK {
		t.Error("a tab opened after the flow was not signed in")
	}

	if _, err := ParseFlow([]byte(`{"steps":[{"type":"change","value":"${PAUK_SURELY_UNSET_VAR}"}]}`)); err == nil {
		t.Error("a missing environment variable was not reported")
	}
}

// Requests made by a worker are captured and held to the same policy as the
// page's own.
func TestWorkerRequestsAreCapturedAndPoliced(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.Method+" "+r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<!doctype html><html><body><p>page</p><script>new Worker('/worker.js');</script></body></html>`)
		case "/worker.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `fetch('/api/from-worker').catch(()=>{}); fetch('/api/worker-write', {method: 'POST', body: 'x=1'}).catch(()=>{});`)
		default:
			fmt.Fprint(w, "{}")
		}
	}))
	defer srv.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	b := launch(t, Options{Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 15 * time.Second, Quiet: time.Second,
		Decide: func(u *url.URL, method, rtype string, isNav bool) Verdict {
			if method != "GET" {
				return Block
			}
			return Allow
		}})
	u, _ := url.Parse(srv.URL + "/")
	p, err := b.Render(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	var sawGet, sawPost bool
	for _, r := range p.Requests {
		if strings.HasSuffix(r.URL, "/api/from-worker") {
			sawGet = true
		}
		if strings.HasSuffix(r.URL, "/api/worker-write") && r.Method == "POST" && r.Blocked {
			sawPost = true
		}
	}
	if !sawGet || !sawPost {
		t.Errorf("worker requests not captured (GET seen: %v, POST seen and blocked: %v): %+v", sawGet, sawPost, p.Requests)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits["POST /api/worker-write"] != 0 {
		t.Error("a worker's POST reached the server")
	}
	if hits["GET /api/from-worker"] != 1 {
		t.Errorf("GET /api/from-worker reached the server %d times", hits["GET /api/from-worker"])
	}
}

const hoverPage = `<!doctype html><html><head><style>
.sub { display: none } li.top:hover .sub { display: block }
</style></head><body>
<nav><ul>
<li class="top" id="css">Products<div class="sub"><a href="/menu/css-only">css</a></div></li>
<li class="top" id="js">Account</li>
</ul></nav>
<input id="q" type="search" placeholder="Search the shop">
<form action="/find" method="get"><input name="term" placeholder="Find"></form>
<form action="/signin" method="post"><input name="user"><input type="password" name="pw"></form>
<script>
const get = (p) => fetch(p).catch(() => {});
document.getElementById('js').addEventListener('mouseenter', () => {
  if (!document.getElementById('late')) document.getElementById('js').insertAdjacentHTML('beforeend', '<a id="late" href="/menu/from-script">orders</a>');
  get('/api/menu');
});
q.addEventListener('input', () => get('/api/suggest?q=' + encodeURIComponent(q.value)));
q.addEventListener('keydown', (e) => { if (e.key === 'Enter') get('/api/results?q=' + encodeURIComponent(q.value)); });
</script></body></html>`

// Hovering opens menus (scripted and CSS-only alike), typing fires the
// handlers of search boxes, and a sign-in form is not typed into.
func TestInteractionHoversAndTypes(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.Method+" "+r.URL.RequestURI()]++
		mu.Unlock()
		if r.URL.Path == "/" {
			fmt.Fprint(w, hoverPage)
			return
		}
		fmt.Fprint(w, "{}")
	}))
	defer srv.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	b := launch(t, Options{
		Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 15 * time.Second, Interact: true,
		Decide: func(u *url.URL, method, rtype string, isNav bool) Verdict {
			if method != "GET" {
				return Block
			}
			return Allow
		},
	})
	u, _ := url.Parse(srv.URL + "/")
	p, err := b.Render(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if p.Hovers == 0 || p.Typed == 0 {
		t.Errorf("hovers=%d typed=%d", p.Hovers, p.Typed)
	}
	for _, want := range []string{"GET /api/menu", "GET /api/suggest?q=test", "GET /api/results?q=test"} {
		if hits[want] == 0 {
			t.Errorf("%s was not requested; hits: %v", want, hits)
		}
	}
	links := strings.Join(p.Links, " ")
	for _, want := range []string{"/menu/from-script", "/menu/css-only"} {
		if !strings.Contains(links, want) {
			t.Errorf("link %s missing from %v", want, p.Links)
		}
	}
	// The GET form is submitted on Enter: its target is recorded as a
	// navigation, not followed.
	sawFind := false
	for _, r := range p.Requests {
		if strings.Contains(r.URL, "/find?term=test") {
			sawFind = true
		}
		if strings.Contains(r.URL, "/signin") {
			t.Errorf("the sign-in form was used: %+v", r)
		}
	}
	if !sawFind {
		t.Errorf("the search form's target was not recorded")
	}
}

// Values typed into fields are the flow's secrets; a URL taken from the
// environment is not, or every record of the crawl would be redacted.
func TestFlowSecretsAreTypedValuesOnly(t *testing.T) {
	t.Setenv("PAUK_T_URL", "http://target.test:8080")
	t.Setenv("PAUK_T_USER", "alice@example.test")
	t.Setenv("PAUK_T_PW", "correct horse")
	f, err := ParseFlow([]byte(`{"steps":[
	  {"type":"navigate","url":"${PAUK_T_URL}/login"},
	  {"type":"change","value":"${PAUK_T_USER}","selectors":[["#u"]]},
	  {"type":"change","value":"${PAUK_T_PW}","selectors":[["#p"]]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if f.Steps[0].URL != "http://target.test:8080/login" {
		t.Errorf("URL not expanded: %q", f.Steps[0].URL)
	}
	if got := strings.Join(f.Secrets, "|"); got != "alice@example.test|correct horse" {
		t.Errorf("secrets = %q", got)
	}
}

const latePage = `<!doctype html><html><body>
<div style="height:4000px">top</div><div id="mid" style="height:50px">middle</div><div style="height:4000px">more</div>
<script>
const get = (p) => fetch(p).catch(() => {});
setTimeout(() => get('/api/after-timer'), 1500);
requestIdleCallback(() => get('/api/when-idle'));
new IntersectionObserver((es) => { if (es.some((e) => e.isIntersecting)) get('/api/in-view'); }).observe(document.getElementById('mid'));
</script></body></html>`

// Requests a page makes after a timer, when idle, or when a part of it
// scrolls into view are seen.
func TestLateRequestsAreSeen(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path == "/" {
			fmt.Fprint(w, latePage)
			return
		}
		fmt.Fprint(w, "{}")
	}))
	defer srv.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	b := launch(t, Options{Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 15 * time.Second, Interact: true,
		Decide: func(u *url.URL, method, rtype string, isNav bool) Verdict { return Allow }})
	u, _ := url.Parse(srv.URL + "/")
	if _, err := b.Render(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{"/api/after-timer", "/api/when-idle", "/api/in-view"} {
		if hits[p] == 0 {
			t.Errorf("%s not requested; hits %v", p, hits)
		}
	}
}

// A beacon sent while the page is torn down does not reach the server, and
// one sent while the page is open is recorded and blocked.
func TestBeaconsDoNotEscape(t *testing.T) {
	var mu sync.Mutex
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			mu.Lock()
			posts++
			mu.Unlock()
		}
		fmt.Fprint(w, `<!doctype html><html><body><script>
navigator.sendBeacon("/api/beacon-now", "a=1");
addEventListener("visibilitychange", () => navigator.sendBeacon("/api/beacon-unload", "b=2"));
addEventListener("pagehide", () => fetch("/api/keepalive", {method: "POST", body: "c", keepalive: true}));
</script></body></html>`)
	}))
	defer srv.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	px.AllowMethod = func(string, *url.URL) bool { return false }
	b := launch(t, Options{Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 10 * time.Second,
		Decide: func(u *url.URL, method, rtype string, isNav bool) Verdict {
			if method != "GET" {
				return Block
			}
			return Allow
		}})
	u, _ := url.Parse(srv.URL + "/")
	p, err := b.Render(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // what a closed page might still send
	mu.Lock()
	defer mu.Unlock()
	if posts != 0 {
		t.Errorf("%d non-GET requests reached the server", posts)
	}
	seen := false
	for _, r := range p.Requests {
		if strings.HasSuffix(r.URL, "/api/beacon-now") && r.Method == "POST" && r.Blocked {
			seen = true
		}
	}
	if !seen {
		t.Errorf("the beacon was not recorded as a blocked POST: %+v", p.Requests)
	}
}

const gesturesPage = `<!doctype html><html><head><style>
#burger{display:none} @media (max-width: 700px){#burger{display:inline-block}}
.zone{width:200px;height:80px;border:1px solid}
</style></head><body>
<div id="consent"><p>Cookies?</p><button id="no">Reject all</button><button id="yes">Accept all</button></div>
<main id="main"></main>
<div id="row">Row 1</div>
<div id="card" draggable="true">Card</div><div id="zone" class="zone">Drop here</div>
<input id="f" placeholder="code">
<button id="next">Next</button>
<button id="burger">Menu</button>
<canvas id="cv" width="300" height="150"></canvas>
<div id="list"></div>
<script>
const get = (u) => fetch(u).catch(() => {});
no.onclick = () => consent.remove();
yes.onclick = () => { consent.remove(); get('/api/after-consent'); };
row.addEventListener('dblclick', () => get('/api/dbl'));
row.addEventListener('contextmenu', (e) => { e.preventDefault();
  const m = document.createElement('button'); m.textContent = 'Export row'; m.onclick = () => get('/api/ctx-export'); document.body.appendChild(m); });
card.addEventListener('dragstart', (e) => e.dataTransfer.setData('text/plain', 'card'));
zone.addEventListener('dragover', (e) => e.preventDefault());
zone.addEventListener('drop', (e) => { e.preventDefault(); get('/api/dropped'); });
f.addEventListener('focusin', () => get('/api/focused'));
let step = 0;
next.onclick = () => { step++; if (step === 2) get('/api/wizard-done'); else document.body.insertAdjacentHTML('beforeend', '<span>step ' + step + '</span>'); };
burger.onclick = () => get('/api/mobile-menu');
cv.addEventListener('pointerdown', (e) => { const r = cv.getBoundingClientRect(), x = e.clientX - r.left, y = e.clientY - r.top;
  if (x >= 20 && x <= 120 && y >= 20 && y <= 60) get('/api/canvas-button'); });
let chord = '';
document.addEventListener('keydown', (e) => { if (e.key === 'g') { chord = 'g'; return; } if (chord === 'g' && e.key === 's') get('/api/shortcut'); chord = ''; });
let last = '';
addEventListener('keydown', (e) => { if (e.key === 'p' && last === 'k') get('/api/chord2'); last = e.key; });
let page = 0;
const more = () => { page++; for (let i = 0; i < 40; i++) list.insertAdjacentHTML('beforeend', '<p>item ' + page + '-' + i + '</p>'); if (page === 3) get('/api/page3'); };
more();
addEventListener('scroll', () => { if (innerHeight + scrollY >= document.body.scrollHeight - 50 && page < 3) more(); });
</script></body></html>`

func TestInteractionGestures(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path == "/" {
			fmt.Fprint(w, gesturesPage)
			return
		}
		fmt.Fprint(w, "{}")
	}))
	defer srv.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	b := launch(t, Options{Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 20 * time.Second, Interact: true, InteractTime: 15 * time.Second})
	u, _ := url.Parse(srv.URL + "/")
	if _, err := b.Render(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{"/api/after-consent", "/api/dbl", "/api/ctx-export", "/api/dropped", "/api/focused", "/api/wizard-done", "/api/mobile-menu", "/api/page3", "/api/canvas-button", "/api/shortcut", "/api/chord2"} {
		if hits[want] == 0 {
			t.Errorf("%s was not requested; hits: %v", want, hits)
		}
	}
}

// A page that installs a service worker is loaded again once the worker is
// ready, and what the worker serves is read.
func TestServiceWorkerSecondLoad(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sw.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `self.addEventListener('install', (e) => self.skipWaiting());
self.addEventListener('activate', (e) => e.waitUntil(self.clients.claim()));
self.addEventListener('fetch', (e) => { if (e.request.mode === 'navigate') e.respondWith(new Response('<!doctype html><a href="/from-worker/x">x</a>', {headers: {'Content-Type': 'text/html'}})); });`)
		default:
			fmt.Fprint(w, `<!doctype html><html><body><p>app</p><script>navigator.serviceWorker.register('/sw.js');</script></body></html>`)
		}
	}))
	defer srv.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	b := launch(t, Options{Proxy: px.Addr(), ProxyAuth: px.Auth(), PageTime: 10 * time.Second})
	u, _ := url.Parse(srv.URL + "/")
	p, err := b.Render(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(p.Links, " "), "/from-worker/x") {
		t.Errorf("the worker's page was not seen: %v", p.Links)
	}
}
