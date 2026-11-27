package render

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Flow is a recorded user flow in the JSON format that Chrome DevTools
// Recorder exports. PAUK replays it once, before the crawl, to sign in.
type Flow struct {
	Title string     `json:"title"`
	Steps []FlowStep `json:"steps"`
	// Secrets are the values taken from the environment while the flow was
	// read: what must not appear in any output.
	Secrets []string `json:"-"`
}

// FlowStep is one step of a Flow. Unknown step types are skipped.
type FlowStep struct {
	Type      string            `json:"type"`
	URL       string            `json:"url"`
	Selectors []json.RawMessage `json:"selectors"`
	Value     string            `json:"value"`
	Key       string            `json:"key"`
	Timeout   int               `json:"timeout"` // milliseconds
}

// Cookie is a browser cookie after a flow has run.
type Cookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Secure   bool    `json:"secure"`
	HTTPOnly bool    `json:"httpOnly"`
	Expires  float64 `json:"expires"`
}

// FlowResult is the session a flow established.
type FlowResult struct {
	Cookies       []Cookie
	Authorization string // last Authorization header a page request carried, if any
	// StorageToken is a token-like value found in localStorage or
	// sessionStorage under StorageKey, for applications that keep their
	// bearer token there and had no reason to send it during the flow.
	StorageToken, StorageKey string
	FinalURL                 string
	Steps                    int // steps executed
}

// ParseFlow decodes a recording. "${NAME}" in a step's value or URL is
// replaced by the environment variable NAME, so that passwords need not be
// stored in the file.
func ParseFlow(data []byte) (*Flow, error) {
	var f Flow
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("flow: %w", err)
	}
	if len(f.Steps) == 0 {
		return nil, errors.New("flow: no steps")
	}
	for i := range f.Steps {
		s := &f.Steps[i]
		// Only what is typed into a field is a secret. A URL taken from the
		// environment is the target's address, which every record carries.
		var ignored []string
		for _, p := range []struct {
			s       *string
			secrets *[]string
		}{{&s.Value, &f.Secrets}, {&s.URL, &ignored}} {
			v, err := expandEnv(*p.s, p.secrets)
			if err != nil {
				return nil, fmt.Errorf("flow step %d: %w", i+1, err)
			}
			*p.s = v
		}
	}
	return &f, nil
}

// expandEnv replaces ${NAME} by the environment's value and appends the
// values it used to secrets.
func expandEnv(s string, secrets *[]string) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var missing string
	out := os.Expand(s, func(name string) string {
		v, ok := os.LookupEnv(name)
		if !ok && missing == "" {
			missing = name
		}
		if ok && v != "" {
			*secrets = append(*secrets, v)
		}
		return v
	})
	if missing != "" {
		return "", fmt.Errorf("environment variable %s is not set", missing)
	}
	return out, nil
}

// findJS locates the element a Recorder step names. Each entry of the
// selector list is an alternative; an alternative with several parts descends
// through shadow roots. Prefixes: aria/, text/, xpath/, pierce/; anything
// else is CSS.
const findJS = `(alts) => {
  const deep = (root, fn) => {
    for (const el of root.querySelectorAll('*')) {
      if (fn(el)) return el;
      const sr = el.shadowRoot || (window.__paukShadow && window.__paukShadow.get(el));
      if (sr) { const r = deep(sr, fn); if (r) return r; }
    }
    return null;
  };
  const norm = (s) => (s || '').replace(/\s+/g, ' ').trim();
  const one = (root, s) => {
    try {
      if (s.startsWith('xpath/')) {
        return document.evaluate(s.slice(6), root.nodeType === 9 ? root : document, null, 9, null).singleNodeValue;
      }
      if (s.startsWith('text/')) {
        const want = norm(s.slice(5));
        let best = null;
        deep(root, (el) => { if (norm(el.innerText).includes(want)) best = el; return false; });
        return best;
      }
      if (s.startsWith('aria/')) {
        const want = norm(s.slice(5).replace(/\[role=.*\]$/, ''));
        return deep(root, (el) => norm(el.getAttribute('aria-label')) === want || norm(el.getAttribute('placeholder')) === want ||
          norm(el.getAttribute('title')) === want || (el.labels && [...el.labels].some((l) => norm(l.innerText) === want)) ||
          ((el.tagName === 'BUTTON' || el.tagName === 'A' || el.getAttribute('role') === 'button') && norm(el.innerText) === want));
      }
      if (s.startsWith('pierce/')) {
        const css = s.slice(7);
        return deep(root, (el) => el.matches(css));
      }
      return root.querySelector(s);
    } catch (e) { return null; }
  };
  for (let alt of alts) {
    if (typeof alt === 'string') alt = [alt];
    let root = document, el = null;
    for (const part of alt) {
      el = one(root, part);
      if (!el) break;
      root = el.shadowRoot || el;
    }
    if (el) return el;
  }
  return null;
}`

func stepExpr(s *FlowStep) (string, error) {
	sel, err := json.Marshal(s.Selectors)
	if err != nil {
		return "", err
	}
	val, _ := json.Marshal(s.Value)
	find := "(" + findJS + ")(" + string(sel) + ")"
	switch s.Type {
	case "waitForElement":
		return "!!" + find, nil
	case "click", "doubleClick":
		return `(() => { const el = ` + find + `; if (!el) return false;
  try { el.scrollIntoView({block: 'center'}); } catch (e) {}
  if (el.focus) el.focus(); el.click(); return true; })()`, nil
	case "change":
		return `(() => { const el = ` + find + `; if (!el) return false;
  const v = ` + string(val) + `;
  if (el.focus) el.focus();
  if (el.tagName === 'SELECT') { el.value = v; }
  else if (el.type === 'checkbox' || el.type === 'radio') { if (String(el.checked) !== v) el.click(); return true; }
  else {
    const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    const set = Object.getOwnPropertyDescriptor(proto, 'value');
    if (set && set.set && (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA')) set.set.call(el, v); else el.value = v;
  }
  el.dispatchEvent(new Event('input', {bubbles: true}));
  el.dispatchEvent(new Event('change', {bubbles: true}));
  return true; })()`, nil
	}
	return "", nil
}

