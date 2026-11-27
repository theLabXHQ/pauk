package engine

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"time"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/extract/meta"
	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/state"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// The memory budget is divided into parts; each part bounds one consumer.
// The budget covers the pauk process. A browser started for rendering is a
// separate process and is bounded by --render-pages.
const (
	frontierShare = 4    // a quarter for queued jobs held in memory
	flightShare   = 4    // a quarter for response bodies being read and parsed
	jobBytes      = 1024 // what one queued job is counted as
	// defaultFrontierMem applies when no budget is set: queued jobs beyond
	// it wait on disk.
	defaultFrontierMem = 250_000
)

// savedJob is the stored form of a queued job, in the journal and in the
// frontier's disk segments.
type savedJob struct {
	U  string             `json:"u"`
	D  int                `json:"d"`
	H  int                `json:"h,omitempty"`
	P  string             `json:"p,omitempty"`
	C  discover.Candidate `json:"c"`
	K  uint64             `json:"k,omitempty"`
	Q  uint64             `json:"q,omitempty"` // journal sequence number
	T  string             `json:"t,omitempty"`
	G  string             `json:"g,omitempty"`
	PT string             `json:"pt,omitempty"`
	Cl string             `json:"cl,omitempty"`
	C2 string             `json:"c2,omitempty"`
	C3 string             `json:"c3,omitempty"`
	Hd bool               `json:"hd,omitempty"`
	R  bool               `json:"r,omitempty"`
	X  bool               `json:"x,omitempty"`
	S  bool               `json:"s,omitempty"`
	Tr int                `json:"tr,omitempty"`
	Ch int                `json:"ch,omitempty"`
	B  *formBody          `json:"b,omitempty"`
}

func saveJob(j *job) savedJob {
	return savedJob{U: j.u.String(), D: j.depth, H: j.hops, P: j.parent, C: j.cand, K: j.key, Q: j.jseq,
		T: j.tmpl, G: j.group, PT: j.ptmpl, Cl: j.class, C2: j.class2, C3: j.class3, Hd: j.head, R: j.route, X: j.ext, S: j.seed, Tr: j.tries, Ch: j.chain, B: j.body}
}

func (sj *savedJob) job() (*job, error) {
	var u *url.URL
	var err error
	if sj.R {
		// A route keeps its fragment, which the URL model drops.
		u, err = url.Parse(sj.U)
	} else {
		u, err = urlx.Parse(sj.U)
	}
	if err != nil {
		return nil, err
	}
	return &job{u: u, key: sj.K, jseq: sj.Q, depth: sj.D, hops: sj.H, parent: sj.P, cand: sj.C, tmpl: sj.T, group: sj.G,
		ptmpl: sj.PT, class: sj.Cl, class2: sj.C2, class3: sj.C3, head: sj.Hd, route: sj.R, ext: sj.X, seed: sj.S, tries: sj.Tr, chain: sj.Ch, body: sj.B}, nil
}

// spillConfig is the frontier's disk part. Jobs that carry pointers to state
// shared with other jobs (probes) stay in memory.
func (e *Engine) spillConfig() *sched.SpillConfig {
	dir := ""
	if e.cfg.StateDir != "" {
		dir = filepath.Join(e.cfg.StateDir, "spill")
		os.RemoveAll(dir) // segments of an earlier run: the journal restores those jobs
	} else {
		var b [8]byte
		rand.Read(b[:])
		dir = filepath.Join(os.TempDir(), "pauk-frontier-"+hex.EncodeToString(b[:]))
	}
	e.spillDir = dir
	n := e.cfg.FrontierMem
	if n <= 0 {
		n = defaultFrontierMem
		if e.cfg.MemoryBudget > 0 {
			n = int(e.cfg.MemoryBudget / frontierShare / jobBytes)
		}
	}
	if n < 1000 {
		n = 1000
	}
	return &sched.SpillConfig{
		Dir: dir, MaxMem: n,
		Encode: func(v any) []byte {
			j := v.(*job)
			if j.probe != nil || j.cal != nil || j.render != nil || len(j.holds) > 0 {
				return nil
			}
			b, err := json.Marshal(saveJob(j))
			if err != nil {
				return nil
			}
			return b
		},
		Decode: func(b []byte) (any, error) {
			var sj savedJob
			if err := json.Unmarshal(b, &sj); err != nil {
				return nil, err
			}
			return sj.job()
		},
	}
}

