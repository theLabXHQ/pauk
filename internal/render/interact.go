package render

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// helperJS installs window.__pauk, the page-side half of interaction.
//
// collect() returns the controls that have not been returned before: things
// a user would click that are not plain links (those are read from the DOM).
// links() returns anchor targets not returned before, fragments included, so
// that hash routes survive.
const helperJS = `(() => {
  if (window.__pauk) return true;
  const seen = new WeakSet(), els = [], links = new Set();
  const hov = new WeakSet(), hovEls = [], typed = new WeakSet(), typEls = [];
  const fired = new Set(), spEls = [];
  let muts = 0;
  try { new MutationObserver((rs) => { muts += rs.length; }).observe(document, { subtree: true, childList: true, attributes: true, characterData: true }); } catch (e) {}
  const accept = /^\s*(accept|allow|agree|i agree|ok|okay|got it|consent)(\s+(all|cookies|all cookies|and continue))?\s*[.!]?\s*$/i;
  const reject = /^\s*(reject|decline|deny|refuse|necessary only|only necessary)\b/i;
  const danger = /\b(delete|remove|log\s?-?out|sign\s?-?out|logoff|log\s?off|unsubscribe|destroy|deactivate|pay|purchase|buy|checkout|place\s+order|erase|wipe|revoke|terminate|uninstall)\b/i;
  const sel = 'button,[role=button],[role=tab],[role=menuitem],[role=option],[role=switch],summary,' +
    'a:not([href]),a[href^="#"],a[href^="javascript:"],[onclick],[routerlink],[ng-click],[data-toggle],' +
    '[data-bs-toggle],[aria-haspopup],[aria-expanded],input[type=button],input[type=submit]';
  const each = (root, fn, n) => {
    for (const el of root.querySelectorAll('*')) {
      if (n.v++ > 6000) return;
      fn(el);
      const sr = el.shadowRoot || (window.__paukShadow && window.__paukShadow.get(el));
      if (sr) each(sr, fn, n);
    }
  };
  const label = (el) => ((el.innerText || el.value || '') + ' ' + (el.getAttribute('aria-label') || '') + ' ' +
    (el.title || '')).replace(/\s+/g, ' ').trim().slice(0, 80);
  const visible = (el) => el.getClientRects().length > 0 && !el.disabled && el.getAttribute('aria-disabled') !== 'true';
  const pointer = (el) => {
    try {
      if (getComputedStyle(el).cursor !== 'pointer') return false;
      const p = el.parentElement;
      return !p || getComputedStyle(p).cursor !== 'pointer';
    } catch (e) { return false; }
  };
  const setValue = (el, v) => {
    const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    const d = Object.getOwnPropertyDescriptor(proto, 'value');
    if (d && d.set) d.set.call(el, v); else el.value = v;
    el.dispatchEvent(new Event('input', { bubbles: true }));
    el.dispatchEvent(new Event('change', { bubbles: true }));
  };
  const fill = (form) => {
    const radios = new Set();
    for (const el of form.elements) {
      if (!el.name && !el.required) continue;
      if (el.disabled || el.readOnly) continue;
      const t = (el.type || '').toLowerCase();
      if (el.tagName === 'SELECT') {
        if (!el.value) { const o = [...el.options].find((x) => x.value); if (o) { el.value = o.value; el.dispatchEvent(new Event('change', { bubbles: true })); } }
        continue;
      }
      if (t === 'checkbox') { if (el.required && !el.checked) el.click(); continue; }
      if (t === 'radio') { if (!radios.has(el.name) && !form.querySelector('input[type=radio][name="' + el.name + '"]:checked')) el.click(); radios.add(el.name); continue; }
      if (t === 'hidden' || t === 'submit' || t === 'button' || t === 'image' || t === 'reset' || t === 'file') continue;
      if (el.value) continue;
      const hint = ((el.name || '') + ' ' + (el.id || '') + ' ' + (el.autocomplete || '') + ' ' + (el.placeholder || '')).toLowerCase();
      let v = 'test';
      if (t === 'email' || /e-?mail/.test(hint)) v = 'test@example.com';
      else if (t === 'number' || t === 'range') v = el.min || '1';
      else if (t === 'url' || /\burl\b|website/.test(hint)) v = 'https://example.com/';
      else if (t === 'tel' || /phone|tel\b/.test(hint)) v = '5550100';
      else if (t === 'date') v = '2024-01-15';
      else if (t === 'datetime-local') v = '2024-01-15T10:00';
      else if (t === 'month') v = '2024-01';
      else if (t === 'time') v = '10:00';
      else if (t === 'color') v = '#336699';
      else if (t === 'password') v = 'Test12345!';
      else if (/zip|postal/.test(hint)) v = '10001';
      else if (/user|login|name/.test(hint)) v = 'testuser';
      if (el.maxLength > 0 && v.length > el.maxLength) v = v.slice(0, el.maxLength);
      try { setValue(el, v); } catch (e) {}
    }
  };
  window.__pauk = {
    collect() {
      const out = [];
      each(document, (el) => {
        if (seen.has(el) || out.length >= 200) return;
        let hit = false;
        try { hit = el.matches(sel); } catch (e) {}
        // An element that script gave a pointer handler is a control too,
        // unless it is a container that handles events for its many children.
        if (!hit && window.__paukMarked && window.__paukMarked.has(el) && el.querySelectorAll('*').length <= 12) hit = true;
        if (!hit && !pointer(el)) return;
        // Anchors that lead somewhere are read as links, not clicked: plain
        // URLs, and hash routes such as "#/users", which get a load of their own.
        if (el.tagName === 'A' && el.href) {
          const h = el.getAttribute('href') || '';
          if (/^#!?\//.test(h) || !/^(#|javascript:)/i.test(h)) return;
        }
        if (!visible(el)) return;
        seen.add(el);
        const text = label(el);
        const ident = text + ' ' + (el.id || '') + ' ' + (el.getAttribute('name') || '') + ' ' + (typeof el.className === 'string' ? el.className : '');
        els.push(el);
        out.push({
          i: els.length - 1,
          sig: el.tagName + '|' + (el.id || '') + '|' + text + '|' + (el.getAttribute('routerlink') || el.getAttribute('href') || ''),
          danger: danger.test(ident),
          // A consent banner is accepted first: content and its requests
          // often wait for it. Refusing hides the banner and nothing more.
          first: accept.test(text),
          last: reject.test(text),
        });
      }, { v: 0 });
      return out;
    },
    click(i) {
      const el = els[i];
      if (!el || !el.isConnected) return false;
      try { el.scrollIntoView({ block: 'center' }); } catch (e) {}
      // A submit control: give the form's empty fields neutral values first,
      // or built-in validation stops the submission before any handler runs.
      // What the form then sends is captured; a non-GET request never leaves.
      try {
        const form = el.form || (el.closest && el.closest('form'));
        const submits = el.type === 'submit' || el.type === 'image' || (el.tagName === 'BUTTON' && el.type !== 'button' && el.type !== 'reset');
        if (form && submits) fill(form);
      } catch (e) {}
      el.click();
      return true;
    },
    // again reports whether a clicked control is still there to be clicked
    // once more (a wizard's Next, a "load more" button).
    again(i) {
      const el = els[i];
      return !!(el && el.isConnected && visible(el));
    },
    // specials returns elements that act on a double click, a right click,
    // a drag or focus, one entry per event.
    specials() {
      const out = [];
      const list = (window.__paukSpecial || []).slice();
      for (const el of document.querySelectorAll('[ondblclick],[oncontextmenu],[draggable=true]')) list.push(el);
      // A canvas that handles the pointer draws its controls: it is tried
      // on a grid of points.
      for (const el of document.querySelectorAll('canvas')) {
        if ((window.__paukMarked && window.__paukMarked.has(el)) || el.onclick || el.onpointerdown || el.onmousedown) {
          spEls.push(el);
          const sig = 'grid|CANVAS|' + (el.id || '') + '|' + el.width + 'x' + el.height;
          if (!fired.has(sig)) { fired.add(sig); out.push({ i: spEls.length - 1, sig, ev: 'grid', danger: false }); }
        }
      }
      for (const el of list) {
        if (out.length >= 30) break;
        if (!el.isConnected || !visible(el)) continue;
        const kinds = new Set((window.__paukSpecialOf && window.__paukSpecialOf.get(el)) || []);
        if (el.hasAttribute('ondblclick')) kinds.add('dblclick');
        if (el.hasAttribute('oncontextmenu')) kinds.add('contextmenu');
        if (el.getAttribute('draggable') === 'true') kinds.add('dragstart');
        for (const ev of kinds) {
          if (ev === 'drop') continue;
          if (ev === 'focusin' && !/^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName) && !el.isContentEditable && el.tabIndex < 0) continue;
          spEls.push(el);
          const sig = ev + '|' + el.tagName + '|' + (el.id || '') + '|' + label(el).slice(0, 40);
          if (fired.has(sig)) continue;
          fired.add(sig);
          out.push({ i: spEls.length - 1, sig, ev, danger: danger.test(label(el) + ' ' + (el.id || '')) });
        }
      }
      return out;
    },
    fire(i, ev) {
      const el = spEls[i];
      if (!el || !el.isConnected) return false;
      try { el.scrollIntoView({ block: 'center' }); } catch (e) {}
      const r = el.getBoundingClientRect();
      const at = { bubbles: true, cancelable: true, view: window, clientX: r.left + r.width / 2, clientY: r.top + r.height / 2 };
      try {
        if (ev === 'dblclick') {
          for (const d of [1, 2]) {
            el.dispatchEvent(new MouseEvent('mousedown', Object.assign({ detail: d }, at)));
            el.dispatchEvent(new MouseEvent('mouseup', Object.assign({ detail: d }, at)));
            el.dispatchEvent(new MouseEvent('click', Object.assign({ detail: d }, at)));
          }
          el.dispatchEvent(new MouseEvent('dblclick', Object.assign({ detail: 2 }, at)));
        } else if (ev === 'contextmenu') {
          el.dispatchEvent(new MouseEvent('contextmenu', Object.assign({ button: 2, buttons: 2 }, at)));
        } else if (ev === 'focusin') {
          el.focus();
          el.dispatchEvent(new FocusEvent('focusin', { bubbles: true }));
        } else if (ev === 'dragstart') {
          // Drag onto each element that takes a drop, with one transfer.
          const dt = new DataTransfer();
          el.dispatchEvent(new DragEvent('dragstart', Object.assign({ dataTransfer: dt }, at)));
          const zones = (window.__paukSpecial || []).filter((z) => z !== el && z.isConnected && window.__paukSpecialOf.get(z).has('drop'));
          for (const z of zones.slice(0, 3)) {
            const zr = z.getBoundingClientRect();
            const zat = Object.assign({}, at, { dataTransfer: dt, clientX: zr.left + zr.width / 2, clientY: zr.top + zr.height / 2 });
            z.dispatchEvent(new DragEvent('dragenter', zat));
            z.dispatchEvent(new DragEvent('dragover', zat));
            z.dispatchEvent(new DragEvent('drop', zat));
          }
          el.dispatchEvent(new DragEvent('dragend', Object.assign({ dataTransfer: dt }, at)));
        } else if (ev === 'grid') {
          for (const fy of [1 / 6, 1 / 2, 5 / 6]) {
            for (const fx of [1 / 8, 3 / 8, 5 / 8, 7 / 8]) {
              const p = Object.assign({}, at, { clientX: r.left + r.width * fx, clientY: r.top + r.height * fy, pointerId: 1, isPrimary: true });
              el.dispatchEvent(new PointerEvent('pointerdown', p));
              el.dispatchEvent(new MouseEvent('mousedown', p));
              el.dispatchEvent(new PointerEvent('pointerup', p));
              el.dispatchEvent(new MouseEvent('mouseup', p));
              el.dispatchEvent(new MouseEvent('click', p));
            }
          }
        } else return false;
      } catch (e) { return false; }
      return true;
    },
    muts() { return muts; },
    // keys returns, per page-wide keyboard handler, the keys its source
    // compares against, in order: shortcuts and chords such as "g" then "s".
    keys() {
      const out = [];
      for (const fn of window.__paukKeys || []) {
        let src = '';
        try { src = Function.prototype.toString.call(fn).slice(0, 4000); } catch (e) { continue; }
        const seq = [];
        // Named keys compared with the event's key or code, and any one
        // character compared with anything (a chord keeps the previous key
        // in a variable: last === "g").
        const re = /(?:key|code)\s*(?:===?|!==?)\s*["'\x60]([^"'\x60]{1,12})["'\x60]|(?:===?|!==?)\s*["'\x60]([a-zA-Z0-9?\/])["'\x60]|["'\x60]([a-zA-Z0-9?\/])["'\x60]\s*(?:===?|!==?)|case\s*["'\x60]([^"'\x60]{1,12})["'\x60]\s*:/g;
        let m;
        while ((m = re.exec(src)) && seq.length < 8) {
          const k = m[1] || m[2] || m[3] || m[4];
          if (!seq.includes(k) && !/^(Enter|Tab|Shift|Control|Alt|Meta)$/.test(k)) seq.push(k);
        }
        if (seq.length) out.push(seq);
      }
      return out.slice(0, 5);
    },
    press(k) {
      const t = document.activeElement && document.activeElement !== document.body ? document.activeElement : document.body;
      const code = k.length === 1 ? (/[a-z]/i.test(k) ? 'Key' + k.toUpperCase() : k) : k;
      const kc = k.length === 1 ? k.toUpperCase().charCodeAt(0) : 0;
      try {
        for (const type of ['keydown', 'keypress', 'keyup']) {
          t.dispatchEvent(new KeyboardEvent(type, { key: k, code, keyCode: kc, which: kc, bubbles: true, cancelable: true }));
        }
      } catch (e) { return false; }
      return true;
    },
    height() {
      try { return Math.max(document.body.scrollHeight, document.documentElement.scrollHeight); } catch (e) { return 0; }
    },
    links() {
      const out = [];
      each(document, (el) => {
        const t = el.tagName;
        let u = '';
        if (t === 'A' || t === 'AREA') u = el.href;
        else if (t === 'IFRAME' || t === 'FRAME') u = el.src;
        if (typeof u !== 'string' || !/^https?:/i.test(u) || links.has(u) || links.size > 5000) return;
        links.add(u);
        out.push(u);
      }, { v: 0 });
      for (const u of window.__paukOpened || []) {
        if (/^https?:/i.test(u) && !links.has(u)) { links.add(u); out.push(u); }
      }
      return out;
    },
    // hovers returns where the mouse should rest to open what opens on
    // hover: menus and their like. Coordinates are in the viewport after the
    // element was scrolled into view, so one is asked for at a time.
    hovers() {
      const out = [];
      const hsel = '[aria-haspopup],[onmouseover],[onmouseenter],nav li,nav > *,.dropdown,.menu-item,[class*=dropdown],[class*=menu] > li,[class*=Menu] > li,[data-hover]';
      each(document, (el) => {
        if (out.length >= 40 || hov.has(el)) return;
        let hit = false;
        try { hit = el.matches(hsel); } catch (e) {}
        if (!hit && !(window.__paukHover && window.__paukHover.has(el))) return;
        if (!visible(el)) return;
        hov.add(el);
        hovEls.push(el);
        out.push({ i: hovEls.length - 1, sig: el.tagName + '|' + (el.id || '') + '|' + label(el).slice(0, 40) });
      }, { v: 0 });
      return out;
    },
    hoverAt(i) {
      const el = hovEls[i];
      if (!el || !el.isConnected) return null;
      try { el.scrollIntoView({ block: 'center' }); } catch (e) {}
      const r = el.getBoundingClientRect();
      if (r.width < 1 || r.height < 1) return null;
      return { x: r.left + Math.min(r.width / 2, 40), y: r.top + r.height / 2 };
    },
    // inputs returns the text fields worth typing into: search boxes and
    // other free text outside sign-in forms. Typing fires the handlers that
    // fetch suggestions and results.
    inputs() {
      const out = [];
      each(document, (el) => {
        if (out.length >= 8 || typed.has(el) || el.tagName !== 'INPUT') return;
        const t = (el.type || 'text').toLowerCase();
        if (t !== 'text' && t !== 'search' && t !== '') return;
        if (!visible(el) || el.readOnly) return;
        const form = el.form;
        if (form && form.querySelector('input[type=password]')) return;
        typed.add(el);
        typEls.push(el);
        const ident = (el.name || '') + ' ' + (el.id || '') + ' ' + (el.placeholder || '') + ' ' + (el.getAttribute('aria-label') || '');
        out.push({ i: typEls.length - 1, sig: 'INPUT|' + ident.trim().slice(0, 60), danger: danger.test(ident) });
      }, { v: 0 });
      return out;
    },
    type(i) {
      const el = typEls[i];
      if (!el || !el.isConnected) return false;
      try { el.scrollIntoView({ block: 'center' }); el.focus(); } catch (e) {}
      const key = (type, k, code) => el.dispatchEvent(new KeyboardEvent(type, { key: k, code: k, keyCode: code, which: code, bubbles: true, cancelable: true }));
      try {
        key('keydown', 't', 84);
        setValue(el, 'test');
        key('keyup', 't', 84);
      } catch (e) { return false; }
      return true;
    },
    enter(i) {
      const el = typEls[i];
      if (!el || !el.isConnected) return false;
      const key = (type) => el.dispatchEvent(new KeyboardEvent(type, { key: 'Enter', code: 'Enter', keyCode: 13, which: 13, bubbles: true, cancelable: true }));
      try {
        const go = key('keydown');
        key('keypress');
        key('keyup');
        // A browser submits the form on Enter; a synthetic key does not.
        const form = el.form;
        if (go && form && (form.method || 'get').toLowerCase() === 'get') { fill(form); form.requestSubmit ? form.requestSubmit() : form.submit(); }
      } catch (e) { return false; }
      return true;
    },
    // step scrolls one screen down and reports whether there was more page
    // below; what loads on entering the view is reached step by step.
    step() {
      try {
        const el = document.scrollingElement || document.documentElement;
        const before = el.scrollTop;
        window.scrollBy(0, Math.max(200, window.innerHeight * 0.9));
        return el.scrollTop > before;
      } catch (e) { return false; }
    },
    observed() { return (window.__paukObserved || []).length; },
    reveal(i) {
      const rec = (window.__paukObserved || [])[i];
      if (!rec || !rec.t.isConnected) return false;
      try { rec.t.scrollIntoView({ block: 'center' }); } catch (e) { return false; }
      return true;
    },
    // force delivers the entry the observer would have received, when the
    // element is in view and the browser has not produced a frame to tell
    // it so (a page in a window that is not painted).
    force(i) {
      const rec = (window.__paukObserved || [])[i];
      if (!rec || !rec.t.isConnected || rec.seen.has(rec.t)) return false;
      const r = rec.t.getBoundingClientRect();
      try {
        rec.cb([{ target: rec.t, isIntersecting: true, intersectionRatio: 1, boundingClientRect: r, intersectionRect: r, rootBounds: null, time: performance.now() }], rec.o);
      } catch (e) {}
      return true;
    },
    bottom() {
      try { window.scrollTo(0, Math.max(document.body.scrollHeight, document.documentElement.scrollHeight)); } catch (e) {}
      return true;
    },
  };
  return true;
})()`

