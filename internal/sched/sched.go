// Package sched is PAUK's frontier and scheduler.
//
// Work is queued per host. One goroutine owns all state: it decides which
// host is served next, paces each host independently, reacts to throttling
// and failures, and never blocks on a send, so the cycle
// "workers discover URLs -> scheduler -> workers" cannot deadlock.
package sched

import (
	"container/heap"
	"context"
	"math"
	"math/rand"
	"sort"
	"time"
)

// Item is one unit of work. V carries the caller's payload.
type Item struct {
	Host string // scheme://host:port, the pacing key
	Prio int    // lower is served first within a host; must be >= 0
	V    any

	tries     int
	throttled int
	probe     bool      // the one request that tests a host whose breaker is open
	notBefore time.Time // a delayed item waits until then
}

// Tries returns how many times the item has been retried after a failure.
func (it *Item) Tries() int { return it.tries }

// Result is how a dispatched item ended.
type Result uint8

const (
	OK        Result = iota // any response that is not a throttling signal
	Throttled               // 429 or 503: the host is pushing back
	Failed                  // transport failure worth retrying
	Fatal                   // failure that must not be retried
)

// Outcome reports the end of one dispatch.
type Outcome struct {
	Result     Result
	RetryAfter time.Duration // from the Retry-After header, for Throttled
	// OneURL marks a refusal that may concern this URL alone (503 with
	// Retry-After, where 429 speaks for the whole host). Such a URL waits
	// on its own while the host goes on, unless refusals come in bursts.
	OneURL bool
	// Route marks a OneURL refusal that a limit on the URL's route alone
	// explains (the refusal states a limit the host's other answers do not):
	// many of them in a row are that route's limit, not the host pushing
	// back, and do not slow the host.
	Route bool
	// NoRequest marks a job that ended without a request (found pointless
	// while it waited): it is not counted against the budgets.
	NoRequest bool
	// Park, for Throttled, ends the host at once with this reason: a refusal
	// that waiting will not lift (a bot challenge on every request).
	Park string
	// Block marks a refusal by the site's firewall (its block page), for
	// Throttled: the spacing reached after backing off becomes the host's
	// floor, so that the rate never climbs back to where it was blocked.
	Block bool
	// Latency is the time until the response headers arrived, for OK. It
	// feeds the adaptive concurrency of the host; 0 means not measured.
	Latency time.Duration
}

// Config configures a Scheduler. Zero values select the defaults noted.
type Config struct {
	PerHostConc    int           // concurrent requests per host; default 8
	HostInterval   time.Duration // minimum spacing between requests to one host; 0 = none
	GlobalInterval time.Duration // minimum spacing between any two requests; 0 = none
	MaxRequests    int64         // total dispatch budget; 0 = unlimited
	MaxQueued      int           // frontier cap; default 5,000,000
	Retries        int           // retries per item after Failed
	MaxThrottle    int           // re-queues per item after Throttled; default 6
	ParkAfter      int           // consecutive failures before a host is parked; default 12
	ParkThrottled  int           // throttling events without one success before a host is parked; default 10
	Random         bool          // pick a random item inside a priority bucket
	Seed           int64
	// MaxPerHost is the dispatch budget of one host; 0 = unlimited.
	MaxPerHost int64
	// PerIPConc and IPInterval are a second pacing level shared by all hosts
	// that were reported, with SetHostAddr, to be served from one address.
	// 0 = no limit at that level.
	PerIPConc  int
	IPInterval time.Duration
	// Adaptive lowers the concurrency of a host whose answers slow down
	// under the crawl's load and raises it again when they recover.
	Adaptive bool
	// Reprobe is how many times a host that worked and then started failing
	// is tried again, after a pause, before its queue is given up. Default 3
	// (pauses of 5, 20 and 80 s: a resolver or a link that drops out for a
	// minute does not end the crawl); negative = never. A host that has not
	// answered yet is tried once more after the first pause.
	Reprobe int
	// ReprobeAfter is the first of those pauses; each further one is four
	// times longer. Default 5 s.
	ReprobeAfter time.Duration
	// Spill, when set, moves queued items to disk once more than Spill.MaxMem
	// are held in memory.
	Spill *SpillConfig
	// Preferred names the hosts the user pointed at (the seeds' hosts).
	// Under MaxRequests they get 95% of the budget while they
	// have work ready: a seed of www.example.org on a domain with hundreds
	// of other hosts would otherwise get a few hundredth of it. The other
	// hosts get the rest, and all of it once the preferred ones have
	// nothing ready. Nil, or without MaxRequests: every host alike.
	Preferred func(host string) bool
	// OnGiveUp is called, in the scheduler goroutine, for every item that will
	// never be dispatched (again). It must not block.
	OnGiveUp func(it *Item, reason string)
	// Now is the clock; default time.Now. Tests replace it.
	Now func() time.Time
}

// Stats are cumulative counters, valid after Run returns.
type Stats struct {
	Dispatched  int64
	Requeued    int64
	Throttles   int64
	GaveUp      map[string]int64
	HostsParked int
	Hosts       int
	MaxQueued   int
	MaxInMemory int   // most items held in memory at once
	Spilled     int64 // items written to disk
	SpillBytes  int64
	Reprobes    int // requests that tested a failing host again
	Recovered   int // hosts that answered such a test
	SlowedDown  int // times the concurrency of a host was lowered for slow answers
	SpedUp      int
}

