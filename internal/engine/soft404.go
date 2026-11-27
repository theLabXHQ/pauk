package engine

import (
	"bytes"
	"hash/fnv"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/simhash"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Soft-404 detection.
//
// Some servers answer 200 for paths that do not exist. The first time an
// HTML page is fetched from a directory, PAUK requests one or two random
// names in that directory. If the server answers 200, the structure of that
// answer is remembered, and pages with the same structure are marked soft404.
// Records for a directory are held back until its probes return, so the
// verdict applies to the first pages too.

const maxProbedDirsPerHost = 30

type waiting struct {
	r   *output.Record
	sig uint64
	ans uint64 // hash of the body
}

// isSoft reports whether a parked page is the host's not-found page by
// anything learned so far. The caller holds e.mu.
func (e *Engine) isSoft(ds *dirState, w waiting) bool {
	return w.r.Soft404 || ds.sigs[w.sig] || e.softSig[ds.host][w.sig] || (w.ans != 0 && e.softBody[ds.host][w.ans])
}

type dirState struct {
	host        string
	sigs        map[uint64]bool // structures this directory serves for random names
	seen        map[uint64]int  // how often each page structure occurred here
	pages       int
	probing     bool
	byHost      bool // probed because of repetition across the host, not within the directory
	probeURL    *url.URL
	open        bool // gave up parking; records are emitted as they come
	done        bool
	outstanding int
	waiting     []waiting
}

func randName() string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 14)
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return string(b)
}

// soft404 decides whether r describes a soft-404 page. It returns true when
// the record has been parked.
//
// Probing every directory would cost a request per directory, so a directory
// is probed only when it looks suspicious: three of its pages share one
// structure, the structure has turned up three times on the host, or the
// caller says the answer is suspect by itself (HTML where a script was asked
// for). The first pages of each directory are parked until that is known.
func (e *Engine) soft404(j *job, sig, ans uint64, suspect bool, r *output.Record) bool {
	host := urlx.HostKey(j.u)
	dir := j.u.Path
	if i := strings.LastIndexByte(dir, '/'); i >= 0 {
		dir = dir[:i+1]
	}
	key := host + dir
	e.mu.Lock()
	ds := e.dirs[key]
	if ds == nil {
		ds = &dirState{host: host, seen: map[uint64]int{}}
		e.dirs[key] = ds
	}
	if j.u.Path == "/" || j.cand.Source == "seed" {
		// The site root and the URLs the user named are real by definition,
		// even when a catch-all server answers every unknown path with the
		// same page. Their structure still counts as evidence about the
		// directory.
		ds.pages++
		ds.seen[sig]++
		e.mu.Unlock()
		return false
	}
	switch {
	case ds.done:
		r.Soft404 = e.isSoft(ds, waiting{r, sig, ans})
		e.mu.Unlock()
		return false
	case ds.probing:
		ds.waiting = append(ds.waiting, waiting{r, sig, ans})
		e.mu.Unlock()
		return true
	}
	if e.softSig[host][sig] { // already known host-wide
		r.Soft404 = true
		e.mu.Unlock()
		return false
	}
	ds.pages++
	ds.seen[sig]++
	// The same structure in three places is the trigger: three pages of this
	// directory, or three pages anywhere on the host. A catch-all server
	// gives every unknown path the same page, and most of those paths are
	// alone in their directory.
	hs := e.hostSig[host]
	if hs == nil {
		hs = map[uint64]int{}
		e.hostSig[host] = hs
	}
	if len(hs) < 4096 || hs[sig] > 0 {
		hs[sig]++
	}
	// The host-wide trigger is for catch-all servers. A host that has shown
	// three times that it answers a made-up name with a proper "not found"
	// is not one, and its directories are not probed on that ground again.
	hostWide := hs[sig] >= 3 && e.probes[host+"|honest"] < 3
	if ds.seen[sig] < 3 && !hostWide && !suspect {
		// Undecided: park the first few pages so that a later verdict can
		// still apply to them.
		if ds.pages <= 6 && !ds.open {
			if len(ds.waiting) == 0 {
				e.parkQ = append(e.parkQ, parkedDir{ds, time.Now()})
			}
			ds.waiting = append(ds.waiting, waiting{r, sig, ans})
			e.mu.Unlock()
			return true
		}
		// Many pages and no structure repeated three times: an ordinary
		// directory. Stop parking; a later repeat can still trigger a probe.
		ds.open = true
		release := ds.waiting
		ds.waiting = nil
		for _, w := range release {
			w.r.Soft404 = e.isSoft(ds, w)
		}
		e.mu.Unlock()
		for _, w := range release {
			e.emit(w.r)
		}
		return false
	}
	if e.probes[host] >= maxProbedDirsPerHost || e.honestHost(host) && ds.seen[sig] < 3 && !suspect {
		// Enough directories probed, or the host has shown often enough,
		// and never otherwise, that it answers names it does not have with
		// a real 404: what was learned so far decides. The trust covers
		// the host-wide trigger only. Three pages of one structure in one
		// directory, or a suspect answer, are evidence about that
		// directory, which may answer everything while the rest of the host
		// does not.
		ds.done = true
		release := ds.waiting
		ds.waiting = nil
		for _, w := range release {
			w.r.Soft404 = e.isSoft(ds, w)
		}
		e.mu.Unlock()
		for _, w := range release {
			e.emit(w.r)
		}
		return false
	}
	e.probes[host]++
	ds.probing = true
	ds.byHost = ds.seen[sig] < 3
	ds.outstanding = 1
	ds.waiting = append(ds.waiting, waiting{r, sig, ans})
	e.mu.Unlock()
	name := randName()
	if ext := urlx.Ext(j.u); ext != "" {
		name += "." + ext
	}
	pu := *j.u
	pu.Path, pu.RawPath, pu.RawQuery = dir+name, "", ""
	e.mu.Lock()
	ds.probeURL = &pu
	e.mu.Unlock()
	if !e.sch.Push(&sched.Item{Host: host, Prio: 0, V: &job{u: &pu, depth: j.depth, probe: ds}}) {
		e.probeDone(ds, nil)
	}
	return true
}