// restore queues the jobs a previous run left unfinished.
func (e *Engine) restore() int {
	n := 0
	err := e.jr.Pending(func(en state.Entry) {
		var sj savedJob
		if json.Unmarshal(en.Payload, &sj) != nil {
			return
		}
		sj.K, sj.Q = en.Key, en.Seq
		j, err := sj.job()
		if err != nil {
			return
		}
		if j.group != "" {
			e.mu.Lock()
			g := e.params[j.group]
			if g == nil {
				g = &paramState{}
				e.params[j.group] = g
			}
			g.inflight++
			e.mu.Unlock()
		}
		prio := sj.D * 3
		if j.route {
			prio += 2
		}
		e.sch.Push(&sched.Item{Host: urlx.HostKey(j.u), Prio: prio, V: j})
		n++
	})
	if err != nil {
		e.cfg.Logf("journal: %v", err)
	}
	return n
}

// byteSem bounds the response bodies held at one time.
type byteSem struct {
	mu   sync.Mutex
	c    *sync.Cond
	used int64
	max  int64
}

func newByteSem(max int64) *byteSem {
	s := &byteSem{max: max}
	s.c = sync.NewCond(&s.mu)
	return s
}

// acquire reserves n bytes, waiting while the limit would be exceeded. One
// reservation always goes through, so a limit below n cannot stall the run.
func (s *byteSem) acquire(ctx context.Context, n int64) bool {
	if s == nil {
		return true
	}
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.c.Broadcast()
		s.mu.Unlock()
	})
	defer stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.used > 0 && s.used+n > s.max {
		if ctx.Err() != nil {
			return false
		}
		s.c.Wait()
	}
	s.used += n
	return true
}

// adjust changes a reservation by d bytes (negative releases).
func (s *byteSem) adjust(d int64) {
	if s == nil || d == 0 {
		return
	}
	s.mu.Lock()
	s.used += d
	if d < 0 {
		s.c.Broadcast()
	}
	s.mu.Unlock()
}

// governor lowers the crawl's concurrency while the heap is close to the
// memory budget and restores it when the pressure is gone.
func (e *Engine) governor() func() {
	if e.cfg.MemoryBudget <= 0 {
		return func() {}
	}
	budget := e.cfg.MemoryBudget
	// The collector works harder as the process approaches this limit;
	// a lower --memory-limit the user set is kept.
	prev := debug.SetMemoryLimit(-1)
	debug.SetMemoryLimit(min(prev, budget-budget/20))
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		// What the last collection found alive. The size of the heap itself
		// says little: between collections it is half garbage by design.
		sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		limit := e.cfg.Concurrency
		var lastGC time.Time
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			metrics.Read(sample)
			heap := int64(sample[0].Value.Uint64())
			switch {
			case heap > budget*8/10:
				if time.Since(lastGC) > 5*time.Second {
					// The number is as old as the last collection.
					runtime.GC()
					lastGC = time.Now()
					continue
				}
				if limit > 1 {
					limit = (limit + 1) / 2
					e.sch.SetLimit(limit)
					e.governed.Add(1)
					if e.strs.Add("gov|notice") {
						e.cfg.Logf("memory: %d of %d MiB are in use by live data; lowering concurrency until that falls", heap>>20, budget>>20)
					}
				}
			case heap < budget*7/10 && limit < e.cfg.Concurrency:
				limit *= 2
				if limit > e.cfg.Concurrency {
					limit = e.cfg.Concurrency
				}
				e.sch.SetLimit(limit)
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		debug.SetMemoryLimit(prev)
	}
}

// Robots obedience (Config.ObeyRobots).

type robotsState struct {
	// mu is held while the host's robots.txt is fetched, so that one
	// request decides for all; decided is set once it has. A sync.Once
	// reset from inside its own Do (to leave the host undecided when the
	// run ends) aborted the process: "sync: unlock of unlocked mutex".
	mu      sync.Mutex
	decided bool
	rules   *meta.Rules
}

// cappedCrawlDelay clamps a robots.txt Crawl-delay to Config.MaxCrawlDelay.
// A declared delay at or below the cap is kept; one above it is reduced to
// the cap. A zero declared delay stays zero (no pacing). With MaxCrawlDelay
// of 0 the declared delay is honoured in full. The disallow rules are never
// affected: this only bounds pacing so a single host cannot stall the crawl.
func (e *Engine) cappedCrawlDelay(declared time.Duration) time.Duration {
	if declared <= 0 || e.cfg.MaxCrawlDelay <= 0 {
		return declared
	}
	if declared > e.cfg.MaxCrawlDelay {
		return e.cfg.MaxCrawlDelay
	}
	return declared
}