var keyCodes = map[string]int{"Enter": 13, "Tab": 9, "Escape": 27, "Backspace": 8, " ": 32,
	"ArrowDown": 40, "ArrowUp": 38, "ArrowLeft": 37, "ArrowRight": 39}

// RunFlow replays a recording in a new tab of the browser's context. Tabs
// opened afterwards share that context, so they are signed in as well.
func (b *Browser) RunFlow(ctx context.Context, f *Flow) (*FlowResult, error) {
	if !b.Alive() {
		return nil, errClosed
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	t, done, err := b.openTab(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	res := &FlowResult{}
	settle := func() error {
		_, err := t.wait(ctx, 5*time.Second, 300*time.Millisecond, false, nil)
		return err
	}
	for i := range f.Steps {
		s := &f.Steps[i]
		switch s.Type {
		case "navigate":
			if s.URL == "" {
				continue
			}
			if _, err := t.wait(ctx, b.opt.PageTime, b.opt.Quiet, true, t.navigate(ctx, s.URL)); err != nil {
				return res, fmt.Errorf("flow step %d (navigate): %w", i+1, err)
			}
		case "click", "doubleClick", "change", "waitForElement":
			expr, err := stepExpr(s)
			if err != nil {
				return res, err
			}
			limit := 10 * time.Second
			if s.Timeout > 0 {
				limit = time.Duration(s.Timeout) * time.Millisecond
			}
			until := time.Now().Add(limit)
			for {
				var ok bool
				if err := t.eval(ctx, expr, &ok); err == nil && ok {
					break
				}
				if time.Now().After(until) || ctx.Err() != nil {
					return res, fmt.Errorf("flow step %d (%s): element not found: %s", i+1, s.Type, firstSelector(s))
				}
				if _, err := t.wait(ctx, 200*time.Millisecond, time.Hour, false, nil); err != nil {
					return res, err
				}
			}
			if err := settle(); err != nil {
				return res, err
			}
		case "keyDown", "keyUp":
			p := map[string]any{"type": "keyDown", "key": s.Key}
			if s.Type == "keyUp" {
				p["type"] = "keyUp"
			}
			if code, ok := keyCodes[s.Key]; ok {
				p["windowsVirtualKeyCode"] = code
				p["code"] = s.Key
				if s.Key == "Enter" && s.Type == "keyDown" {
					p["text"] = "\r"
				}
			} else if len([]rune(s.Key)) == 1 && s.Type == "keyDown" {
				p["text"] = s.Key
			}
			if err := t.b.c.call(ctx, t.sid, "Input.dispatchKeyEvent", p, nil); err != nil {
				return res, fmt.Errorf("flow step %d (%s): %w", i+1, s.Type, err)
			}
			if s.Key == "Enter" && s.Type == "keyUp" {
				if err := settle(); err != nil {
					return res, err
				}
			}
		default:
			continue // setViewport, scroll, hover ...: not needed to sign in
		}
		res.Steps++
	}
	if err := settle(); err != nil {
		return res, err
	}
	var cr struct {
		Cookies []Cookie `json:"cookies"`
	}
	if err := b.c.call(ctx, "", "Storage.getCookies", map[string]any{"browserContextId": b.ctxID}, &cr); err != nil {
		return res, fmt.Errorf("flow: reading cookies: %w", err)
	}
	res.Cookies, res.Authorization, res.FinalURL = cr.Cookies, t.auth, t.page.FinalURL
	var st struct{ Key, Value string }
	if t.eval(ctx, storageTokenJS, &st) == nil {
		res.StorageKey, res.StorageToken = st.Key, st.Value
	}
	return res, nil
}

func firstSelector(s *FlowStep) string {
	if len(s.Selectors) == 0 {
		return "(no selector)"
	}
	return string(s.Selectors[0])
}

// storageTokenJS looks for a bearer token in web storage: a JWT under any
// key, or a value under a key whose name says it is a token.
const storageTokenJS = `(() => {
  const jwt = /^[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*$/;
  const named = /^(access[_-]?token|id[_-]?token|auth[_-]?token|token|jwt|bearer)$/i;
  let best = {Key: '', Value: ''};
  const consider = (k, v, depth) => {
    if (typeof v !== 'string' || v.length < 8 || v.length > 8192) return;
    v = v.replace(/^"|"$/g, '').replace(/^Bearer\s+/i, '');
    if (jwt.test(v) && !jwt.test(best.Value)) { best = {Key: k, Value: v}; return; }
    if (named.test(k.split('.').pop()) && !/\s/.test(v) && v[0] !== '{' && !best.Value) { best = {Key: k, Value: v}; return; }
    if (depth < 2 && (v[0] === '{')) {
      try { const o = JSON.parse(v); for (const kk in o) consider(k + '.' + kk, typeof o[kk] === 'string' ? o[kk] : JSON.stringify(o[kk] || ''), depth + 1); } catch (e) {}
    }
  };
  for (const s of [localStorage, sessionStorage]) {
    try { for (let i = 0; i < s.length; i++) { const k = s.key(i); consider(k, s.getItem(k), 0); } } catch (e) {}
  }
  return best;
})()`