// Per page: how many elements the mouse rests on, and how many text fields
// are typed into.
const (
	maxScrollSteps = 15
	maxObserved    = 30
	maxHovers      = 12
	maxTyped       = 3
	maxSpecial     = 10 // double clicks, right clicks, drags, focus
	maxGrow        = 4  // more scrolls to the bottom while the page grows
	maxAgain       = 3  // clicks of one control that keeps producing something
	maxMobile      = 8  // clicks in the narrow-screen pass
	maxKeys        = 24 // key presses for shortcuts
)

type control struct {
	I      int    `json:"i"`
	Sig    string `json:"sig"`
	Danger bool   `json:"danger"`
	First  bool   `json:"first"`
	Last   bool   `json:"last"`
	Ev     string `json:"ev"`
}

// order puts consent ("Accept all") first and refusals last.
func order(cs []control) []control {
	out := make([]control, 0, len(cs))
	for _, c := range cs {
		if c.First {
			out = append(out, c)
		}
	}
	for _, c := range cs {
		if !c.First && !c.Last {
			out = append(out, c)
		}
	}
	for _, c := range cs {
		if c.Last && !c.First {
			out = append(out, c)
		}
	}
	return out
}

// interact scrolls the loaded page and clicks its controls, one at a time,
// under a click budget and a time budget. Requests each click causes are
// recorded by the tab like any other; navigations away are noted and not
// followed, so the page stays in place.
func (t *tab) interact(ctx context.Context, host string) {
	opt := &t.b.opt
	end := time.Now().Add(opt.InteractTime)
	t.pinned = true
	settle := func(max time.Duration) bool {
		if left := time.Until(end); left < max {
			max = left
		}
		if max <= 0 {
			return false
		}
		_, err := t.wait(ctx, max, 200*time.Millisecond, false, nil)
		return err == nil
	}
	links := func() { t.collectLinks(ctx) }
	collect := func() []control {
		var cs []control
		t.eval(ctx, "window.__pauk ? window.__pauk.collect() : []", &cs)
		return cs
	}
	// Down a screen at a time, so that every part of the page enters the
	// view (lazy images, infinite lists, observers); then to the bottom
	// once more for content that grew the page.
	for i := 0; i < maxScrollSteps; i++ {
		var more bool
		if t.eval(ctx, "window.__pauk.step()", &more) != nil || !more || !settle(350*time.Millisecond) {
			break
		}
	}
	if t.eval(ctx, "window.__pauk.bottom()", nil) == nil {
		settle(time.Second)
	}
	// An infinite list loads its next page each time the bottom is reached.
	var h0 float64
	t.eval(ctx, "window.__pauk.height()", &h0)
	for i := 0; i < maxGrow && time.Now().Before(end); i++ {
		var h float64
		if t.eval(ctx, "window.__pauk.bottom()", nil) != nil || !settle(time.Second) || t.eval(ctx, "window.__pauk.height()", &h) != nil || h <= h0 {
			break
		}
		h0 = h
	}
	// Then every element an intersection observer watches, one by one.
	var nobs int
	t.eval(ctx, "window.__pauk.observed()", &nobs)
	for i := 0; i < nobs && i < maxObserved && time.Now().Before(end); i++ {
		var ok bool
		if t.eval(ctx, "window.__pauk.reveal("+strconv.Itoa(i)+")", &ok) != nil || !ok {
			continue
		}
		if !settle(300 * time.Millisecond) {
			break
		}
		if t.eval(ctx, "window.__pauk.force("+strconv.Itoa(i)+")", &ok) == nil && ok {
			settle(400 * time.Millisecond)
		}
	}
	links()
	queue := order(collect())
	clicked := map[string]bool{}
	// A consent banner first: what it holds back appears for everything
	// that follows.
	for len(queue) > 0 && queue[0].First && !queue[0].Danger && t.page.Clicks < opt.MaxClicks {
		c := queue[0]
		queue = queue[1:]
		clicked[c.Sig] = true
		var ok bool
		if t.eval(ctx, "window.__pauk ? window.__pauk.click("+strconv.Itoa(c.I)+") : false", &ok) != nil || !ok {
			continue
		}
		t.page.Clicks++
		if !settle(1500 * time.Millisecond) {
			return
		}
		links()
		queue = order(append(collect(), queue...))
	}
	// Rest the mouse on what opens on hover. A real pointer move is used, so
	// that menus driven by CSS :hover open as well as scripted ones; the
	// links and controls that appear are taken at once, before they close.
	var hovers []control
	t.eval(ctx, "window.__pauk ? window.__pauk.hovers() : []", &hovers)
	for _, h := range hovers {
		if t.page.Hovers >= maxHovers || !time.Now().Before(end) || ctx.Err() != nil {
			break
		}
		if clicked["h|"+h.Sig] {
			continue
		}
		clicked["h|"+h.Sig] = true
		if opt.MayClick != nil && !opt.MayClick(host, "hover|"+h.Sig) {
			continue
		}
		var at *struct{ X, Y float64 }
		if t.eval(ctx, "window.__pauk ? window.__pauk.hoverAt("+strconv.Itoa(h.I)+") : null", &at) != nil || at == nil {
			continue
		}
		mctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := t.b.c.call(mctx, t.sid, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": at.X, "y": at.Y}, nil)
		cancel()
		if err != nil {
			break
		}
		t.page.Hovers++
		if !settle(400 * time.Millisecond) {
			break
		}
		links()
		if fresh := collect(); len(fresh) > 0 {
			queue = append(fresh, queue...)
		}
	}
	// Type into free-text fields: search boxes fetch as one types, and many
	// act on Enter.
	var inputs []control
	t.eval(ctx, "window.__pauk ? window.__pauk.inputs() : []", &inputs)
	for _, in := range inputs {
		if t.page.Typed >= maxTyped || !time.Now().Before(end) || ctx.Err() != nil {
			break
		}
		if in.Danger || (opt.MayClick != nil && !opt.MayClick(host, "type|"+in.Sig)) {
			continue
		}
		var ok bool
		if t.eval(ctx, "window.__pauk ? window.__pauk.type("+strconv.Itoa(in.I)+") : false", &ok) != nil || !ok {
			continue
		}
		t.page.Typed++
		if !settle(800 * time.Millisecond) {
			break
		}
		links()
		routes := len(t.page.Routes)
		if t.eval(ctx, "window.__pauk ? window.__pauk.enter("+strconv.Itoa(in.I)+") : false", &ok) != nil || !settle(1200*time.Millisecond) {
			break
		}
		links()
		if n := len(t.page.Routes); n > routes {
			if t.eval(ctx, "history.back(), true", nil) != nil || !settle(1200*time.Millisecond) {
				break
			}
			if len(t.page.Routes) > n {
				t.page.Routes = t.page.Routes[:n]
			}
		}
		if fresh := collect(); len(fresh) > 0 {
			queue = append(fresh, queue...)
		}
	}
	// Elements that act on a double click, a right click, a drag or focus.
	fireSpecials := func() {
		var sp []control
		t.eval(ctx, "window.__pauk ? window.__pauk.specials() : []", &sp)
		for n, s := range sp {
			if n >= maxSpecial || !time.Now().Before(end) || ctx.Err() != nil {
				break
			}
			if s.Danger || (opt.MayClick != nil && !opt.MayClick(host, s.Sig)) {
				continue
			}
			var ok bool
			if t.eval(ctx, "window.__pauk ? window.__pauk.fire("+strconv.Itoa(s.I)+","+strconv.Quote(s.Ev)+") : false", &ok) != nil || !ok {
				continue
			}
			t.page.Clicks++
			if !settle(800 * time.Millisecond) {
				return
			}
			links()
			if fresh := collect(); len(fresh) > 0 {
				queue = append(order(fresh), queue...)
			}
		}
	}
	fireSpecials()
	// Keyboard shortcuts the page listens for: each handler's keys pressed
	// in order (a chord), then one by one.
	var seqs [][]string
	t.eval(ctx, "window.__pauk ? window.__pauk.keys() : []", &seqs)
	pressed := 0
	press := func(k string) bool {
		if pressed >= maxKeys || !time.Now().Before(end) {
			return false
		}
		pressed++
		var ok bool
		return t.eval(ctx, "window.__pauk ? window.__pauk.press("+strconv.Quote(k)+") : false", &ok) == nil && ok
	}
	for _, seq := range seqs {
		if opt.MayClick != nil && !opt.MayClick(host, "keys|"+strings.Join(seq, "")) {
			continue
		}
		for _, k := range seq {
			press(k)
			select { // a chord is typed at a person's pace
			case <-ctx.Done():
			case <-time.After(150 * time.Millisecond):
			}
		}
		if !settle(600 * time.Millisecond) {
			break
		}
		if len(seq) > 1 {
			// The order in the source need not be the order of the chord.
			for i := len(seq) - 1; i >= 0; i-- {
				press(seq[i])
				select {
				case <-ctx.Done():
				case <-time.After(150 * time.Millisecond):
				}
			}
			if !settle(600 * time.Millisecond) {
				break
			}
			for _, k := range seq {
				if !press(k) || !settle(400*time.Millisecond) {
					break
				}
			}
		}
		links()
		if fresh := collect(); len(fresh) > 0 {
			queue = append(order(fresh), queue...)
		}
	}
	times := map[string]int{}
	runQueue := func(budget int) {
		for len(queue) > 0 && t.page.Clicks < budget && time.Now().Before(end) && ctx.Err() == nil {
			c := queue[0]
			queue = queue[1:]
			if c.Danger {
				t.page.Skipped++
				continue
			}
			// A view that was redrawn holds new elements for the same
			// controls; one control that keeps producing something is
			// clicked again, a few times.
			if clicked[c.Sig] && times[c.Sig] == 0 {
				continue
			}
			if !clicked[c.Sig] && opt.MayClick != nil && !opt.MayClick(host, c.Sig) {
				clicked[c.Sig] = true
				continue
			}
			clicked[c.Sig] = true
			times[c.Sig]++
			routes, reqs, nlinks := len(t.page.Routes), len(t.page.Requests), len(t.page.Links)
			var m0, m1 int
			t.eval(ctx, "window.__pauk ? window.__pauk.muts() : 0", &m0)
			var ok bool
			if t.eval(ctx, "window.__pauk ? window.__pauk.click("+strconv.Itoa(c.I)+") : false", &ok) != nil || !ok {
				continue
			}
			t.page.Clicks++
			if !settle(1500 * time.Millisecond) {
				return
			}
			links()
			fresh := collect()
			t.eval(ctx, "window.__pauk ? window.__pauk.muts() : 0", &m1)
			produced := len(t.page.Requests) > reqs || len(t.page.Links) > nlinks || len(fresh) > 0 || m1 > m0
			if len(t.page.Routes) > routes {
				// The click moved the application to another route, which
				// will be loaded by itself. Return, so that the rest of this
				// view's controls are still there to be tried.
				n := len(t.page.Routes)
				if t.eval(ctx, "history.back(), true", nil) != nil || !settle(1500*time.Millisecond) {
					return
				}
				if len(t.page.Routes) > n {
					t.page.Routes = t.page.Routes[:n] // the way back is not a finding
				}
				produced = false
			}
			var again bool
			if produced && times[c.Sig] < maxAgain && t.eval(ctx, "window.__pauk ? window.__pauk.again("+strconv.Itoa(c.I)+") : false", &again) == nil && again {
				queue = append(queue, c)
			} else {
				times[c.Sig] = 0
			}
			// What a click reveals (a menu, a dialog) comes first: it may be
			// gone again after the next click elsewhere.
			if len(fresh) > 0 {
				queue = append(order(fresh), queue...)
			}
		}
	}
	runQueue(opt.MaxClicks)
	// Then the page at a phone's width: a menu behind a button that only
	// narrow screens have. A narrow window rather than a mobile device, so
	// that pages without a viewport tag are laid out narrow too; layout
	// changes without a reload.
	if time.Until(end) > 2*time.Second && ctx.Err() == nil {
		mctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := t.b.c.call(mctx, t.sid, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": false}, nil)
		cancel()
		if err == nil {
			if settle(600 * time.Millisecond) {
				links()
				queue = order(collect())
				runQueue(t.page.Clicks + maxMobile)
				fireSpecials()
			}
			mctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			t.b.c.call(mctx, t.sid, "Emulation.clearDeviceMetricsOverride", nil, nil)
			cancel()
		}
	}
}

// collectLinks appends the anchor targets that are in the DOM now and were
// not there at the previous call.
func (t *tab) collectLinks(ctx context.Context) {
	var ls []string
	if t.eval(ctx, "window.__pauk ? window.__pauk.links() : []", &ls) == nil {
		t.page.Links = append(t.page.Links, ls...)
	}
}