type msg struct {
	item      *Item
	outcome   *Outcome
	seedsDone bool
	hold      int
	limit     int           // new global concurrency limit, when > 0
	pause     int           // 1 pause, -1 resume
	reading   int           // 1 a document is being read, -1 done (Reading)
	exhaust   string        // stop dispatching: give up everything queued with this reason
	host, ip  string        // SetHostAddr
	interval  time.Duration // SetHostInterval, with host
	setIvl    bool
	prefer    bool // Prefer, with host
}

// bucket is one priority tier of a host: items in memory, then chunks on
// disk, then the newest items, encoded and waiting to be written.
type bucket struct {
	prio   int
	items  []*Item
	head   int
	chunks []chunk
	tail   [][]byte
}

func (b *bucket) empty() bool {
	return b.head >= len(b.items) && len(b.chunks) == 0 && len(b.tail) == 0
}

type ipState struct {
	inflight int
	nextAt   time.Time
	waiting  []*host // hosts held back by the address's concurrency cap
}

type host struct {
	key        string
	preferred  bool     // named by Config.Preferred
	buckets    []bucket // the tiers that hold items, in priority order; see bucketFor
	queued     int
	inflight   int
	nextAt     time.Time
	backoffTil time.Time
	backoff    time.Duration
	interval   time.Duration
	floor      time.Duration // the spacing the host never goes below
	fails      int
	throttles  int // throttling events since the last successful request
	parked     bool
	// Circuit breaker: open means the host is failing and rests until
	// openTil; then one request tests it.
	open     bool
	openTil  time.Time
	reprobes int
	worked   bool // answered at least once
	// Recent throttling events, for telling a host that pushes back from
	// one URL that answers 503 with Retry-After while the rest are fine.
	recentThrottle [3]time.Time
	// Adaptive concurrency.
	lim        int           // current limit, 1..PerHostConc
	answered   int           // requests of the host that came back: see fix
	lat, base  time.Duration // recent latency and the level it had when the host was not under load
	samples    int
	lastAdj    int
	latAtCut   time.Duration // h.lat when the limit was last lowered; 0 when it was not
	cutJudge   int           // h.samples from which the cut is judged: past the requests in flight then
	dispatched int64
	ip         *ipState
	ipWait     bool
	index      int // heap index, -1 when not in the heap
	seq        uint64
}

func (h *host) ready() time.Time {
	t := h.nextAt
	if h.backoffTil.After(t) {
		t = h.backoffTil
	}
	if h.open && h.openTil.After(t) {
		t = h.openTil
	}
	return t
}

type hostHeap []*host

func (q hostHeap) Len() int { return len(q) }
func (q hostHeap) Less(i, j int) bool {
	ri, rj := q[i].ready(), q[j].ready()
	if !ri.Equal(rj) {
		return ri.Before(rj)
	}
	// A host that has answered keeps a connection to reuse: finishing it
	// before starting another means one connection for most of its pages.
	// Serving the 25,000 hosts of the bed in turn opened a connection for
	// nearly every request (300,000 for 300,000 requests).
	// Not the preferred hosts: pickPreferred serves them their share, and
	// past it the other hosts are to get the rest.
	if wi, wj := q[i].answered > 0 && !q[i].preferred, q[j].answered > 0 && !q[j].preferred; wi != wj {
		return wi
	}
	if q[i].inflight != q[j].inflight {
		return q[i].inflight < q[j].inflight
	}
	return q[i].seq < q[j].seq
}
func (q hostHeap) Swap(i, j int) { q[i], q[j] = q[j], q[i]; q[i].index = i; q[j].index = j }
func (q *hostHeap) Push(x any)   { h := x.(*host); h.index = len(*q); *q = append(*q, h) }
func (q *hostHeap) Pop() any {
	old := *q
	h := old[len(old)-1]
	old[len(old)-1] = nil
	*q = old[:len(old)-1]
	h.index = -1
	return h
}

// Scheduler owns the frontier. Create with New, feed with Push, consume Jobs,
// report with Done, and call SeedsDone once the initial items are pushed.
type Scheduler struct {
	cfg     Config
	in      chan msg
	jobs    chan *Item
	stopped chan struct{}

	hosts      map[string]*host
	heap       hostHeap
	pending    int // queued + in flight
	queued     int
	inMem      int // queued items held in memory
	inflight   int
	limit      int // global concurrency limit set by the governor
	ips        map[string]*ipState
	spill      *spill
	delayed    delayHeap // items waiting out their own Retry-After
	seeded     bool
	exhausted  bool
	exhaustWhy string
	paused     bool
	reading    int // documents being read that hold dispatch back under a budget
	globalNext time.Time
	seq        uint64
	rng        *rand.Rand
	stats      Stats
	preferred  []*host // hosts Config.Preferred names; see pick
	prefSent   int64   // jobs dispatched to them
}