// robotsAllow reports whether the site's robots.txt lets u be requested. The
// file is fetched once per host, by the first worker that needs it. A host
// whose robots.txt cannot be read (an error, or any status but 2xx) is
// treated as allowing everything, except that 5xx is treated as allowing
// nothing, as the standard asks.
func (e *Engine) robotsAllow(ctx context.Context, u *url.URL) bool {
	host := urlx.HostKey(u)
	e.mu.Lock()
	rs := e.robots[host]
	if rs == nil {
		rs = &robotsState{}
		e.robots[host] = rs
	}
	e.mu.Unlock()
	rs.mu.Lock()
	if !rs.decided {
		rs.decided = true
		ru := *u
		ru.Path, ru.RawPath, ru.RawQuery, ru.Fragment = "/robots.txt", "", "", ""
		// Redirects are followed, five at most, as RFC 9309 asks:
		// http://www.postgresql.org/robots.txt answers 301 to its https://
		// copy, and taken as no robots.txt it had let every path of the
		// http:// host be crawled.
		var resp *fetch.Response
		var err error
		for hop := 0; ; hop++ {
			resp, err = e.client.Do(ctx, "GET", &ru, fetch.PlainHeaders)
			e.requests.Add(1)
			if err != nil || resp.Status < 300 || resp.Status >= 400 || hop == 5 {
				break
			}
			next, perr := ru.Parse(resp.Header.Get("Location"))
			if perr != nil || resp.Header.Get("Location") == "" || next.Scheme != "http" && next.Scheme != "https" {
				break
			}
			ru = *next
		}
		switch {
		case err != nil:
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				rs.decided = false // not decided: the run is ending
			}
			rs.rules = &meta.Rules{}
		case resp.Status >= 500:
			rs.rules = meta.ParseRobots([]byte("User-agent: *\nDisallow: /"), "")
		case resp.Status >= 200 && resp.Status < 300:
			rs.rules = meta.ParseRobots(resp.Body, e.cfg.UserAgent)
			if d := e.cappedCrawlDelay(rs.rules.Delay); d > 0 {
				e.sch.SetHostInterval(host, d)
			}
			// robots.txt answered: a wall that challenges the HTML pages
			// often leaves this bot-facing file and the sitemaps it names
			// open. Remember it so a challenge from the first page is treated
			// as covering some paths only (scopedChallenge), not the whole
			// host, and the open sitemaps are still crawled.
			b := e.blockFor(host)
			b.mu.Lock()
			if b.robotsURL == "" {
				b.robotsURL = ru.String()
			}
			b.mu.Unlock()
		default:
			rs.rules = &meta.Rules{}
		}
	}
	rules := rs.rules
	rs.mu.Unlock()
	if u.Path == "/robots.txt" {
		return true
	}
	p := u.EscapedPath()
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return rules.Allowed(p)
}

// Learned state: what the crawl found out about the site that a resumed run
// should not have to find out again.

type learnedParam struct {
	K string `json:"k"`
	N int    `json:"n"`
	S bool   `json:"s,omitempty"`
}
type learnedYield struct {
	K    string `json:"k"`
	T, H int
}
type learnedTmpl struct {
	K string `json:"k"`
	N int    `json:"n"`
	B int    `json:"b,omitempty"`
	V bool   `json:"v,omitempty"`
}
type learnedSoft struct {
	Host string   `json:"h"`
	Sigs []uint64 `json:"s"`
}

// maxSavedDeferred bounds the set-aside keys written with the learned state.
const maxSavedDeferred = 500_000

func parts[T any](items []T) [][]byte {
	var out [][]byte
	for len(items) > 0 {
		n := min(len(items), 2000)
		if b, err := json.Marshal(items[:n]); err == nil && len(b) < 900<<10 {
			out = append(out, b)
		}
		items = items[n:]
	}
	return out
}

