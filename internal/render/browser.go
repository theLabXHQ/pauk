package render

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Verdict is the decision for one request the page wants to make.
type Verdict uint8

const (
	Allow Verdict = iota
	Block
)

// Options configures a Browser.
type Options struct {
	Path      string // browser executable; empty = search PATH
	Proxy     string // host:port of the egress proxy; empty = direct
	ProxyAuth string // "user:password" the egress proxy asks for; empty = none
	NoSandbox bool   // must be set explicitly; never implied
	UserAgent string
	PageTime  time.Duration // hard deadline per page; default 20s
	Quiet     time.Duration // network-quiet window that ends a load; default 500ms
	// Decide is asked about every request before it leaves the browser.
	// resourceType is the CDP type: Document, Script, XHR, Fetch, Image ...
	Decide func(u *url.URL, method, resourceType string, isNavigation bool) Verdict
	// Headers returns extra headers for an allowed request, or nil.
	Headers func(u *url.URL) map[string]string

	// Interact makes Render scroll the page and click its controls after it
	// has loaded. Navigations a click starts are recorded, not followed.
	Interact     bool
	MaxClicks    int           // per page; default 40
	InteractTime time.Duration // per page; default 10s
	// MayClick is asked before each click with the page host and a
	// signature of the control; returning false skips it. May be nil.
	MayClick func(host, signature string) bool
	// TrustedHost says whether a request target may see credentials; the
	// Authorization header of such requests is remembered by RunFlow.
	TrustedHost func(u *url.URL) bool
}

// Request is one request a rendered page attempted.
type Request struct {
	URL         string
	Method      string
	Type        string // CDP resource type
	HeaderNames []string
	BodyKeys    []string
	Blocked     bool
}

// Page is the outcome of rendering one URL.
type Page struct {
	FinalURL string
	HTML     string    // serialized DOM after the page settled, shadow roots included
	Requests []Request // every request the page attempted, in order
	Routes   []string  // URLs reached by same-document navigation (pushState, hash)
	Links    []string  // absolute URLs of anchors seen in the DOM at any point, fragments kept
	Clicks   int       // controls clicked
	Hovers   int       // elements the mouse rested on
	Typed    int       // text fields typed into
	Skipped  int       // controls not clicked because their label suggests a destructive action
	TimedOut bool
}

// Browser is one Chromium process. Render is safe for concurrent use.
type Browser struct {
	opt     Options
	cmd     *exec.Cmd
	c       *conn
	dataDir string
	ctxID   string
	once    sync.Once
}

// FindBrowser returns the path of an installed Chromium-family browser:
// PAUK_BROWSER, else one that actually starts (a stale wrapper script or a
// binary missing its libraries is skipped), searched in two passes.
//
// chrome-headless-shell comes first, wherever it is: on PATH, in PAUK's own
// install directory ('pauk browser install' puts it there) or in a
// Playwright cache. It is the build of Chromium made for automation, without
// the browser's own interface; on the SPA bed it held a third of the memory
// full Chromium did (759 MB against 2,242) for the same findings, and
// finished sooner. Full browsers are the second pass.
func FindBrowser() (string, error) {
	if p := os.Getenv("PAUK_BROWSER"); p != "" {
		return p, nil
	}
	var tried []string
	try := func(p string) bool {
		if p == "" {
			return false
		}
		if runs(p) {
			return true
		}
		tried = append(tried, p)
		return false
	}
	glob := func(pats ...string) []string {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		var out []string
		for _, pat := range pats {
			found, _ := filepath.Glob(filepath.Join(home, pat))
			sort.Sort(sort.Reverse(sort.StringSlice(found)))
			out = append(out, found...)
		}
		return out
	}
	onPath := func(names ...string) []string {
		var out []string
		for _, n := range names {
			if p, err := exec.LookPath(n); err == nil {
				out = append(out, p)
			}
		}
		return out
	}
	var order []string
	order = append(order, onPath("chrome-headless-shell")...)
	order = append(order, Installed())
	order = append(order, glob(".cache/ms-playwright/chromium_headless_shell-*/chrome-*/chrome-headless-shell")...)
	order = append(order, onPath("chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome")...)
	order = append(order, glob(".cache/ms-playwright/chromium-*/chrome-linux*/chrome",
		"Library/Caches/ms-playwright/chromium-*/chrome-mac*/*.app/Contents/MacOS/*")...)
	for _, p := range order {
		if try(p) {
			return p, nil
		}
	}
	msg := "no working Chromium or Chrome found; run 'pauk browser install', or pass --browser PATH"
	if len(tried) > 0 {
		msg += " (found but did not start: " + strings.Join(tried, ", ") + ")"
	}
	return "", errors.New(msg)
}