// New returns a Scheduler.
func New(cfg Config) *Scheduler {
	if cfg.PerHostConc <= 0 {
		cfg.PerHostConc = 8
	}
	if cfg.MaxQueued <= 0 {
		cfg.MaxQueued = 5_000_000
	}
	if cfg.MaxThrottle <= 0 {
		cfg.MaxThrottle = 6
	}
	if cfg.ParkAfter <= 0 {
		cfg.ParkAfter = 12
	}
	if cfg.ParkThrottled <= 0 {
		cfg.ParkThrottled = 10
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Reprobe == 0 {
		cfg.Reprobe = 3
	}
	if cfg.ReprobeAfter <= 0 {
		cfg.ReprobeAfter = 5 * time.Second
	}
	var sp *spill
	if cfg.Spill != nil && cfg.Spill.Encode != nil && cfg.Spill.Decode != nil {
		if cfg.Spill.MaxMem <= 0 {
			cfg.Spill.MaxMem = 200_000
		}
		sp = &spill{cfg: cfg.Spill}
		if cfg.MaxQueued == 5_000_000 {
			cfg.MaxQueued = math.MaxInt
		}
	}
	return &Scheduler{
		limit:   math.MaxInt,
		ips:     map[string]*ipState{},
		spill:   sp,
		cfg:     cfg,
		in:      make(chan msg, 4096),
		jobs:    make(chan *Item),
		stopped: make(chan struct{}),
		hosts:   map[string]*host{},
		rng:     rand.New(rand.NewSource(cfg.Seed)),
		stats:   Stats{GaveUp: map[string]int64{}},
	}
}

// Jobs is the channel workers receive from. It is closed when the crawl ends.
func (s *Scheduler) Jobs() <-chan *Item { return s.jobs }

// Push queues an item. It returns false if the scheduler has stopped.
func (s *Scheduler) Push(it *Item) bool { return s.send(msg{item: it}) }

// Done reports the outcome of an item received from Jobs. Everything the
// worker discovered must be pushed before Done is called.
func (s *Scheduler) Done(it *Item, o Outcome) bool { return s.send(msg{item: it, outcome: &o}) }

// Hold tells the scheduler that work is going on outside it (a page being
// rendered) which may still push items: the crawl does not end while a hold
// is open. It must be sent before the Done of the item that caused it. Every
// Hold is matched by one Release.
func (s *Scheduler) Hold() bool { return s.send(msg{hold: 1}) }

// Release closes a Hold.
func (s *Scheduler) Release() bool { return s.send(msg{hold: -1}) }

// Reading tells the scheduler that a large document (a script bundle) is
// being read and may yield what the remaining budget is best spent on.
// Under a request budget nothing more is dispatched until Read: quick
// requests found earlier would otherwise use the budget up while the
// bundle's endpoints are still being extracted. Without a budget it has no
// effect. Every Reading is matched by one Read.
func (s *Scheduler) Reading() bool { return s.send(msg{reading: 1}) }

// Read closes a Reading.
func (s *Scheduler) Read() bool { return s.send(msg{reading: -1}) }

// waitReading reports whether dispatch waits for a document being read.
func (s *Scheduler) waitReading() bool { return s.reading > 0 && s.cfg.MaxRequests > 0 }

// SetLimit sets how many items may be in flight at once, over all hosts. The
// memory governor lowers it under pressure. n < 1 is taken as 1.
func (s *Scheduler) SetLimit(n int) bool {
	if n < 1 {
		n = 1
	}
	return s.send(msg{limit: n})
}

// Pause stops dispatching until Resume; items in flight finish, and the crawl
// does not end while paused only if a Hold is open.
func (s *Scheduler) Pause() bool { return s.send(msg{pause: 1}) }

// Resume ends a Pause.
func (s *Scheduler) Resume() bool { return s.send(msg{pause: -1}) }

// Exhaust ends dispatching: everything queued, now or later, is given up with
// the reason. Items in flight finish.
func (s *Scheduler) Exhaust(reason string) bool { return s.send(msg{exhaust: reason}) }

// SetHostAddr reports the address a host is served from. Hosts on one
// address share the address-level concurrency cap and spacing.
func (s *Scheduler) SetHostAddr(host, ip string) bool { return s.send(msg{host: host, ip: ip}) }

// SetHostInterval sets the minimum spacing of one host (robots Crawl-delay).
// It never lowers a spacing below the configured one.
func (s *Scheduler) SetHostInterval(host string, d time.Duration) bool {
	return s.send(msg{host: host, interval: d, setIvl: true})
}

// Prefer makes host one of the preferred hosts (Config.Preferred) from now
// on: the place a seed redirected to, which may have been met before.
func (s *Scheduler) Prefer(host string) bool {
	return s.send(msg{host: host, prefer: true})
}

// SeedsDone tells the scheduler that the initial items have all been pushed,
// so an empty frontier now means the crawl is complete.
func (s *Scheduler) SeedsDone() { s.send(msg{seedsDone: true}) }

func (s *Scheduler) send(m msg) bool {
	select {
	case s.in <- m:
		return true
	case <-s.stopped:
		return false
	}
}

// Run schedules until the frontier is empty or ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) Stats {
	defer close(s.stopped)
	defer close(s.jobs)
	defer s.spill.close()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		now := s.cfg.Now()
		// Delayed items that are due go back to their hosts, or are given
		// up: that may be the last of the work, so the end is judged after.
		s.releaseDelayed(now)
		if s.seeded && s.pending == 0 && len(s.in) == 0 {
			break
		}
		var (
			jobCh chan *Item
			next  *Item
			top   *host
			wake  <-chan time.Time
		)
		if s.inflight < s.limit && !s.exhausted && !s.paused && !s.budgetFull() && !s.waitReading() {
			top = s.pick(now)
		}
		if top != nil {
			at := top.ready()
			if g := s.globalReady(); g.After(at) {
				at = g
			}
			if !at.After(now) {
				next = s.peek(top)
			}
			if next != nil {
				jobCh = s.jobs
			} else if !at.After(now) {
				// The host's queue turned out to be empty (items lost to a
				// spill error); look again at once.
				timer.Reset(0)
				wake = timer.C
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(at.Sub(now))
				wake = timer.C
			}
		}
		if wake == nil && len(s.delayed) > 0 {
			d := s.delayed[0].notBefore.Sub(now)
			if d < time.Millisecond {
				d = time.Millisecond
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(d)
			wake = timer.C
		} else if wake != nil && len(s.delayed) > 0 && s.delayed[0].notBefore.Before(now.Add(time.Hour)) {
			// The host timer is set; a delayed item due earlier wakes us too.
			if d := s.delayed[0].notBefore.Sub(now); top != nil && d < top.ready().Sub(now) {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				if d < time.Millisecond {
					d = time.Millisecond
				}
				timer.Reset(d)
			}
		}
		select {
		case m := <-s.in:
			s.handle(m)
		case jobCh <- next:
			s.dispatched(top, next, now)
		case <-wake:
		case <-ctx.Done():
			s.giveUpAll("cancelled")
			s.stats.Hosts = len(s.hosts)
			return s.stats
		}
	}
	s.stats.Hosts = len(s.hosts)
	return s.stats
}