// probeDone records one probe result and releases the directory's parked
// records once every probe has returned.
func (e *Engine) probeDone(ds *dirState, resp *fetch.Response) {
	e.mu.Lock()
	if resp != nil && resp.Status == 200 && len(resp.Body) > 0 && ds.probeURL != nil {
		// Whatever else returns this very body, byte for byte, is the same
		// not-found page, wherever on the host it is.
		m := e.softBody[ds.host]
		if m == nil {
			m = map[uint64]bool{}
			e.softBody[ds.host] = m
		}
		if len(m) < 64 {
			h := fnv.New64a()
			h.Write(resp.Body)
			m[h.Sum64()] = true
		}
	}
	if resp != nil && resp.Status == 200 && len(resp.Body) > 0 {
		// A pattern is learned for the probed directory only: small pages
		// elsewhere on the host may share its structure by coincidence. Once
		// three directories show the same pattern the host is treated as a
		// catch-all and the pattern applies host-wide.
		sig := simhash.Structure(resp.Body).Exact
		if ds.sigs == nil {
			ds.sigs = map[uint64]bool{}
		}
		if !ds.sigs[sig] {
			ds.sigs[sig] = true
			key := ds.host + "|" + strconv.FormatUint(sig, 16)
			e.probes[key]++
			if e.probes[key] >= 3 {
				m := e.softSig[ds.host]
				if m == nil {
					m = map[uint64]bool{}
					e.softSig[ds.host] = m
				}
				m[sig] = true
			}
		}
	}
	if ds.byHost && resp != nil && resp.Status != 200 {
		e.probes[ds.host+"|honest"]++
	}
	e.noteNotFound(ds.host, resp, resp != nil && resp.Status == 200)
	ds.outstanding--
	var release []waiting
	if ds.outstanding <= 0 && !ds.done {
		ds.done = true
		release, ds.waiting = ds.waiting, nil
		for _, w := range release {
			w.r.Soft404 = e.isSoft(ds, w)
		}
	}
	e.mu.Unlock()
	for _, w := range release {
		e.emit(w.r)
	}
}