// runs reports whether the browser at p starts and answers --version.
func runs(p string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, p, "--version").Output()
	return err == nil && len(bytes.TrimSpace(out)) > 0
}

// Launch starts the browser.
func Launch(ctx context.Context, opt Options) (*Browser, error) {
	if opt.Path == "" {
		p, err := FindBrowser()
		if err != nil {
			return nil, err
		}
		opt.Path = p
	}
	if opt.PageTime <= 0 {
		opt.PageTime = 20 * time.Second
	}
	if opt.Quiet <= 0 {
		opt.Quiet = 500 * time.Millisecond
	}
	if opt.MaxClicks <= 0 {
		opt.MaxClicks = 40
	}
	if opt.InteractTime <= 0 {
		opt.InteractTime = 10 * time.Second
	}
	dir, err := os.MkdirTemp("", "pauk-browser-")
	if err != nil {
		return nil, err
	}
	args := []string{
		"--headless=new",
		"--remote-debugging-pipe",
		"--user-data-dir=" + dir,
		"--no-first-run", "--no-default-browser-check",
		"--disable-background-networking", "--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows", "--disable-renderer-backgrounding",
		"--disable-breakpad", "--disable-client-side-phishing-detection",
		"--disable-component-update", "--disable-default-apps", "--disable-extensions",
		"--disable-sync", "--disable-domain-reliability", "--disable-hang-monitor",
		"--disable-prompt-on-repost", "--metrics-recording-only",
		"--no-pings", "--password-store=basic", "--use-mock-keychain", "--mute-audio",
		"--disable-features=Translate,MediaRouter,OptimizationHints,AutofillServerCommunication,InterestFeedContentSuggestions",
		"--ignore-certificate-errors", // the HTTP engine records certificate problems; the page must still load
		"--window-size=1280,900",
		"--disable-dev-shm-usage",
		// WebRTC would send UDP around the guarded proxy (to internal
		// addresses, and STUN reveals the machine's own address).
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--webrtc-ip-handling-policy=disable_non_proxied_udp",
	}
	if opt.Proxy != "" {
		// Everything, loopback included, goes through PAUK's guarded proxy.
		args = append(args, "--proxy-server=http://"+opt.Proxy, "--proxy-bypass-list=<-loopback>")
	}
	if opt.NoSandbox {
		args = append(args, "--no-sandbox")
	}
	if opt.UserAgent != "" {
		args = append(args, "--user-agent="+opt.UserAgent)
	}
	args = append(args, "about:blank")

	// The browser reads commands on fd 3 and writes replies on fd 4.
	cmdR, cmdW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		cmdR.Close()
		cmdW.Close()
		return nil, err
	}
	cmd := exec.Command(opt.Path, args...)
	cmd.ExtraFiles = []*os.File{cmdR, outW}
	var stderr strings.Builder
	cmd.Stderr = &limitedWriter{b: &stderr, n: 8 << 10}
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{cmdR, cmdW, outR, outW} {
			f.Close()
		}
		os.RemoveAll(dir)
		return nil, fmt.Errorf("start %s: %w", opt.Path, err)
	}
	cmdR.Close()
	outW.Close()
	b := &Browser{opt: opt, cmd: cmd, c: newConn(outR, cmdW), dataDir: dir}

	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var cr struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := b.c.call(startCtx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &cr); err != nil {
		b.Close()
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "sandbox") || strings.Contains(msg, "namespace") {
			return nil, fmt.Errorf("browser could not start with its sandbox (%v); if you accept running it unsandboxed, pass --no-sandbox", err)
		}
		return nil, fmt.Errorf("browser did not start: %v: %s", err, lastLine(msg))
	}
	b.ctxID = cr.BrowserContextID
	b.c.send("", "Browser.setDownloadBehavior", map[string]any{"behavior": "deny", "browserContextId": b.ctxID})
	b.watchServiceWorkers()
	return b, nil
}