// pick returns the host to serve next, or nil. Hosts held back at the
// address level are set aside or moved to the time their address is free.
func (s *Scheduler) pick(now time.Time) *host {
	if h := s.pickPreferred(now); h != nil {
		return h
	}
	for len(s.heap) > 0 {
		h := s.heap[0]
		ip := h.ip
		if ip == nil {
			return h
		}
		if s.cfg.PerIPConc > 0 && ip.inflight >= s.cfg.PerIPConc {
			h.ipWait = true
			ip.waiting = append(ip.waiting, h)
			s.fix(h)
			continue
		}
		if ip.nextAt.After(now) && ip.nextAt.After(h.ready()) {
			h.nextAt = ip.nextAt
			heap.Fix(&s.heap, h.index)
			continue
		}
		return h
	}
	return nil
}

// preferShare is the part of a request budget the preferred hosts get first.
// At three quarters, other hosts of a seed's domain can take most of a small
// budget (70 to 100 of 400 requests on large multi-host sites) while the
// seed's own host still has pages queued; at nine tenths they take far less.
const preferShare = 0.95

// pickPreferred returns a preferred host that is ready to be served now,
// while the preferred hosts have had less than their share of the budget.
func (s *Scheduler) pickPreferred(now time.Time) *host {
	if s.cfg.MaxRequests <= 0 || len(s.preferred) == 0 || float64(s.prefSent) >= preferShare*float64(s.stats.Dispatched+1) {
		return nil
	}
	var best *host
	for _, h := range s.preferred {
		if h.index < 0 || h.ready().After(now) {
			continue // nothing queued, at its limit, parked, or not yet due
		}
		if ip := h.ip; ip != nil && (s.cfg.PerIPConc > 0 && ip.inflight >= s.cfg.PerIPConc || ip.nextAt.After(now)) {
			continue
		}
		if best == nil || h.ready().Before(best.ready()) {
			best = h
		}
	}
	return best
}

func (s *Scheduler) handle(m msg) {
	switch {
	case m.seedsDone:
		s.seeded = true
	case m.hold != 0:
		s.pending += m.hold
	case m.limit > 0:
		s.limit = m.limit
	case m.pause != 0:
		s.paused = m.pause > 0
	case m.reading != 0:
		s.reading += m.reading
	case m.exhaust != "":
		if !s.exhausted {
			s.exhausted, s.exhaustWhy = true, m.exhaust
			s.dropQueued(m.exhaust)
		}
	case m.prefer:
		h := s.hostFor(m.host)
		if !h.preferred && len(s.preferred) < 64 {
			h.preferred = true
			s.preferred = append(s.preferred, h)
		}
	case m.setIvl:
		h := s.hostFor(m.host)
		if m.interval > h.interval {
			h.interval = m.interval
		}
		if m.interval > h.floor {
			h.floor = m.interval
		}
	case m.ip != "":
		h := s.hostFor(m.host)
		if h.ip == nil {
			ip := s.ips[m.ip]
			if ip == nil {
				ip = &ipState{}
				s.ips[m.ip] = ip
			}
			h.ip = ip
			ip.inflight += h.inflight
		}
	case m.outcome != nil:
		s.finish(m.item, *m.outcome)
	default:
		s.enqueue(m.item, false)
	}
}

func (s *Scheduler) hostFor(key string) *host {
	h := s.hosts[key]
	if h == nil {
		s.seq++
		h = &host{key: key, index: -1, interval: s.cfg.HostInterval, floor: s.cfg.HostInterval, seq: s.seq, lim: s.cfg.PerHostConc}
		s.hosts[key] = h
		if s.cfg.Preferred != nil && len(s.preferred) < 64 && s.cfg.Preferred(key) {
			h.preferred = true
			s.preferred = append(s.preferred, h)
		}
	}
	return h
}