// flushWaiting emits records still parked when the crawl ends early.
func (e *Engine) flushWaiting() {
	e.mu.Lock()
	var release []waiting
	for _, ds := range e.dirs {
		if !ds.done {
			ds.done = true
			for _, w := range ds.waiting {
				w.r.Soft404 = e.isSoft(ds, w)
			}
			release = append(release, ds.waiting...)
			ds.waiting = nil
		}
	}
	for _, cs := range e.cal {
		for _, w := range cs.waiting {
			release = append(release, waiting{r: w.r})
		}
		cs.waiting = nil
	}
	e.mu.Unlock()
	for _, w := range release {
		e.emit(w.r)
	}
}

// shardSet is a concurrent set of 64-bit keys.
type shardSet struct {
	shards [64]struct {
		sync.Mutex
		m map[uint64]struct{}
	}
}

// Add inserts k and reports whether it was new. It is one atomic step, so two
// workers cannot both claim the same key.
func (s *shardSet) Add(k uint64) bool {
	sh := &s.shards[k&63]
	sh.Lock()
	if sh.m == nil {
		sh.m = make(map[uint64]struct{})
	}
	_, dup := sh.m[k]
	if !dup {
		sh.m[k] = struct{}{}
	}
	sh.Unlock()
	return !dup
}

func (s *shardSet) Len() int {
	n := 0
	for i := range s.shards {
		s.shards[i].Lock()
		n += len(s.shards[i].m)
		s.shards[i].Unlock()
	}
	return n
}

type strSet struct {
	sync.Mutex
	m map[string]struct{}
}

func (s *strSet) Add(k string) bool {
	s.Lock()
	if s.m == nil {
		s.m = make(map[string]struct{})
	}
	_, dup := s.m[k]
	if !dup {
		s.m[k] = struct{}{}
	}
	s.Unlock()
	return !dup
}

// Has reports whether k was added.
func (s *strSet) Has(k string) bool {
	s.Lock()
	_, ok := s.m[k]
	s.Unlock()
	return ok
}

// parkedDir is a directory that started holding records back at a time.
type parkedDir struct {
	ds    *dirState
	since time.Time
}

// maxParkTime bounds how long an undecided directory may hold records back.
// Without it, a site whose every page is its own directory ("/a/", "/b/")
// would keep all its records until the crawl ends.
const maxParkTime = 3 * time.Second

// parkJanitor releases records of directories that stayed undecided for
// longer than maxParkTime. It returns a function that stops it.
func (e *Engine) parkJanitor() func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				var release []waiting
				e.mu.Lock()
				n := 0
				for n < len(e.parkQ) && now.Sub(e.parkQ[n].since) > maxParkTime {
					ds := e.parkQ[n].ds
					n++
					if ds.probing || ds.done {
						continue // the probe's answer will release them
					}
					ds.open = true
					for _, w := range ds.waiting {
						// What was learned about the host meanwhile applies.
						w.r.Soft404 = e.isSoft(ds, w)
					}
					release = append(release, ds.waiting...)
					ds.waiting = nil
				}
				e.parkQ = e.parkQ[n:]
				e.mu.Unlock()
				for _, w := range release {
					e.emit(w.r)
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}

// Calibration of guessed URLs.
//
// A URL that was only guessed (a path-looking string in a script, a parent
// directory) proves nothing by answering 403, 302 or 500: many servers give
// that answer for every name that does not exist. The first time a guess in
// a directory gets such a status, one random name is requested there. If it
// gets the same answer, that status means "not found" in that directory, and
// guesses answered with it are marked soft404. Links the site itself states
// are never judged this way.

type calState struct {
	host    string
	status  int
	loc     string // for 3xx: where a random name was redirected to, without its query
	head    bool   // the answers were asked for with HEAD: there are no bodies to compare
	wide    string // host, status and method: the key under which the answer counts host-wide
	verdict uint8  // 0 probing, 1 the status means not-found, 2 it is a real answer
	body    uint64 // the random name's answer, with the name itself taken out
	waiting []calWaiting
}

type calWaiting struct {
	r    *output.Record
	body uint64
}

// respSig is what two answers are compared by. For a GET it is the body
// with the requested name taken out. A HEAD has no body: there it is the
// media type and the length the server announces, which a catch-all page
// shares with every other made-up name and a real file does not.
func respSig(u *url.URL, resp *fetch.Response, head bool) uint64 {
	if !head {
		return answerSig(u, resp.Body)
	}
	h := fnv.New64a()
	h.Write([]byte(resp.ContentType))
	if resp.Status == 200 {
		// The length tells a file from a catch-all page. An error answer
		// usually quotes the requested name, so its length varies with it
		// and says nothing.
		h.Write([]byte{0})
		h.Write([]byte(resp.Header.Get("Content-Length")))
	}
	return h.Sum64()
}