// watchServiceWorkers puts the browser's service workers under the same
// request policy as pages. A service worker is not a child of the page that
// registered it, so the page's own interception never sees what it sends
// (a POST from its install handler, say).
func (b *Browser) watchServiceWorkers() {
	ch := b.c.subscribe("")
	go func() {
		for {
			var ev event
			select {
			case <-b.c.done:
				return
			case ev = <-ch:
			}
			switch ev.Method {
			case "Target.attachedToTarget":
				var p struct {
					SessionID  string `json:"sessionId"`
					TargetInfo struct {
						Type string `json:"type"`
					} `json:"targetInfo"`
				}
				if json.Unmarshal(ev.Params, &p) != nil || p.SessionID == "" {
					continue
				}
				if p.TargetInfo.Type == "service_worker" {
					b.c.route(p.SessionID, ch)
					b.c.send(p.SessionID, "Fetch.enable", b.fetchParams())
				}
				b.c.send(p.SessionID, "Runtime.runIfWaitingForDebugger", nil)
			case "Target.detachedFromTarget":
				var p struct {
					SessionID string `json:"sessionId"`
				}
				if json.Unmarshal(ev.Params, &p) == nil && p.SessionID != "" {
					b.c.unsubscribe(p.SessionID)
				}
			case "Fetch.authRequired":
				if ev.Session != "" {
					b.answerAuth(ev.Session, ev.Params)
				}
			case "Fetch.requestPaused":
				var p struct {
					RequestID string `json:"requestId"`
					Request   struct {
						URL    string `json:"url"`
						Method string `json:"method"`
					} `json:"request"`
					ResourceType string `json:"resourceType"`
				}
				if json.Unmarshal(ev.Params, &p) != nil || ev.Session == "" {
					continue
				}
				v := Allow
				if u, err := url.Parse(p.Request.URL); err == nil && (u.Scheme == "http" || u.Scheme == "https") && b.opt.Decide != nil {
					v = b.opt.Decide(u, p.Request.Method, p.ResourceType, false)
				}
				if v == Block {
					b.c.send(ev.Session, "Fetch.failRequest", map[string]any{"requestId": p.RequestID, "errorReason": "BlockedByClient"})
				} else {
					b.c.send(ev.Session, "Fetch.continueRequest", map[string]any{"requestId": p.RequestID})
				}
			}
		}
	}()
	b.c.send("", "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true,
		"filter": []map[string]any{{"type": "service_worker", "exclude": false}, {"exclude": true}}})
}

// fetchParams are those of Fetch.enable: every request paused before it
// leaves, and the egress proxy's challenge handed to answerAuth.
func (b *Browser) fetchParams() map[string]any {
	m := map[string]any{"patterns": []map[string]any{{"urlPattern": "*", "requestStage": "Request"}}}
	if b.opt.ProxyAuth != "" {
		m["handleAuthRequests"] = true
	}
	return m
}

