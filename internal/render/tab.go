package render

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// longLived is the age after which a request still in flight is taken to be
// a long poll or a stream and no longer holds the page back.
const longLived = 1500 * time.Millisecond

// streamURL matches the transports of the common real-time libraries, whose
// requests are held open by the server.
var streamURL = regexp.MustCompile(`(?i)/(socket\.io|engine\.io|sockjs|signalr|cometd|eventsource|longpoll|long-poll)(/|\?|$)`)

// tab is one browser tab under PAUK's control.
type tab struct {
	b        *Browser
	sid      string
	targetID string
	events   chan event
	page     *Page

	inflight map[string]time.Time
	last     time.Time // last network activity
	loaded   bool
	first    bool // the next Document request is the navigation we asked for
	// pinned: navigations of the main frame are recorded and answered with
	// "204 No Content", so the document under interaction stays loaded.
	pinned bool
	// auth is the last Authorization header an allowed request carried.
	auth string
	// children are the sessions of frames and workers attached to this tab.
	children []string
}

// openTab creates a tab in the browser's context and prepares interception.
func (b *Browser) openTab(ctx context.Context) (*tab, func(), error) {
	var tr struct {
		TargetID string `json:"targetId"`
	}
	// Each page gets a window of its own: a background tab of a shared
	// window produces no frames, and observers and pointer events that
	// depend on layout then never fire.
	if err := b.c.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": b.ctxID, "newWindow": true, "background": false}, &tr); err != nil {
		return nil, nil, err
	}
	closeTarget := func() { b.c.send("", "Target.closeTarget", map[string]any{"targetId": tr.TargetID}) }
	var ar struct {
		SessionID string `json:"sessionId"`
	}
	if err := b.c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": tr.TargetID, "flatten": true}, &ar); err != nil {
		closeTarget()
		return nil, nil, err
	}
	t := &tab{b: b, sid: ar.SessionID, targetID: tr.TargetID, events: b.c.subscribe(ar.SessionID),
		inflight: map[string]time.Time{}, first: true, page: &Page{}}
	done := func() {
		b.c.unsubscribe(t.sid)
		for _, c := range t.children {
			b.c.unsubscribe(c)
		}
		closeTarget()
	}
	for _, m := range []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
		{"Network.enable", map[string]any{"maxPostDataSize": 65536}},
		{"Network.setBypassServiceWorker", map[string]any{"bypass": true}},
		{"Fetch.enable", b.fetchParams()},
		{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": initJS}},
		// Frames in other processes and workers are targets of their own:
		// they are held at start until interception is on for them too.
		{"Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true}},
		{"Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}},
	} {
		if err := b.c.call(ctx, t.sid, m.method, m.params, nil); err != nil {
			done()
			return nil, nil, err
		}
	}
	// Deny every permission. Resetting alone is not enough: a headless
	// browser has nobody to ask and answers some prompts with yes.
	b.c.send("", "Browser.resetPermissions", map[string]any{"browserContextId": b.ctxID})
	for _, name := range deniedPermissions {
		b.c.send("", "Browser.setPermission", map[string]any{"permission": map[string]any{"name": name}, "setting": "denied", "browserContextId": b.ctxID})
	}
	return t, done, nil
}

// navigate starts loading u. Page.navigate only returns once the navigation
// request has been let through, and that happens in wait: the result arrives
// on the returned channel.
func (t *tab) navigate(ctx context.Context, u string) <-chan error {
	t.loaded, t.first = false, true
	navErr := make(chan error, 1)
	go func() {
		var nr struct {
			ErrorText string `json:"errorText"`
		}
		err := t.b.c.call(ctx, t.sid, "Page.navigate", map[string]any{"url": u}, &nr)
		if err == nil && nr.ErrorText != "" {
			err = errors.New(nr.ErrorText)
		}
		navErr <- err
	}()
	return navErr
}

// wait handles the tab's events until the network has been quiet for the
// given window, or until max has passed (reported as timedOut). With
// needLoad it also waits for the load event.
func (t *tab) wait(ctx context.Context, max, quiet time.Duration, needLoad bool, navErr <-chan error) (timedOut bool, err error) {
	deadline := time.NewTimer(max)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	t.last = time.Now()
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-t.b.c.done:
			return false, errClosed
		case <-deadline.C:
			return true, nil
		case err := <-navErr:
			if err != nil {
				return false, fmt.Errorf("navigate: %w", err)
			}
			navErr = nil
		case <-tick.C:
			if (needLoad && !t.loaded) || time.Since(t.last) < quiet {
				continue
			}
			busy := false
			for _, since := range t.inflight {
				if time.Since(since) < longLived {
					busy = true
					break
				}
			}
			if !busy {
				return false, nil
			}
		case ev := <-t.events:
			t.handle(ev)
		}
	}
}