// saveLearned writes the learned state to the journal.
func (e *Engine) saveLearned() {
	if e.jr == nil {
		return
	}
	var ps []learnedParam
	var ys []learnedYield
	var ts []learnedTmpl
	var ss []learnedSoft
	var hb []learnedParam
	e.mu.Lock()
	for k, p := range e.params {
		if p.count > 0 || p.saturated {
			ps = append(ps, learnedParam{K: k, N: p.count, S: p.saturated})
		}
	}
	for k, y := range e.yield {
		ys = append(ys, learnedYield{K: k, T: y.tried, H: y.hit})
	}
	for k, t := range e.ptmpls {
		ts = append(ts, learnedTmpl{K: k, N: t.n, B: t.barren, V: t.verified})
	}
	for h, m := range e.softSig {
		l := learnedSoft{Host: h}
		for s := range m {
			l.Sigs = append(l.Sigs, s)
		}
		ss = append(ss, l)
	}
	for h, b := range e.hashBase {
		hb = append(hb, learnedParam{K: h + "\x00" + b})
	}
	// URLs set aside (too deep, untried guesses): their keys are in the
	// journal as seen, so without this a resumed run could never revive
	// them. Nine bytes each, in parts under the frame limit.
	var df [][]byte
	var cur []byte
	saved := 0
	for k, why := range e.deferred {
		if saved >= maxSavedDeferred {
			break
		}
		cur = binary.LittleEndian.AppendUint64(cur, k)
		cur = append(cur, why)
		saved++
		if len(cur) >= 9*100_000 {
			df, cur = append(df, cur), nil
		}
	}
	if len(cur) > 0 {
		df = append(df, cur)
	}
	e.mu.Unlock()
	e.jr.SaveLearned(map[string][][]byte{"params": parts(ps), "yield": parts(ys), "ptmpl": parts(ts), "soft": parts(ss), "hash": parts(hb), "deferred": df})
}

func loadParts[T any](chunks [][]byte, fn func(T)) {
	for _, c := range chunks {
		var items []T
		if json.Unmarshal(c, &items) == nil {
			for _, it := range items {
				fn(it)
			}
		}
	}
}

// loadLearned restores what saveLearned wrote.
func (e *Engine) loadLearned(l map[string][][]byte) int {
	n := 0
	loadParts(l["params"], func(p learnedParam) {
		e.params[p.K] = &paramState{count: p.N, saturated: p.S}
		n++
	})
	loadParts(l["yield"], func(y learnedYield) {
		e.yield[y.K] = &yieldState{tried: y.T, hit: y.H}
		n++
	})
	loadParts(l["ptmpl"], func(t learnedTmpl) {
		e.ptmpls[t.K] = &pathTmpl{n: t.N, barren: t.B, verified: t.V}
		n++
	})
	loadParts(l["soft"], func(s learnedSoft) {
		m := map[uint64]bool{}
		for _, sig := range s.Sigs {
			m[sig] = true
		}
		e.softSig[s.Host] = m
		n++
	})
	for _, c := range l["deferred"] {
		for ; len(c) >= 9; c = c[9:] {
			e.deferred[binary.LittleEndian.Uint64(c)] = c[8]
		}
	}
	loadParts(l["hash"], func(p learnedParam) {
		for i := 0; i < len(p.K); i++ {
			if p.K[i] == 0 {
				e.hashBase[p.K[:i]] = p.K[i+1:]
				n++
				break
			}
		}
	})
	return n
}

// learnedSaver writes the learned state every half minute, so that a killed
// run loses little of it.
func (e *Engine) learnedSaver() func() {
	if e.jr == nil {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				e.saveLearned()
			}
		}
	}()
	return func() { close(stop); <-done; e.saveLearned() }
}

// robotsRecord writes the record of a URL that robots.txt disallows.
func (e *Engine) robotsRecord(j *job) {
	r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
	r.Disposition = output.Robots
	e.memberDone(j, r, 0)
}

// formBody is the body of a request that is not a plain GET.
type formBody struct {
	Method string `json:"m"`
	Type   string `json:"t"`
	Data   string `json:"d"`
}

// bodyEstimate is what a request reserves of the in-flight budget before
// its answer: twice the running average of the bodies seen, at least 256 KiB
// and at most the body limit. Reserving the limit (4 MiB) for every request
// let --memory-budget 96 run 6 requests at once against -c 64: 35 s where
// the unbounded run took 14.5 s on the 5,000-host bed. The reservation is
// set to the body's real size once it is read; the Go memory limit still
// bounds a burst of unusually large bodies.
func (e *Engine) bodyEstimate() int64 {
	if e.flight == nil {
		return e.cfg.MaxBody
	}
	est := 2 * e.bodyAvg.Load()
	return min(e.cfg.MaxBody, max(256<<10, est))
}

// noteBodySize folds one body into the running average (1/16 weight).
func (e *Engine) noteBodySize(n int64) {
	if e.flight == nil {
		return
	}
	for {
		old := e.bodyAvg.Load()
		nw := old + (n-old)/16
		if e.bodyAvg.CompareAndSwap(old, nw) {
			return
		}
	}
}