func (s *Scheduler) enqueue(it *Item, requeue bool) {
	h := s.hostFor(it.Host)
	if requeue && s.exhausted {
		// Nothing is dispatched any more and the queue was dropped once:
		// an item put back now would keep the crawl from ending.
		s.giveUp(it, s.exhaustWhy, true)
		return
	}
	if requeue && s.cfg.MaxPerHost > 0 && h.dispatched >= s.cfg.MaxPerHost {
		s.giveUp(it, "budget-host", true) // asking again is one more request
		return
	}
	if !requeue {
		switch {
		case s.exhausted:
			s.giveUp(it, s.exhaustWhy, false)
			return
		case h.parked:
			s.giveUp(it, "host-parked", false)
			return
		case s.cfg.MaxPerHost > 0 && h.dispatched >= s.cfg.MaxPerHost:
			s.giveUp(it, "budget-host", false)
			return
		case s.queued >= s.cfg.MaxQueued:
			s.giveUp(it, "frontier-full", false)
			return
		case s.spill != nil && s.spill.broken && s.inMem >= 4*s.spill.cfg.MaxMem:
			s.giveUp(it, "frontier-full", false)
			return
		}
		s.pending++
	}
	b := h.bucketFor(it.Prio)
	h.queued++
	s.queued++
	if s.queued > s.stats.MaxQueued {
		s.stats.MaxQueued = s.queued
	}
	// Once a tier has items on disk, later ones follow them there, so that
	// the tier stays in arrival order.
	if sp := s.spill; sp != nil && !requeue && !sp.broken &&
		(len(b.chunks) > 0 || len(b.tail) > 0 || s.inMem >= sp.cfg.MaxMem) {
		if enc := sp.cfg.Encode(it.V); enc != nil {
			b.tail = append(b.tail, enc)
			if len(b.tail) >= chunkItems {
				s.flushTail(b)
			}
			s.fix(h)
			return
		}
	}
	b.items = append(b.items, it)
	s.inMem++
	if s.inMem > s.stats.MaxInMemory {
		s.stats.MaxInMemory = s.inMem
	}
	s.fix(h)
}

// flushTail writes the encoded tail of a tier to disk. On an I/O error the
// tail stays in memory and spilling stops for the rest of the run.
func (s *Scheduler) flushTail(b *bucket) {
	c, err := s.spill.write(b.tail)
	if err != nil {
		s.spill.broken = true
		return
	}
	s.stats.Spilled += int64(len(b.tail))
	s.stats.SpillBytes += int64(c.n)
	b.chunks = append(b.chunks, c)
	b.tail = nil
}

// refill brings the next items of a tier into memory when its in-memory part
// is used up. It reports whether the tier has an item to serve.
func (s *Scheduler) refill(h *host, b *bucket) bool {
	prio := b.prio
	for b.head >= len(b.items) {
		var encs [][]byte
		switch {
		case len(b.chunks) > 0:
			c := b.chunks[0]
			b.chunks = b.chunks[1:]
			var err error
			if encs, err = s.spill.read(c); err != nil {
				s.lose(h, c.count, "spill-error")
				continue
			}
		case len(b.tail) > 0:
			encs, b.tail = b.tail, nil
		default:
			return false
		}
		b.items, b.head = b.items[:0], 0
		for _, enc := range encs {
			v, err := s.spill.cfg.Decode(enc)
			if err != nil {
				s.lose(h, 1, "spill-error")
				continue
			}
			b.items = append(b.items, &Item{Host: h.key, Prio: prio, V: v})
			s.inMem++
		}
		if s.inMem > s.stats.MaxInMemory {
			s.stats.MaxInMemory = s.inMem
		}
	}
	return true
}

// lose accounts for queued items that cannot be restored from disk.
func (s *Scheduler) lose(h *host, n int, reason string) {
	h.queued -= n
	s.queued -= n
	s.pending -= n
	s.stats.GaveUp[reason] += int64(n)
}

// fix puts h in the heap iff it can be dispatched, and restores heap order.
func (s *Scheduler) fix(h *host) {
	lim := s.cfg.PerHostConc
	if s.cfg.Adaptive && h.lim < lim {
		lim = h.lim
	}
	if h.answered < lim {
		// A host is opened up one request at a time: requests sent
		// together to a host with no connection free each open their own,
		// and on the 25,000-host bed (11 pages a host) opening connections
		// took a fifth of the CPU. Each answer leaves a connection to reuse;
		// after PerHostConc of them the host runs at its limit.
		lim = h.answered + 1
	}
	if h.open {
		lim = 1 // one request tests the host
	}
	want := h.queued > 0 && h.inflight < lim && !h.parked && !h.ipWait
	switch {
	case want && h.index < 0:
		heap.Push(&s.heap, h)
	case want:
		heap.Fix(&s.heap, h.index)
	case h.index >= 0:
		heap.Remove(&s.heap, h.index)
	}
}

func (s *Scheduler) firstBucket(h *host) *bucket {
	// Tiers emptied by earlier dispatches are dropped first: kept, each
	// would hold its slice for the rest of the crawl, on every host.
	n := 0
	for len(h.buckets) > n && h.buckets[n].empty() {
		n++
	}
	if n > 0 {
		copy(h.buckets, h.buckets[n:])
		for i := len(h.buckets) - n; i < len(h.buckets); i++ {
			h.buckets[i] = bucket{}
		}
		h.buckets = h.buckets[:len(h.buckets)-n]
	}
	for i := range h.buckets {
		if b := &h.buckets[i]; b.head < len(b.items) || (!b.empty() && s.refill(h, b)) {
			return b
		}
	}
	return nil
}

// bucketFor returns h's tier for prio, adding it in order. A host keeps
// only the tiers that hold items: indexed by priority, a host whose deepest
// item had priority 200 held 201 tiers, and 25,000 hosts held 148 MB of
// empty ones.
func (h *host) bucketFor(prio int) *bucket {
	i := sort.Search(len(h.buckets), func(i int) bool { return h.buckets[i].prio >= prio })
	if i < len(h.buckets) && h.buckets[i].prio == prio {
		return &h.buckets[i]
	}
	h.buckets = append(h.buckets, bucket{})
	copy(h.buckets[i+1:], h.buckets[i:])
	h.buckets[i] = bucket{prio: prio}
	return &h.buckets[i]
}

