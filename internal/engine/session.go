package engine

import (
	"regexp"
	"sync"

	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// sessionHealth watches for the end of the signed-in session: a run of
// answers that are 401 or redirects to a sign-in page, after the session had
// worked. A crawl that goes on without noticing reports the anonymous view
// of the site as if it were the signed-in one.
type sessionHealth struct {
	mu       sync.Mutex
	ring     [24]bool // recent answers: true = looks signed out
	n, i     int
	bad      int
	good     int // answers that looked signed in, ever
	relogins int
	warned   bool
	busy     bool
	lost     []savedJob // answered without a session since it began to fail
}

var signInRe = regexp.MustCompile(`(?i)(log|sign)[-_]?(in|on)\b|/sso\b|/auth(enticate)?(/|$|\?)|/session/new|/account/login`)

const maxRelogins = 2

// sessionNote records one answer of a target host to a request that carried
// the session.
func (e *Engine) sessionNote(j *job, status int, location string) {
	u := j.u
	if j.renewed || signInRe.MatchString(u.Path) {
		// The sign-in page itself says nothing; neither does a URL that was
		// already asked again after a renewal.
		return
	}
	out := status == 401
	if status >= 300 && status < 400 && location != "" {
		if lu, err := u.Parse(location); err == nil && signInRe.MatchString(lu.Path) {
			out = true
		}
	}
	h := &e.sess
	h.mu.Lock()
	if h.n == len(h.ring) {
		if h.ring[h.i] {
			h.bad--
		}
	} else {
		h.n++
	}
	h.ring[h.i] = out
	h.i = (h.i + 1) % len(h.ring)
	if out {
		h.bad++
		if len(h.lost) < maxLostJobs && j.body == nil && !j.route {
			h.lost = append(h.lost, saveJob(j))
		}
	} else if status >= 200 && status < 300 {
		h.good++
		if h.bad*5 < h.n && !h.busy {
			h.lost = h.lost[:0] // refusals here and there are the site's own
		}
	}
	// Signed out: the session worked before, and now nearly every answer
	// refuses. A site with a few protected corners does not look like this.
	lost := h.good >= 5 && h.n == len(h.ring) && h.bad*5 >= h.n*4 && !h.busy
	var again bool
	if lost {
		if e.cfg.AuthFlow != nil && e.rend != nil && h.relogins < maxRelogins {
			h.relogins++
			h.busy, again = true, true
		} else if !h.warned {
			h.warned = true
			e.cfg.Logf("the session seems to have ended: %d of the last %d answers were 401 or redirects to a sign-in page; what follows is the signed-out view", h.bad, h.n)
		}
	}
	h.mu.Unlock()
	if again {
		// Nothing more is sent with the dead session, and the crawl does
		// not end, until the new one is there.
		e.sch.Hold()
		e.sch.Pause()
		go e.relogin()
	}
}

// maxLostJobs bounds how many URLs answered without a session are kept to
// be asked again.
const maxLostJobs = 20000

// relogin replays the sign-in flow in the running browser, gives the new
// session to the HTTP engine and asks again for what was answered without
// one.
func (e *Engine) relogin() {
	h := &e.sess
	ok := false
	defer func() {
		h.mu.Lock()
		lost := h.lost
		h.lost = nil
		h.busy = false
		h.n, h.i, h.bad = 0, 0, 0
		h.ring = [24]bool{}
		h.mu.Unlock()
		if ok {
			n := 0
			for i := range lost {
				sj := &lost[i]
				nj, err := sj.job()
				if err != nil {
					continue
				}
				// Not a new URL: no dedup key, no journal entry, and its
				// answer is not counted against the session again.
				nj.key, nj.jseq, nj.renewed, nj.tries = 0, 0, true, 0
				nj.tmpl, nj.group, nj.ptmpl, nj.class, nj.class2, nj.class3 = "", "", "", "", "", ""
				if e.sch.Push(&sched.Item{Host: urlx.HostKey(nj.u), Prio: nj.depth * 3, V: nj}) {
					n++
				}
			}
			e.cfg.Logf("signed in again; %d URLs answered without a session are requested again", n)
		}
		e.sch.Resume()
		e.sch.Release()
	}()
	rd := e.rend
	rd.mu.Lock()
	br := rd.br
	rd.mu.Unlock()
	if br == nil || e.ctx.Err() != nil {
		return
	}
	e.cfg.Logf("the session seems to have ended; signing in again")
	rd.resign.Store(true)
	if err := e.signIn(e.ctx, br); err != nil {
		e.cfg.Logf("signing in again failed: %v", err)
		return
	}
	ok = true
	e.relogins.Add(1)
}