// answerAuth answers Fetch.authRequired: the egress proxy gets its password;
// a site asking for credentials is refused, as it was before the browser
// was asked to handle challenges (PAUK sends its own credentials through
// the request headers, never through a prompt).
func (b *Browser) answerAuth(sid string, params json.RawMessage) {
	var p struct {
		RequestID     string `json:"requestId"`
		AuthChallenge struct {
			Source string `json:"source"`
		} `json:"authChallenge"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == "" {
		return
	}
	resp := map[string]any{"response": "CancelAuth"}
	if user, pass, ok := strings.Cut(b.opt.ProxyAuth, ":"); ok && p.AuthChallenge.Source == "Proxy" {
		resp = map[string]any{"response": "ProvideCredentials", "username": user, "password": pass}
	}
	b.c.send(sid, "Fetch.continueWithAuth", map[string]any{"requestId": p.RequestID, "authChallengeResponse": resp})
}

type limitedWriter struct {
	mu sync.Mutex
	b  *strings.Builder
	n  int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if room := w.n - w.b.Len(); room > 0 {
		if len(p) > room {
			w.b.Write(p[:room])
		} else {
			w.b.Write(p)
		}
	}
	w.mu.Unlock()
	return len(p), nil
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// Close terminates the browser and removes its profile directory.
func (b *Browser) Close() {
	b.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		b.c.call(ctx, "", "Browser.close", nil, nil)
		cancel()
		b.c.w.Close()
		done := make(chan struct{})
		go func() { b.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			b.cmd.Process.Kill()
			<-done
		}
		// Chromium leaves helper files behind for a moment; retry once.
		if os.RemoveAll(b.dataDir) != nil {
			time.Sleep(200 * time.Millisecond)
			os.RemoveAll(b.dataDir)
		}
	})
}

// Alive reports whether the browser connection is still up.
func (b *Browser) Alive() bool {
	select {
	case <-b.c.done:
		return false
	default:
		return true
	}
}

// serializeJS returns the document HTML with open shadow roots inlined, so
// links inside web components are visible to the HTML extractor.
const serializeJS = `(() => {
  const out = [document.documentElement ? document.documentElement.outerHTML : ""];
  let n = 0;
  const walk = (root) => {
    for (const el of root.querySelectorAll("*")) {
      const sr = el.shadowRoot || (window.__paukShadow && window.__paukShadow.get(el));
      if (sr && n++ < 500) { out.push(sr.innerHTML); walk(sr); }
    }
  };
  try { walk(document); } catch (e) {}
  for (const f of document.querySelectorAll("iframe")) {
    try { if (f.contentDocument && n++ < 500) out.push(f.contentDocument.documentElement.outerHTML); } catch (e) {}
  }
  // Bounded: a page can be arbitrarily large.
  return out.join("\n").slice(0, 8 << 20);
})()`

// initJS runs in every document before the page's own scripts.
//
// window.open is replaced: a new window would be a tab PAUK does not control,
// so the URL is noted and no window is opened. addEventListener is wrapped to
// remember which elements get a pointer handler from script; those are
// controls even when nothing in the markup says so.
const initJS = `(() => {
  if (window.__paukInit) return;
  window.__paukInit = true;
  // No peer connections: their traffic does not go through the proxy that
  // judges every request.
  try {
    for (const k of ['RTCPeerConnection', 'webkitRTCPeerConnection']) {
      if (window[k]) window[k] = function () { throw new DOMException('disabled', 'NotSupportedError'); };
    }
  } catch (e) {}
  const opened = [];
  window.__paukOpened = opened;
  window.open = function (u) {
    try { if (u && opened.length < 200) opened.push(String(new URL(u, location.href))); } catch (e) {}
    return null;
  };
  // A beacon, or a keep-alive request, outlives the page: one sent while the
  // page is torn down escapes the interception that judges requests. They
  // become ordinary requests, judged while the page is open and dropped
  // with it.
  try {
    if (navigator.sendBeacon) {
      navigator.sendBeacon = function (u, data) {
        try { fetch(u, { method: 'POST', body: data, credentials: 'include' }).catch(() => {}); } catch (e) {}
        return true;
      };
    }
    const f = window.fetch;
    window.fetch = function (input, init) {
      if (init && init.keepalive) { init = Object.assign({}, init); delete init.keepalive; }
      return f.call(this, input, init);
    };
  } catch (e) {}
  // A page that installs a service worker is loaded once more after the
  // worker is ready: what the worker serves (an offline shell, rewritten
  // pages) is seen on the second load.
  try {
    if (navigator.serviceWorker && navigator.serviceWorker.register) {
      const reg = navigator.serviceWorker.register.bind(navigator.serviceWorker);
      navigator.serviceWorker.register = function () { window.__paukSW = true; return reg.apply(null, arguments); };
    }
  } catch (e) {}
  // Timers a page sets to act a little later (show a panel, fetch more)
  // are counted, so that the renderer can wait for them to fire.
  let pending = 0;
  window.__paukTimers = () => pending;
  const st = window.setTimeout;
  window.setTimeout = function (fn, ms, ...rest) {
    const d = Number(ms) || 0;
    if (typeof fn !== 'function' || d < 50 || d > 4000) return st.call(this, fn, ms, ...rest);
    pending++;
    let done = false;
    const id = st.call(this, function () { if (!done) { done = true; pending--; } return fn.apply(this, arguments); }, ms, ...rest);
    return id;
  };
  const ric = window.requestIdleCallback;
  if (ric) window.requestIdleCallback = function (fn, opt) { return st.call(window, () => fn({ didTimeout: false, timeRemaining: () => 10 }), 1); };
  // What intersection observers watch is noted, so that each element can be
  // brought into view on purpose instead of by scrolling and hoping.
  const observed = [];
  window.__paukObserved = observed;
  const IO = window.IntersectionObserver;
  if (IO) {
    const W = function (cb, opt) {
      const seen = new WeakSet();
      const wrapped = function (entries, obs) {
        try { for (const e of entries) if (e.isIntersecting) seen.add(e.target); } catch (e) {}
        return cb.call(this, entries, obs);
      };
      const o = new IO(wrapped, opt);
      const ob = o.observe.bind(o);
      o.observe = function (t) { try { if (observed.length < 200 && t) observed.push({ t, cb: wrapped, o, seen }); } catch (e) {} return ob(t); };
      return o;
    };
    W.prototype = IO.prototype;
    window.IntersectionObserver = W;
  }
  // Closed shadow roots stay closed to the page; the crawler keeps a
  // reference so that it can read and click inside them.
  const shadows = new WeakMap();
  window.__paukShadow = shadows;
  const attach = Element.prototype.attachShadow;
  Element.prototype.attachShadow = function (o) {
    const r = attach.call(this, o);
    try { if (o && o.mode === 'closed') shadows.set(this, r); } catch (e) {}
    return r;
  };
  const marked = new WeakSet();
  window.__paukMarked = marked;
  const hover = new WeakSet();
  window.__paukHover = hover;
  // Elements that act on a double click, a right click, a drag, a drop or
  // focus: the interaction fires those events at them.
  const special = [], specialOf = new WeakMap();
  window.__paukSpecial = special;
  window.__paukSpecialOf = specialOf;
  const kinds = { dblclick: 1, contextmenu: 1, dragstart: 1, drop: 1, focusin: 1, focus: 1 };
  // Keyboard handlers of the whole page (shortcuts): their source names
  // the keys they wait for.
  const keyFns = [];
  window.__paukKeys = keyFns;
  const add = EventTarget.prototype.addEventListener;
  EventTarget.prototype.addEventListener = function (type, fn, opt) {
    try {
      if ((type === 'click' || type === 'mousedown' || type === 'mouseup' || type === 'pointerdown' || type === 'pointerup' || type === 'touchstart') &&
          this instanceof Element && this !== document.documentElement && this !== document.body) marked.add(this);
      if ((type === 'mouseenter' || type === 'mouseover' || type === 'pointerenter') &&
          this instanceof Element && this !== document.documentElement && this !== document.body) hover.add(this);
      if ((type === 'keydown' || type === 'keyup' || type === 'keypress') && (this === window || this === document || this === document.body || this === document.documentElement) && keyFns.length < 20 && typeof fn === 'function') keyFns.push(fn);
      if (kinds[type] && this instanceof Element && this !== document.documentElement && this !== document.body && special.length < 300) {
        let s = specialOf.get(this);
        if (!s) { s = new Set(); specialOf.set(this, s); special.push(this); }
        s.add(type === 'focus' ? 'focusin' : type);
      }
    } catch (e) {}
    return add.call(this, type, fn, opt);
  };
})()`

// bodyKeys returns the top-level keys of a JSON or form-encoded request body.
func bodyKeys(post string, headers map[string]string) []string {
	post = strings.TrimSpace(post)
	if post == "" {
		return nil
	}
	if post[0] == '{' {
		var m map[string]json.RawMessage
		if json.Unmarshal([]byte(post), &m) == nil {
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			return keys
		}
		return nil
	}
	if vals, err := url.ParseQuery(post); err == nil && strings.Contains(post, "=") {
		keys := make([]string, 0, len(vals))
		for k := range vals {
			keys = append(keys, k)
		}
		return keys
	}
	return nil
}

// ProfileDir is exposed for tests.
func (b *Browser) ProfileDir() string { return filepath.Clean(b.dataDir) }