// answerSig hashes a response body with the requested path removed from it,
// so that "Unexpected path: /api/x" and "Unexpected path: /api/y" are equal
// while a real endpoint's own error message is not.
func answerSig(u *url.URL, body []byte) uint64 {
	if len(body) > 64<<10 {
		body = body[:64<<10]
	}
	b := body
	last := u.Path
	if i := strings.LastIndexByte(last, '/'); i >= 0 {
		last = last[i+1:]
	}
	for _, cut := range []string{u.String(), u.RequestURI(), u.EscapedPath(), u.Path} {
		if len(cut) > 2 {
			b = bytes.ReplaceAll(b, []byte(cut), nil)
		}
	}
	if len(last) > 2 {
		// The last segment alone only where it stands as a name of its
		// own: "admin" is quoted in "No such route: admin", but is also part
		// of "/home/administrator/app/server.js" in a stack trace, which the
		// made-up name's answer carries unchanged.
		b = cutWord(b, []byte(last))
	}
	h := fnv.New64a()
	h.Write(b)
	return h.Sum64()
}

const maxCalibrationsPerHost = 120

// noQuery cuts a URL at its query, so that "login?next=/a" and
// "login?next=/b" compare equal.
func noQuery(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		return u[:i]
	}
	return u
}

// locOf returns the absolute redirect target of resp, without its query.
func locOf(u *url.URL, resp *fetch.Response) string {
	l := resp.Header.Get("Location")
	if l == "" {
		return ""
	}
	if lu, err := u.Parse(l); err == nil {
		return noQuery(lu.String())
	}
	return noQuery(l)
}

// calibrate decides, or arranges to learn, whether r's status is this
// directory's way of saying "not found". It returns true when the record
// has been parked until the probe answers.
func (e *Engine) calibrate(j *job, resp *fetch.Response, r *output.Record) bool {
	host := urlx.HostKey(j.u)
	// The random name is a sibling of the guess. For a guess that is itself
	// a directory ("/api/users/"), that is a sibling directory: a name
	// inside it would be answered by whatever guards the directory.
	dir, slash := j.u.Path, ""
	if len(dir) > 1 && strings.HasSuffix(dir, "/") {
		dir, slash = dir[:len(dir)-1], "/"
	}
	if i := strings.LastIndexByte(dir, '/'); i >= 0 {
		dir = dir[:i+1]
	}
	key := host + dir + slash + "|" + strconv.Itoa(resp.Status)
	if j.head {
		key += "|head|" + urlx.Ext(j.u)
	}
	wide := host + "|" + strconv.Itoa(resp.Status)
	if j.head {
		wide += "|head"
	}
	e.mu.Lock()
	// An answer that three directories gave to made-up names is the host's
	// way of saying "not found" with this status: no further probe needed.
	// Not for redirects, whose target is compared per directory.
	if resp.Status/100 != 3 && e.calWide[wide][respSig(j.u, resp, j.head)] >= 3 {
		r.Soft404 = true
		e.mu.Unlock()
		return false
	}
	cs := e.cal[key]
	if cs != nil {
		switch cs.verdict {
		case 1:
			r.Soft404 = cs.same(r, respSig(j.u, resp, j.head))
		case 0:
			cs.waiting = append(cs.waiting, calWaiting{r, respSig(j.u, resp, j.head)})
			e.mu.Unlock()
			return true
		}
		e.mu.Unlock()
		return false
	}
	if e.probes[host+"|cal"] >= maxCalibrationsPerHost {
		e.cal[key] = &calState{status: resp.Status, verdict: 2}
		e.mu.Unlock()
		return false
	}
	e.probes[host+"|cal"]++
	cs = &calState{host: host, status: resp.Status, head: j.head, wide: wide, waiting: []calWaiting{{r, respSig(j.u, resp, j.head)}}}
	e.cal[key] = cs
	e.mu.Unlock()
	name := randName()
	if ext := urlx.Ext(j.u); ext != "" {
		name += "." + ext
	}
	pu := *j.u
	pu.Path, pu.RawPath, pu.RawQuery = dir+name+slash, "", ""
	if !e.sch.Push(&sched.Item{Host: host, Prio: 0, V: &job{u: &pu, depth: j.depth, cal: cs, head: j.head}}) {
		e.calDone(cs, nil, nil)
	}
	return true
}