func (s *Scheduler) peek(h *host) *Item {
	b := s.firstBucket(h)
	if b == nil {
		s.fix(h)
		return nil
	}
	if s.cfg.Random {
		// Move a random element to the head so that peek and pop agree.
		i := b.head + s.rng.Intn(len(b.items)-b.head)
		b.items[b.head], b.items[i] = b.items[i], b.items[b.head]
	}
	return b.items[b.head]
}

func (s *Scheduler) dispatched(h *host, it *Item, now time.Time) {
	b := s.firstBucket(h)
	it.probe = h.open
	if h.open {
		s.stats.Reprobes++
	}
	b.items[b.head] = nil
	b.head++
	if b.head == len(b.items) {
		b.items, b.head = b.items[:0], 0
	} else if b.head > 1024 && b.head*2 > len(b.items) {
		n := copy(b.items, b.items[b.head:])
		for i := n; i < len(b.items); i++ {
			b.items[i] = nil
		}
		b.items, b.head = b.items[:n], 0
	}
	h.queued--
	s.queued--
	s.inMem--
	h.inflight++
	if h.preferred {
		s.prefSent++
	}
	s.inflight++
	h.dispatched++
	if h.interval > 0 {
		h.nextAt = now.Add(h.interval)
	}
	// Without a pause between a host's requests its ready time stays where
	// it was, so hosts that are all ready tie and Less prefers one already
	// answering (see there) instead of the one served longest ago.
	if h.ip != nil {
		h.ip.inflight++
		if s.cfg.IPInterval > 0 {
			h.ip.nextAt = now.Add(s.cfg.IPInterval)
		}
	}
	if s.cfg.GlobalInterval > 0 {
		// A token bucket in the GCRA form: the average stays at the rate,
		// and a slot that frees up may use time left unused while all
		// requests were out, up to globalBurst requests at once.
		if s.globalNext.Before(now) {
			s.globalNext = now
		}
		s.globalNext = s.globalNext.Add(s.cfg.GlobalInterval)
	}
	s.stats.Dispatched++
	s.fix(h)
	if s.cfg.MaxPerHost > 0 && h.dispatched >= s.cfg.MaxPerHost && h.queued > 0 {
		s.dropHost(h, "budget-host")
	}
	// The request budget is spent once the dispatched jobs that did make a
	// request reach it. While some are still out, nothing more is sent, but
	// the queue is kept: a job that ends without a request gives its share
	// back (see finish).
	s.checkBudget()
}

// budgetFull reports whether no more jobs may be dispatched under the
// request budget.
func (s *Scheduler) budgetFull() bool {
	return s.cfg.MaxRequests > 0 && s.stats.Dispatched >= s.cfg.MaxRequests
}

// checkBudget gives up the queue once the budget is full and every
// dispatched job has come back.
func (s *Scheduler) checkBudget() {
	if s.budgetFull() && s.inflight == 0 && !s.exhausted {
		s.exhausted, s.exhaustWhy = true, "budget-requests"
		s.dropQueued("budget-requests")
	}
}

// adapt moves the concurrency limit of a host with its latency: halved when
// answers take much longer than they did, one more when they are back to
// normal. Small absolute changes are ignored, so a fast host is never slowed
// for jitter.
func (s *Scheduler) adapt(h *host, lat time.Duration) {
	if lat <= 0 {
		return
	}
	h.samples++
	if h.samples == 1 {
		h.lat, h.base = lat, lat
		return
	}
	h.lat += (lat - h.lat) * 3 / 10
	switch {
	case h.samples <= 8 || h.lat < h.base:
		if h.samples <= 8 {
			h.base += (lat - h.base) / time.Duration(h.samples)
		} else {
			h.base = h.lat
		}
	default:
		h.base += h.base / 200 // follow a host that is slower for good
	}
	win := 2 * h.lim
	if win < 6 {
		win = 6
	}
	if h.samples-h.lastAdj < win {
		return
	}
	if h.latAtCut > 0 && h.samples >= h.cutJudge {
		// One window after a cut: a host slowed by our load answers faster
		// with fewer requests at once. One whose answers stayed as slow is
		// slow by itself (its uncached pages take longer than the cached
		// first ones the level was learned from): the cut bought nothing,
		// so the level is set to what the host now answers in and the
		// limit is given back. www.sulpak.kz was held at one request at a
		// time so, for latencies that did not depend on PAUK at all.
		cut := h.latAtCut
		h.latAtCut = 0
		if h.lat*5 > cut*4 {
			h.base = h.lat
			if h.lim < s.cfg.PerHostConc {
				h.lim = min(h.lim*2, s.cfg.PerHostConc)
				h.lastAdj = h.samples
				s.stats.SpedUp++
			}
			return
		}
	}
	switch {
	case h.lat > 2*h.base && h.lat-h.base > 150*time.Millisecond && h.lim > 1:
		h.lim = (h.lim + 1) / 2
		h.lastAdj = h.samples
		h.latAtCut = h.lat
		// The answers of requests sent before the cut say nothing of it,
		// and the average needs a window of new ones.
		h.cutJudge = h.samples + h.inflight + win
		s.stats.SlowedDown++
	case h.lat < h.base+h.base/3+30*time.Millisecond && h.lim < s.cfg.PerHostConc:
		h.lim++
		h.lastAdj = h.samples
		s.stats.SpedUp++
	}
}