func (t *tab) handle(ev event) {
	sid := ev.Session
	if sid == "" {
		sid = t.sid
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
			return
		}
		c := t.b.c
		if len(t.children) < 64 {
			t.children = append(t.children, p.SessionID)
			c.route(p.SessionID, t.events)
			c.send(p.SessionID, "Network.enable", map[string]any{"maxPostDataSize": 65536})
			c.send(p.SessionID, "Fetch.enable", t.b.fetchParams())
			if p.TargetInfo.Type == "iframe" || p.TargetInfo.Type == "page" {
				c.send(p.SessionID, "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true})
			}
		}
		c.send(p.SessionID, "Runtime.runIfWaitingForDebugger", nil)
	case "Fetch.authRequired":
		t.b.answerAuth(sid, ev.Params)
	case "Fetch.requestPaused":
		var p struct {
			RequestID string `json:"requestId"`
			FrameID   string `json:"frameId"`
			Request   struct {
				URL      string            `json:"url"`
				Method   string            `json:"method"`
				Headers  map[string]string `json:"headers"`
				PostData string            `json:"postData"`
			} `json:"request"`
			ResourceType string `json:"resourceType"`
		}
		if json.Unmarshal(ev.Params, &p) != nil {
			return
		}
		isNav := t.first && p.ResourceType == "Document" && sid == t.sid
		if isNav {
			t.first = false
		}
		t.last = time.Now()
		if t.pinned && !isNav && p.ResourceType == "Document" && p.FrameID == t.targetID {
			// A click wants to leave the page. Note where to, and stay.
			if strings.HasPrefix(p.Request.URL, "http") {
				r := Request{URL: p.Request.URL, Method: p.Request.Method, Type: "Document", Blocked: true}
				r.BodyKeys = bodyKeys(p.Request.PostData, p.Request.Headers)
				t.page.Requests = append(t.page.Requests, r)
			}
			t.b.c.send(sid, "Fetch.fulfillRequest", map[string]any{"requestId": p.RequestID, "responseCode": 204})
			return
		}
		t.decide(sid, p.RequestID, p.Request.URL, p.Request.Method, p.ResourceType, p.Request.Headers, p.Request.PostData, isNav)
	case "Network.requestWillBeSent":
		var p struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
			Request   struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			t.last = time.Now()
			// Streams and long polls stay open by design; waiting for
			// them would hold every page for the full grace period.
			if p.Type != "EventSource" && p.Type != "WebSocket" && p.Type != "Ping" && !streamURL.MatchString(p.Request.URL) {
				t.inflight[sid+p.RequestID] = time.Now()
			}
		}
	case "Network.loadingFinished", "Network.loadingFailed":
		var p struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			delete(t.inflight, sid+p.RequestID)
			t.last = time.Now()
		}
	case "Network.webSocketCreated":
		var p struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.URL != "" {
			t.page.Requests = append(t.page.Requests, Request{URL: p.URL, Method: "GET", Type: "WebSocket"})
		}
	case "Page.loadEventFired":
		if sid == t.sid {
			t.loaded = true
		}
		t.last = time.Now()
	case "Page.navigatedWithinDocument":
		var p struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.URL != "" && sid == t.sid {
			t.page.Routes = append(t.page.Routes, p.URL)
			t.last = time.Now()
		}
	case "Page.frameNavigated":
		var p struct {
			Frame struct {
				URL         string `json:"url"`
				URLFragment string `json:"urlFragment"`
				ParentID    string `json:"parentId"`
			} `json:"frame"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && sid == t.sid && p.Frame.ParentID == "" && strings.HasPrefix(p.Frame.URL, "http") {
			t.page.FinalURL = p.Frame.URL + p.Frame.URLFragment
		}
	case "Page.javascriptDialogOpening":
		// Dismiss, never accept: accepting can confirm a destructive action.
		t.b.c.send(sid, "Page.handleJavaScriptDialog", map[string]any{"accept": false})
	}
}

// decide applies the caller's policy to one paused request.
func (t *tab) decide(sid, id, rawURL, method, rtype string, headers map[string]string, post string, isNav bool) {
	b := t.b
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		// data:, blob:, about: and friends never leave the machine.
		b.c.send(sid, "Fetch.continueRequest", map[string]any{"requestId": id})
		return
	}
	v := Allow
	if b.opt.Decide != nil {
		v = b.opt.Decide(u, method, rtype, isNav)
	}
	if !isNav {
		r := Request{URL: rawURL, Method: method, Type: rtype, Blocked: v == Block}
		for k := range headers {
			r.HeaderNames = append(r.HeaderNames, k)
		}
		r.BodyKeys = bodyKeys(post, headers)
		t.page.Requests = append(t.page.Requests, r)
	}
	if v == Block {
		b.c.send(sid, "Fetch.failRequest", map[string]any{"requestId": id, "errorReason": "BlockedByClient"})
		return
	}
	if b.opt.TrustedHost != nil && b.opt.TrustedHost(u) {
		for k, val := range headers {
			if strings.EqualFold(k, "Authorization") && val != "" {
				t.auth = val
			}
		}
	}
	params := map[string]any{"requestId": id}
	if b.opt.Headers != nil {
		if extra := b.opt.Headers(u); len(extra) > 0 {
			merged := make([]map[string]string, 0, len(headers)+len(extra))
			for k, val := range headers {
				if _, over := extra[k]; !over {
					merged = append(merged, map[string]string{"name": k, "value": val})
				}
			}
			for k, val := range extra {
				merged = append(merged, map[string]string{"name": k, "value": val})
			}
			params["headers"] = merged
		}
	}
	b.c.send(sid, "Fetch.continueRequest", params)
}

// evalAwait is eval for an expression whose value is a promise.
func (t *tab) evalAwait(ctx context.Context, expr string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var er struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
	}
	if err := t.b.c.call(ctx, t.sid, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true, "timeout": 4000}, &er); err != nil {
		return err
	}
	if out != nil && len(er.Result.Value) > 0 {
		return json.Unmarshal(er.Result.Value, out)
	}
	return nil
}

// eval runs an expression in the page and decodes its JSON-serializable
// value into out (which may be nil).
func (t *tab) eval(ctx context.Context, expr string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var er struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	// The call must not block event handling for long: a page whose script
	// is stuck would otherwise stall the tab.
	if err := t.b.c.call(ctx, t.sid, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "timeout": 4000}, &er); err != nil {
		return err
	}
	if er.ExceptionDetails != nil {
		return errors.New("script error: " + er.ExceptionDetails.Text)
	}
	if out != nil && len(er.Result.Value) > 0 {
		return json.Unmarshal(er.Result.Value, out)
	}
	return nil
}

// Render loads u in a fresh tab and returns what the page did.
func (b *Browser) Render(ctx context.Context, u *url.URL) (*Page, error) {
	if !b.Alive() {
		return nil, errClosed
	}
	budget := b.opt.PageTime + 10*time.Second
	if b.opt.Interact {
		budget += b.opt.InteractTime
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	t, done, err := b.openTab(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	t.page.FinalURL = u.String()
	timedOut, err := t.wait(ctx, b.opt.PageTime, b.opt.Quiet, true, t.navigate(ctx, u.String()))
	if err != nil {
		return nil, err
	}
	t.page.TimedOut = timedOut
	t.awaitTimers(ctx)
	if t.eval(ctx, helperJS, nil) == nil {
		if b.opt.Interact {
			t.interact(ctx, u.Host)
		} else {
			t.collectLinks(ctx)
		}
	}
	var sw bool
	// Registered during this load: the page itself came from the network,
	// whether or not the worker has claimed it since.
	if t.eval(ctx, "!!(window.__paukSW && navigator.serviceWorker)", &sw) == nil && sw {
		var ready bool
		t.evalAwait(ctx, "Promise.race([navigator.serviceWorker.ready.then(() => true), new Promise((r) => setTimeout(() => r(false), 3000))])", &ready)
		// Requests normally bypass workers so that every one is seen by
		// the interception; for this load the worker answers. What it
		// fetches still leaves through the proxy and its address guard.
		if ready && b.c.call(ctx, t.sid, "Network.setBypassServiceWorker", map[string]any{"bypass": false}, nil) == nil {
			if _, err := t.wait(ctx, b.opt.PageTime/2, b.opt.Quiet, true, t.navigate(ctx, u.String())); err == nil && t.eval(ctx, helperJS, nil) == nil {
				t.collectLinks(ctx)
			}
			b.c.call(ctx, t.sid, "Network.setBypassServiceWorker", map[string]any{"bypass": true}, nil)
		}
	}
	var html string
	if t.eval(ctx, serializeJS, &html) == nil {
		t.page.HTML = html
	}
	return t.page, nil
}

// deniedPermissions are refused in every rendered page.
var deniedPermissions = []string{"geolocation", "notifications", "camera", "microphone", "midi", "clipboard-read", "clipboard-write",
	"background-sync", "accelerometer", "gyroscope", "magnetometer", "payment-handler", "persistent-storage", "idle-detection",
	"window-management", "local-fonts", "display-capture", "storage-access", "top-level-storage-access", "background-fetch", "screen-wake-lock", "nfc"}

// maxTimerWait bounds how long a page's short timers are waited for.
const maxTimerWait = 4500 * time.Millisecond

// awaitTimers lets the short timers a page has set fire, and what they start
// settle, within maxTimerWait.
func (t *tab) awaitTimers(ctx context.Context) {
	end := time.Now().Add(maxTimerWait)
	for time.Now().Before(end) && ctx.Err() == nil {
		var n int
		if t.eval(ctx, "window.__paukTimers ? window.__paukTimers() : 0", &n) != nil || n <= 0 {
			return
		}
		left := time.Until(end)
		if left > 600*time.Millisecond {
			left = 600 * time.Millisecond
		}
		if _, err := t.wait(ctx, left, 200*time.Millisecond, false, nil); err != nil {
			return
		}
	}
}