// calDone records the probe's answer and releases the parked records.
func (e *Engine) calDone(cs *calState, u *url.URL, resp *fetch.Response) {
	e.mu.Lock()
	cs.verdict = 2
	e.noteNotFound(cs.host, resp, resp != nil && resp.Status == cs.status)
	if resp != nil && resp.Status == cs.status {
		// The random name got this status too. For a redirect, the place
		// it was sent to is the signature: other targets are real answers.
		cs.verdict = 1
		cs.loc = redirSig(u, locOf(u, resp))
		cs.body = respSig(u, resp, cs.head)
		if cs.wide != "" {
			m := e.calWide[cs.wide]
			if m == nil {
				m = map[uint64]int{}
				e.calWide[cs.wide] = m
			}
			m[cs.body]++
		}
	}
	release := cs.waiting
	cs.waiting = nil
	for _, w := range release {
		w.r.Soft404 = cs.verdict == 1 && cs.same(w.r, w.body)
	}
	e.mu.Unlock()
	for _, w := range release {
		e.emit(w.r)
	}
}

// same reports whether a guessed URL's answer is the directory's answer for
// names that do not exist: the same redirect target, or the same body once
// the requested name is taken out of both.
func (cs *calState) same(r *output.Record, body uint64) bool {
	if cs.status/100 == 3 {
		ru, err := url.Parse(r.URL)
		if err != nil {
			return false
		}
		return redirSig(ru, noQuery(r.RedirectTo)) == cs.loc
	}
	return body == cs.body
}

// redirSig is a redirect target with the requested path, or else its last
// segment, replaced by a mark. A server that sends every unknown name to
// "the same name with a slash" or to "/login?next=<name>" redirects each
// name somewhere else, and still says the same thing about all of them.
func redirSig(u *url.URL, loc string) string {
	if loc == "" || u == nil {
		return loc
	}
	if p := u.Path; len(p) > 1 && strings.Contains(loc, p) {
		i := strings.LastIndex(loc, p)
		return loc[:i] + "\x00" + loc[i+len(p):]
	}
	leaf := strings.TrimSuffix(u.Path, "/")
	if i := strings.LastIndexByte(leaf, '/'); i >= 0 {
		leaf = leaf[i+1:]
	}
	if len(leaf) >= 3 && strings.Contains(loc, leaf) {
		i := strings.LastIndex(loc, leaf)
		return loc[:i] + "\x00" + loc[i+len(leaf):]
	}
	return loc
}

// cutWord removes the occurrences of w in b that are not part of a longer
// word: the bytes on either side are not letters, digits, '_' or '-'.
func cutWord(b, w []byte) []byte {
	var out []byte
	rest := b
	for {
		i := bytes.Index(rest, w)
		if i < 0 {
			break
		}
		end := i + len(w)
		if (i > 0 && wordByte(rest[i-1])) || (end < len(rest) && wordByte(rest[end])) {
			out = append(out, rest[:end]...)
		} else {
			out = append(out, rest[:i]...)
		}
		rest = rest[end:]
	}
	if out == nil {
		return b
	}
	return append(out, rest...)
}

func wordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c >= 0x80
}

// honestMin is how many made-up names a host must have answered with 404 or
// 410, with none answered otherwise, before it is trusted to do so in the
// directories not yet asked.
const honestMin = 5

// noteNotFound records how a host answered a made-up name: with 404 or 410,
// or with what a real name got (soft). The caller holds e.mu.
func (e *Engine) noteNotFound(host string, resp *fetch.Response, soft bool) {
	switch {
	case soft:
		e.probes[host+"|nf-soft"]++
	case resp != nil && (resp.Status == 404 || resp.Status == 410):
		e.probes[host+"|nf-404"]++
	}
}

// honestHost reports whether host has answered enough made-up names with a
// real 404, and none otherwise. The caller holds e.mu.
func (e *Engine) honestHost(host string) bool {
	return e.probes[host+"|nf-404"] >= honestMin && e.probes[host+"|nf-soft"] == 0
}