func (s *Scheduler) finish(it *Item, o Outcome) {
	h := s.hostFor(it.Host)
	h.inflight--
	s.inflight--
	if !o.NoRequest && h.answered < 1<<20 {
		h.answered++
	}
	if o.NoRequest {
		// Nothing was sent: the budget and the pacing slot it took are
		// given back, so that skipped jobs do not slow the crawl.
		s.stats.Dispatched--
		h.dispatched--
		if h.preferred {
			s.prefSent--
		}
		if s.cfg.GlobalInterval > 0 {
			s.globalNext = s.globalNext.Add(-s.cfg.GlobalInterval)
		}
		h.nextAt = h.nextAt.Add(-h.interval)
		if h.ip != nil && s.cfg.IPInterval > 0 {
			h.ip.nextAt = h.ip.nextAt.Add(-s.cfg.IPInterval)
		}
	}
	defer s.checkBudget()
	if ip := h.ip; ip != nil {
		ip.inflight--
		if len(ip.waiting) > 0 {
			w := ip.waiting
			ip.waiting = nil
			for _, wh := range w {
				wh.ipWait = false
				if wh != h {
					s.fix(wh)
				}
			}
		}
	}
	now := s.cfg.Now()
	switch o.Result {
	case OK, Fatal:
		if o.Result == OK {
			h.fails = 0
			h.throttles = 0
			h.backoff = 0
			h.worked = true
			if h.open {
				h.open, h.reprobes = false, 0
				s.stats.Recovered++
			}
			if s.cfg.Adaptive {
				s.adapt(h, o.Latency)
			}
			if h.interval > h.floor { // additive-ish recovery of the rate
				h.interval -= h.interval / 10
				if h.interval < h.floor {
					h.interval = h.floor
				}
			}
			s.pending--
		} else {
			s.giveUp(it, "error", true)
		}
	case Throttled:
		s.stats.Throttles++
		if o.Park != "" {
			if !h.parked {
				h.parked = true
				s.stats.HostsParked++
				s.dropHost(h, o.Park)
			}
			s.giveUp(it, o.Park, true)
			break
		}
		// One URL refused while the host answers the rest: that URL waits
		// out its own Retry-After (bounded), and the host goes on.
		// Only an URL's first refusal counts towards a burst: the same URL
		// refused again is not the host pushing back harder.
		if it.throttled == 0 && !o.Route {
			copy(h.recentThrottle[1:], h.recentThrottle[:2])
			h.recentThrottle[0] = now
		}
		burst := !o.Route && !h.recentThrottle[2].IsZero() && now.Sub(h.recentThrottle[2]) < 10*time.Second
		if o.OneURL && !burst && !h.parked {
			// A pause longer than an URL is worth waiting for is not cut
			// short: asking again sooner than the server said is rude.
			if it.throttled >= maxItemThrottle || s.exhausted || o.RetryAfter > maxItemWait {
				s.giveUp(it, "throttled", true)
				break
			}
			it.throttled++
			wait := o.RetryAfter
			if wait < time.Second {
				wait = time.Second
			}
			it.notBefore = now.Add(wait)
			heap.Push(&s.delayed, it)
			s.stats.Requeued++
			break
		}
		// Several requests of one burst are usually refused together. Only
		// the first refusal after the previous back-off has expired counts
		// as a new signal; the rest belong to the same event.
		if !now.Before(h.backoffTil) {
			h.backoff *= 2
			if h.backoff < time.Second {
				h.backoff = time.Second
			}
			if h.backoff > time.Minute {
				h.backoff = time.Minute
			}
			h.interval *= 2 // multiplicative decrease of the rate
			if h.interval < 50*time.Millisecond {
				h.interval = 50 * time.Millisecond
			}
			if h.interval > 10*time.Second {
				h.interval = 10 * time.Second
			}
			if o.Block && h.throttles == 0 && h.interval > h.floor {
				// Once per blocking episode: the first back-off after the
				// rate that got the crawl blocked. The later ones of the
				// same episode only wait for the block to end.
				h.floor = h.interval
			}
			wait := h.backoff
			if o.RetryAfter > wait {
				wait = o.RetryAfter
			}
			h.backoffTil = now.Add(wait)
			// A host that answers nothing but refusals, event after event,
			// is not going to be crawled by waiting longer.
			h.throttles++
			if h.throttles >= s.cfg.ParkThrottled && !h.parked {
				h.parked = true
				s.stats.HostsParked++
				s.giveUp(it, "host-throttling", true)
				s.dropHost(h, "host-throttling")
				break
			}
		}
		if h.parked {
			s.giveUp(it, "host-throttling", true)
			break
		}
		if it.throttled < s.cfg.MaxThrottle && !s.exhausted {
			it.throttled++
			s.stats.Requeued++
			s.enqueue(it, true)
		} else {
			s.giveUp(it, "throttled", true)
		}
	case Failed:
		h.fails++
		if s.cfg.Adaptive && h.lim > 1 && h.samples-h.lastAdj >= h.lim {
			// A timeout is the strongest sign of an overloaded host.
			h.lim = (h.lim + 1) / 2
			h.lastAdj = h.samples
			s.stats.SlowedDown++
		}
		if (h.fails >= s.cfg.ParkAfter || it.probe) && !h.parked {
			// The breaker opens. A host that worked earlier in the run may
			// only be resting: its queue is kept and one request tests it
			// after a pause. A host that never answered gets one such test:
			// a name lookup that failed once at the start is not proof that
			// the host does not exist.
			again := h.reprobes < s.cfg.Reprobe && (h.worked || h.reprobes < 1)
			if again && !s.exhausted {
				wait := s.cfg.ReprobeAfter << (2 * uint(h.reprobes))
				h.reprobes++
				h.open, h.openTil = true, now.Add(wait)
				h.fails = 0
				s.stats.Requeued++
				s.enqueue(it, true)
				break
			}
			h.parked, h.open = true, false
			s.stats.HostsParked++
			s.giveUp(it, "host-unreachable", true)
			s.dropHost(h, "host-unreachable")
			break
		}
		if h.open {
			// Left over from before the breaker opened: wait with the rest.
			s.stats.Requeued++
			s.enqueue(it, true)
			break
		}
		if it.tries < s.cfg.Retries && !s.exhausted && !h.parked {
			it.tries++
			s.stats.Requeued++
			wait := 500 * time.Millisecond << uint(it.tries-1)
			if h.fails >= 3 {
				// Failures in a row: the host is in trouble, and all of it
				// waits.
				if t := now.Add(wait); t.After(h.backoffTil) {
					h.backoffTil = t
				}
				s.enqueue(it, true)
				break
			}
			// A failure among answers (a dropped connection, a cut body):
			// this URL waits; the host goes on.
			it.notBefore = now.Add(wait)
			heap.Push(&s.delayed, it)
		} else {
			s.giveUp(it, "error", true)
		}
	}
	s.fix(h)
}

