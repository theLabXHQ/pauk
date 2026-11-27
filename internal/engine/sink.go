package engine

import (
	"hash/maphash"
	"strings"

	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/sched"
)

// Sections that redirect every page to one place. www.weber.com lists in
// its sitemap the pages of its Chinese shop (/CN/zh/…), each of which
// redirects to https://weibei.tmall.com/: 98 of 400 requests of a budgeted
// crawl went to them. Once sinkSample URLs under one section (the first two
// segments of the path) have redirected to the same URL, and none of the
// section has answered otherwise, the rest of the section is listed and not
// requested. A redirect that keeps the path (http to https, a final slash)
// goes to a different URL for each page and never makes a sink.

const sinkSample = 5

type sinkState struct {
	target string // the one URL the section's pages redirected to
	n      uint16 // how many did
	broken bool   // one answered otherwise, or redirected elsewhere
}

// sinkKey is a hash of the host and section of j (the map holds every
// section that answered, so no string is kept), and false when the rule does
// not apply.
func sinkKey(j *job) (uint64, bool) {
	if j.body != nil || j.head || j.probe != nil || j.cal != nil || j.cand.Source == "known" || j.unslash != "" {
		return 0, false
	}
	p := strings.Trim(j.u.Path, "/")
	segs := strings.SplitN(p, "/", 3)
	if len(segs) < 2 {
		return 0, false // a page at the top level is not a section
	}
	var h maphash.Hash
	h.SetSeed(ruleSeed)
	h.WriteString(j.u.Scheme)
	h.WriteString(j.u.Host)
	h.WriteByte('|')
	h.WriteString(segs[0])
	h.WriteByte('/')
	h.WriteString(segs[1])
	return h.Sum64(), true
}

// sinkSkip lists j without a request when its section redirects every page
// to one place.
func (e *Engine) sinkSkip(j *job) (sched.Outcome, bool) {
	k, ok := sinkKey(j)
	if !ok {
		return sched.Outcome{}, false
	}
	e.mu.Lock()
	s := e.sinks[k]
	e.mu.Unlock()
	if s.broken || s.n < sinkSample {
		return sched.Outcome{}, false
	}
	r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
	r.Disposition, r.Reason, r.RedirectTo = output.TemplateDup, "section-redirects", s.target
	e.memberDone(j, r, 0)
	return sched.Outcome{Result: sched.OK, NoRequest: true}, true
}

// sinkSeen learns from one answer.
func (e *Engine) sinkSeen(j *job, status int, redirectTo string) {
	k, ok := sinkKey(j)
	if !ok || status >= 400 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s, known := e.sinks[k]
	if s.broken || !known && len(e.sinks) >= 100000 {
		return
	}
	switch {
	case status >= 300 && redirectTo != "":
		if s.target == "" {
			s.target = redirectTo
		}
		if redirectTo == s.target {
			s.n = min(s.n+1, 60000)
		} else {
			s.broken = true
		}
	default:
		s.broken = true
	}
	e.sinks[k] = s
}

// ruleSeed seeds the hashes that key the learned rules' maps.
var ruleSeed = maphash.MakeSeed()
