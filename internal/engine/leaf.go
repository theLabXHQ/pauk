package engine

import (
	"strings"
	"sync/atomic"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Files of the same name under every page. developer.mozilla.org links a
// contributors.txt from each of its pages: 14,746 of the 32,638 requests of
// a crawl to the end went to them, and none named a URL not already known.
// A file name (with an extension that is not a page's) that has been
// fetched in leafSample directories without naming one new URL is not asked
// for again on that host; the rest are listed, as written by the site, but
// not requested. One such file that names something new keeps the name
// fetched for the rest of the crawl.

const leafSample = 20

type leafState struct {
	n    uint16 // fetched, none of them naming a new URL
	good bool   // one named a new URL
}

// leafKey is the host and file name the rule counts by, or "" when the URL
// is not such a file: no extension, or a page's (an .html under every
// directory is a page of each).
func leafKey(j *job) string {
	if j.body != nil || j.head || j.probe != nil || j.cal != nil || j.u.RawQuery != "" {
		return ""
	}
	if j.cand.Kind != discover.KindLink && j.cand.Kind != discover.KindResource {
		return ""
	}
	ext := urlx.Ext(j.u)
	if ext == "" || pageExt[ext] && ext != "txt" && ext != "xml" && ext != "json" || assetExt[ext] {
		return ""
	}
	p := j.u.Path
	return urlx.HostKey(j.u) + "|" + strings.ToLower(p[strings.LastIndexByte(p, '/')+1:])
}

// leafLow reports whether j is such a file whose name has been found to
// name nothing new; if so it lists j and reports the job done.
func (e *Engine) leafLow(j *job) (sched.Outcome, bool) {
	k := leafKey(j)
	if k == "" {
		return sched.Outcome{}, false
	}
	e.mu.Lock()
	s := e.leaves[k]
	e.mu.Unlock()
	if s.good || s.n < leafSample {
		return sched.Outcome{}, false
	}
	r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
	r.Disposition, r.Reason = output.TemplateSampled, "same-file-everywhere"
	e.memberDone(j, r, 0)
	return sched.Outcome{Result: sched.OK, NoRequest: true}, true
}

// leafSeen counts one fetch of such a file: whether reading it named a URL
// not met before.
func (e *Engine) leafSeen(j *job, status int) {
	if status < 200 || status >= 300 {
		return
	}
	k := leafKey(j)
	if k == "" {
		return
	}
	fresh := atomic.LoadInt32(&j.fresh) > 0
	e.mu.Lock()
	defer e.mu.Unlock()
	s, known := e.leaves[k]
	if !known && len(e.leaves) >= 100000 {
		return
	}
	if fresh {
		s.good = true
	} else if s.n < 60000 {
		s.n++
	}
	e.leaves[k] = s
}