// giveUp ends an item's life. counted says whether it is part of pending.
func (s *Scheduler) giveUp(it *Item, reason string, counted bool) {
	if counted {
		s.pending--
	}
	s.stats.GaveUp[reason]++
	if s.cfg.OnGiveUp != nil {
		s.cfg.OnGiveUp(it, reason)
	}
}

func (s *Scheduler) dropHost(h *host, reason string) {
	for i := range h.buckets {
		b := &h.buckets[i]
		for _, it := range b.items[b.head:] {
			s.giveUp(it, reason, true)
			s.inMem--
		}
		b.items, b.head = nil, 0
		// Items on disk. On cancellation they are only counted: the caller
		// has nothing to do for them, and decoding millions would delay the
		// exit.
		for _, c := range b.chunks {
			if reason == "cancelled" {
				s.pending -= c.count
				s.stats.GaveUp[reason] += int64(c.count)
				s.spill.release(c)
				continue
			}
			encs, err := s.spill.read(c)
			if err != nil {
				s.pending -= c.count
				s.stats.GaveUp["spill-error"] += int64(c.count)
				continue
			}
			s.dropEncoded(h, i, encs, reason)
		}
		if reason == "cancelled" {
			s.pending -= len(b.tail)
			s.stats.GaveUp[reason] += int64(len(b.tail))
		} else {
			s.dropEncoded(h, i, b.tail, reason)
		}
		b.chunks, b.tail = nil, nil
	}
	s.queued -= h.queued
	h.queued = 0
	s.fix(h)
}

func (s *Scheduler) dropEncoded(h *host, prio int, encs [][]byte, reason string) {
	for _, enc := range encs {
		v, err := s.spill.cfg.Decode(enc)
		if err != nil {
			s.pending--
			s.stats.GaveUp["spill-error"]++
			continue
		}
		s.giveUp(&Item{Host: h.key, Prio: prio, V: v}, reason, true)
	}
}

func (s *Scheduler) dropQueued(reason string) {
	for _, h := range s.hosts {
		if h.queued > 0 {
			s.dropHost(h, reason)
		}
	}
}

func (s *Scheduler) giveUpAll(reason string) {
	for len(s.delayed) > 0 {
		s.giveUp(heap.Pop(&s.delayed).(*Item), reason, true)
	}
	s.dropQueued(reason)
	for {
		select {
		case m := <-s.in:
			if m.item != nil && m.outcome == nil {
				s.giveUp(m.item, reason, false)
			}
		default:
			return
		}
	}
}

// An item refused on its own waits at most maxItemWait, at most
// maxItemThrottle times; then it is given up.
var maxItemWait = 15 * time.Second // a variable for tests

const maxItemThrottle = 2

// delayHeap orders delayed items by the time they may run again.
type delayHeap []*Item

func (d delayHeap) Len() int           { return len(d) }
func (d delayHeap) Less(i, j int) bool { return d[i].notBefore.Before(d[j].notBefore) }
func (d delayHeap) Swap(i, j int)      { d[i], d[j] = d[j], d[i] }
func (d *delayHeap) Push(x any)        { *d = append(*d, x.(*Item)) }
func (d *delayHeap) Pop() any {
	old := *d
	it := old[len(old)-1]
	old[len(old)-1] = nil
	*d = old[:len(old)-1]
	return it
}

// releaseDelayed puts the delayed items that are due back in their hosts'
// queues.
func (s *Scheduler) releaseDelayed(now time.Time) {
	for len(s.delayed) > 0 && !s.delayed[0].notBefore.After(now) {
		it := heap.Pop(&s.delayed).(*Item)
		h := s.hostFor(it.Host)
		switch {
		case s.exhausted:
			s.giveUp(it, s.exhaustWhy, true)
		case h.parked:
			s.giveUp(it, "host-parked", true)
		default:
			s.enqueue(it, true)
		}
	}
}

// globalReady is the earliest time the next request may go under the
// global rate: the theoretical arrival time less the allowed burst.
func (s *Scheduler) globalReady() time.Time {
	if s.cfg.GlobalInterval <= 0 {
		return time.Time{}
	}
	return s.globalNext.Add(-time.Duration(s.globalBurst()-1) * s.cfg.GlobalInterval)
}

// globalBurst is how many requests may go back to back under the global
// rate after an idle spell: about one second's worth, between 1 and 4.
func (s *Scheduler) globalBurst() int {
	b := int(time.Second / s.cfg.GlobalInterval)
	return max(1, min(4, b))
}
