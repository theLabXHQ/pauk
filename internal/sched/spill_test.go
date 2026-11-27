package sched

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func intSpill(dir string, maxMem int) *SpillConfig {
	return &SpillConfig{
		Dir: dir, MaxMem: maxMem,
		Encode: func(v any) []byte {
			n, ok := v.(int)
			if !ok {
				return nil
			}
			return binary.AppendUvarint(nil, uint64(n))
		},
		Decode: func(b []byte) (any, error) {
			n, k := binary.Uvarint(b)
			if k <= 0 {
				return nil, errors.New("bad")
			}
			return int(n), nil
		},
	}
}

// Nothing is lost or delivered twice across spill and restore, memory stays
// near the cap, each tier of a host keeps its arrival order, and the segment
// files are gone at the end.
func TestSpillLosesNothingAndKeepsOrder(t *testing.T) {
	dir := t.TempDir()
	const hosts, per = 7, 6000
	s := New(Config{PerHostConc: 1, Spill: intSpill(dir, 500)})
	go func() {
		for i := 0; i < per; i++ {
			for h := 0; h < hosts; h++ {
				s.Push(&Item{Host: fmt.Sprint("h", h), Prio: i % 2, V: h*1_000_000 + i})
			}
		}
		s.SeedsDone()
	}()
	var mu sync.Mutex
	got := map[int]int{}
	last := map[string]int{}
	gate := make(chan struct{})
	go func() { time.Sleep(150 * time.Millisecond); close(gate) }()
	st := run(t, s, 4, func(it *Item) Outcome {
		<-gate // let the frontier fill before it drains
		n := it.V.(int)
		mu.Lock()
		got[n]++
		k := fmt.Sprint(it.Host, "/", it.Prio)
		if prev, ok := last[k]; ok && n < prev {
			t.Errorf("%s: %d delivered after %d", k, n, prev)
		}
		last[k] = n
		mu.Unlock()
		return Outcome{Result: OK}
	})
	if len(got) != hosts*per {
		t.Fatalf("delivered %d distinct items, want %d", len(got), hosts*per)
	}
	for n, c := range got {
		if c != 1 {
			t.Fatalf("item %d delivered %d times", n, c)
		}
	}
	if st.Spilled == 0 {
		t.Fatal("nothing was spilled")
	}
	// The cap plus one loaded chunk and one unwritten tail per tier.
	if lim := 500 + hosts*2*2*chunkItems; st.MaxInMemory > lim {
		t.Errorf("held %d items in memory, cap %d", st.MaxInMemory, lim)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Errorf("%d spill files left behind", len(es))
	}
	t.Logf("spilled %d of %d, %d KiB, max in memory %d", st.Spilled, hosts*per, st.SpillBytes>>10, st.MaxInMemory)
}

// Items given up while on disk reach OnGiveUp like those in memory.
func TestSpillBudgetGivesUpItemsOnDisk(t *testing.T) {
	var gave atomic.Int64
	s := New(Config{PerHostConc: 2, MaxRequests: 100, Spill: intSpill(t.TempDir(), 50),
		OnGiveUp: func(it *Item, reason string) {
			if reason == "budget-requests" {
				gave.Add(1)
			}
		}})
	go func() {
		for i := 0; i < 5000; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	gate := make(chan struct{})
	go func() { time.Sleep(100 * time.Millisecond); close(gate) }()
	st := run(t, s, 2, func(it *Item) Outcome { <-gate; return Outcome{Result: OK} })
	if st.Dispatched != 100 || gave.Load() != 4900 {
		t.Errorf("dispatched %d, gave up %d; want 100 and 4900", st.Dispatched, gave.Load())
	}
}

// A payload that cannot be encoded stays in memory and is still delivered.
func TestSpillKeepsUnencodableInMemory(t *testing.T) {
	s := New(Config{PerHostConc: 2, Spill: intSpill(t.TempDir(), 10)})
	go func() {
		for i := 0; i < 1000; i++ {
			s.Push(&Item{Host: "h", V: i})
			if i%100 == 0 {
				s.Push(&Item{Host: "h", V: "str"})
			}
		}
		s.SeedsDone()
	}()
	var strs, ints atomic.Int64
	run(t, s, 2, func(it *Item) Outcome {
		if _, ok := it.V.(string); ok {
			strs.Add(1)
		} else {
			ints.Add(1)
		}
		return Outcome{Result: OK}
	})
	if strs.Load() != 10 || ints.Load() != 1000 {
		t.Errorf("got %d strings and %d ints", strs.Load(), ints.Load())
	}
}

// A directory that cannot be written turns spilling off; the crawl goes on
// in memory.
func TestSpillWriteErrorDegrades(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	s := New(Config{PerHostConc: 2, Spill: intSpill(f.Name()+"/sub", 10)}) // a file is in the way
	go func() {
		for i := 0; i < 2000; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	var n atomic.Int64
	st := run(t, s, 2, func(it *Item) Outcome { n.Add(1); return Outcome{Result: OK} })
	if n.Load()+st.GaveUp["frontier-full"] != 2000 || n.Load() < 40 {
		t.Errorf("delivered %d, refused %d", n.Load(), st.GaveUp["frontier-full"])
	}
}

func TestPerHostBudget(t *testing.T) {
	var gave atomic.Int64
	s := New(Config{PerHostConc: 2, MaxPerHost: 30, OnGiveUp: func(it *Item, reason string) {
		if reason == "budget-host" {
			gave.Add(1)
		}
	}})
	go func() {
		for i := 0; i < 100; i++ {
			s.Push(&Item{Host: "a", V: i})
		}
		for i := 0; i < 10; i++ {
			s.Push(&Item{Host: "b", V: i})
		}
		s.SeedsDone()
	}()
	per := map[string]int{}
	var mu sync.Mutex
	run(t, s, 4, func(it *Item) Outcome {
		mu.Lock()
		per[it.Host]++
		mu.Unlock()
		return Outcome{Result: OK}
	})
	if per["a"] != 30 || per["b"] != 10 || gave.Load() != 70 {
		t.Errorf("a=%d b=%d gave up %d", per["a"], per["b"], gave.Load())
	}
}

// Hosts on one address share its concurrency cap; a host on another address
// is not held back by it.
func TestPerAddressConcurrency(t *testing.T) {
	s := New(Config{PerHostConc: 4, PerIPConc: 3})
	for h := 0; h < 10; h++ {
		s.SetHostAddr(fmt.Sprint("shared", h), "10.0.0.1")
	}
	go func() {
		for i := 0; i < 30; i++ {
			for h := 0; h < 10; h++ {
				s.Push(&Item{Host: fmt.Sprint("shared", h), V: i})
			}
			s.Push(&Item{Host: "other", V: i})
		}
		s.SeedsDone()
	}()
	var cur, peak, other atomic.Int64
	run(t, s, 32, func(it *Item) Outcome {
		if it.Host == "other" {
			other.Add(1)
			return Outcome{Result: OK}
		}
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		cur.Add(-1)
		return Outcome{Result: OK}
	})
	if peak.Load() > 3 {
		t.Errorf("%d requests at once on one address, cap 3", peak.Load())
	}
	if other.Load() != 30 {
		t.Errorf("other host served %d of 30", other.Load())
	}
}

// A host whose answers slow down under load gets fewer concurrent requests;
// when it recovers, the limit climbs back.
func TestAdaptiveConcurrency(t *testing.T) {
	s := New(Config{PerHostConc: 8, Adaptive: true})
	var cur, phase atomic.Int64
	var peakSlow atomic.Int64
	const total = 400
	go func() {
		for i := 0; i < total; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	var done atomic.Int64
	st := run(t, s, 16, func(it *Item) Outcome {
		n := cur.Add(1)
		defer cur.Add(-1)
		d := done.Add(1)
		lat := 20 * time.Millisecond
		switch {
		case d > 40 && d <= 200: // the host is overloaded: latency grows with concurrency
			lat = time.Duration(n) * 200 * time.Millisecond
			if d > 120 {
				phase.Store(1)
				for {
					p := peakSlow.Load()
					if n <= p || peakSlow.CompareAndSwap(p, n) {
						break
					}
				}
			}
		}
		time.Sleep(time.Millisecond)
		return Outcome{Result: OK, Latency: lat}
	})
	if st.SlowedDown == 0 {
		t.Fatal("the limit was never lowered")
	}
	if peakSlow.Load() > 4 {
		t.Errorf("%d concurrent requests late in the slow phase; want the limit lowered", peakSlow.Load())
	}
	if st.SpedUp == 0 {
		t.Error("the limit never recovered")
	}
}

// A host that worked and then fails is tested again after a pause and, when
// it answers, served to the end. A host that never worked is tested once
// more, then given up.
func TestBreakerReprobes(t *testing.T) {
	var gaveUp atomic.Int64
	s := New(Config{PerHostConc: 2, ParkAfter: 3, Retries: 3, ReprobeAfter: 30 * time.Millisecond,
		OnGiveUp: func(it *Item, reason string) { gaveUp.Add(1) }})
	go func() {
		for i := 0; i < 60; i++ {
			s.Push(&Item{Host: "flaky", V: i})
			s.Push(&Item{Host: "dead", V: i})
		}
		s.SeedsDone()
	}()
	var n, ok, fails atomic.Int64
	st := run(t, s, 4, func(it *Item) Outcome {
		if it.Host == "dead" {
			return Outcome{Result: Failed}
		}
		// Down after the 10th request, for four attempts: three open the
		// breaker (a fourth may already be in flight), so the first or the
		// second of its two tests finds the host back.
		if k := n.Add(1); k > 10 && fails.Add(1) <= 4 {
			return Outcome{Result: Failed}
		}
		ok.Add(1)
		return Outcome{Result: OK}
	})
	if ok.Load() != 60 {
		t.Errorf("flaky host: %d of 60 served", ok.Load())
	}
	// The breaker closes on the first success after it opened: usually its
	// own test request, sometimes a request that was already in flight.
	if st.Recovered != 1 {
		t.Errorf("recovered %d, reprobes %d", st.Recovered, st.Reprobes)
	}
	if st.HostsParked != 1 || gaveUp.Load() != 60 {
		t.Errorf("parked %d hosts, gave up %d items; want 1 and 60", st.HostsParked, gaveUp.Load())
	}
}

func TestLimitAndExhaust(t *testing.T) {
	s := New(Config{PerHostConc: 8})
	s.SetLimit(2)
	go func() {
		for i := 0; i < 200; i++ {
			s.Push(&Item{Host: fmt.Sprint("h", i%10), V: i})
		}
		s.SeedsDone()
	}()
	var cur, peak, n atomic.Int64
	st := run(t, s, 16, func(it *Item) Outcome {
		c := cur.Add(1)
		for {
			p := peak.Load()
			if c <= p || peak.CompareAndSwap(p, c) {
				break
			}
		}
		time.Sleep(200 * time.Microsecond)
		cur.Add(-1)
		if n.Add(1) == 50 {
			s.Exhaust("budget-bytes")
		}
		return Outcome{Result: OK}
	})
	if peak.Load() > 2 {
		t.Errorf("%d in flight, limit 2", peak.Load())
	}
	if st.GaveUp["budget-bytes"] == 0 || st.Dispatched+st.GaveUp["budget-bytes"] != 200 {
		t.Errorf("dispatched %d, gave up %v", st.Dispatched, st.GaveUp)
	}
}

// One URL that answers 503 with Retry-After does not stall the host: the
// others are served at once; that URL waits its pause twice and is given
// up, or at once when the pause is longer than an URL is worth.
func TestOneRefusedURLDoesNotStallTheHost(t *testing.T) {
	defer func(d time.Duration) { maxItemWait = d }(maxItemWait)
	maxItemWait = 300 * time.Millisecond
	var gave atomic.Int64
	s := New(Config{PerHostConc: 2, OnGiveUp: func(it *Item, reason string) {
		if reason == "throttled" {
			gave.Add(1)
		}
	}})
	go func() {
		s.Push(&Item{Host: "h", V: "broken"})
		for i := 0; i < 40; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	start := time.Now()
	var others atomic.Int64
	var lastOther atomic.Int64
	run(t, s, 4, func(it *Item) Outcome {
		if it.V == "broken" {
			return Outcome{Result: Throttled, RetryAfter: 200 * time.Millisecond, OneURL: true}
		}
		others.Add(1)
		lastOther.Store(int64(time.Since(start)))
		return Outcome{Result: OK}
	})
	if others.Load() != 40 {
		t.Fatalf("%d of 40 served", others.Load())
	}
	if d := time.Duration(lastOther.Load()); d > 2*time.Second {
		t.Errorf("the other URLs waited %v behind the refused one", d)
	}
	if gave.Load() != 1 {
		t.Errorf("the refused URL was given up %d times, want 1", gave.Load())
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the crawl took %v", d)
	}
}

func TestLongPauseForOneURLIsNotWaited(t *testing.T) {
	var gave atomic.Int64
	s := New(Config{PerHostConc: 2, OnGiveUp: func(it *Item, reason string) {
		if reason == "throttled" {
			gave.Add(1)
		}
	}})
	go func() {
		s.Push(&Item{Host: "h", V: "broken"})
		for i := 0; i < 10; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	start := time.Now()
	tries := atomic.Int64{}
	run(t, s, 2, func(it *Item) Outcome {
		if it.V == "broken" {
			tries.Add(1)
			return Outcome{Result: Throttled, RetryAfter: 2 * time.Minute, OneURL: true}
		}
		return Outcome{Result: OK}
	})
	if d := time.Since(start); d > 2*time.Second || tries.Load() != 1 || gave.Load() != 1 {
		t.Errorf("took %v, %d tries, given up %d times", d, tries.Load(), gave.Load())
	}
}

// Jobs that end without a request give their share of the request budget
// back, so the budget buys that many requests.
func TestJobsWithoutRequestDoNotSpendTheBudget(t *testing.T) {
	s := New(Config{PerHostConc: 4, MaxRequests: 20})
	go func() {
		for i := 0; i < 100; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	var sent atomic.Int64
	run(t, s, 4, func(it *Item) Outcome {
		if it.V.(int)%2 == 0 {
			return Outcome{Result: OK, NoRequest: true}
		}
		sent.Add(1)
		return Outcome{Result: OK}
	})
	if sent.Load() != 20 {
		t.Errorf("%d requests made under a budget of 20", sent.Load())
	}
}

// Under a global rate, jobs that end without a request do not take a slot.
func TestJobsWithoutRequestDoNotSpendTheRate(t *testing.T) {
	s := New(Config{PerHostConc: 4, GlobalInterval: 50 * time.Millisecond})
	go func() {
		for i := 0; i < 40; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	start := time.Now()
	run(t, s, 4, func(it *Item) Outcome {
		return Outcome{Result: OK, NoRequest: it.V.(int)%4 != 0}
	})
	// 10 real requests at 50 ms: about 0.5 s; all 40 paced would be 2 s.
	if d := time.Since(start); d > 1300*time.Millisecond {
		t.Errorf("took %v", d)
	}
}

// The global rate holds on average: over any long window no more than the
// rate plus the burst go out, and slow answers do not cost throughput.
func TestGlobalRateIsAnAverage(t *testing.T) {
	s := New(Config{PerHostConc: 2, GlobalInterval: 100 * time.Millisecond}) // 10/s
	go func() {
		for i := 0; i < 400; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	var mu sync.Mutex
	var at []time.Time
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range s.Jobs() {
				mu.Lock()
				at = append(at, time.Now())
				mu.Unlock()
				// answers between 50 and 250 ms
				time.Sleep(time.Duration(50+rand.IntN(200)) * time.Millisecond)
				s.Done(it, Outcome{Result: OK})
			}
		}()
	}
	s.Run(ctx)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	// Two at a time with a mean answer of 150 ms could do 13/s; the rate
	// allows 10/s. In 3 s that is at most 30 + the burst of 4.
	if len(at) > 34 {
		t.Errorf("%d requests in 3 s at 10/s", len(at))
	}
	if len(at) < 26 {
		t.Errorf("only %d requests in 3 s at 10/s", len(at))
	}
	// With a burst of 4, any 8 consecutive requests span at least 4
	// intervals.
	for i := 7; i < len(at); i++ {
		if d := at[i].Sub(at[i-7]); d < 390*time.Millisecond {
			t.Errorf("eight requests within %v", d)
			break
		}
	}
}

// A host whose first answers fail (a name lookup that failed for a moment)
// is tried again after a pause instead of being given up at once.
func TestHostThatFailsAtFirstIsTriedAgain(t *testing.T) {
	s := New(Config{PerHostConc: 1, ParkAfter: 3, Retries: 3, ReprobeAfter: 30 * time.Millisecond})
	go func() {
		for i := 0; i < 20; i++ {
			s.Push(&Item{Host: "late", V: i})
		}
		s.SeedsDone()
	}()
	start := time.Now()
	var n, ok atomic.Int64
	st := run(t, s, 2, func(it *Item) Outcome {
		if n.Add(1) <= 3 || time.Since(start) < 25*time.Millisecond {
			return Outcome{Result: Failed}
		}
		ok.Add(1)
		return Outcome{Result: OK}
	})
	if ok.Load() != 20 || st.HostsParked != 0 {
		t.Errorf("served %d of 20, parked %d hosts", ok.Load(), st.HostsParked)
	}
}

// A job that fails while its host's breaker is open, after the crawl ran
// out of budget, is given up: it used to go back to a queue that nothing
// would ever serve or drop, and the crawl never ended.
func TestFailureAfterExhaustionEndsTheCrawl(t *testing.T) {
	s := New(Config{PerHostConc: 4, ParkAfter: 2, Retries: 0, ReprobeAfter: time.Hour})
	go func() {
		for i := 0; i < 4; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	st := run(t, s, 4, func(it *Item) Outcome {
		switch it.V.(int) {
		case 0, 1: // open the breaker once all four are out
			time.Sleep(50 * time.Millisecond)
			return Outcome{Result: Failed}
		case 2:
			time.Sleep(200 * time.Millisecond)
			s.Exhaust("budget-bytes")
			return Outcome{Result: Failed}
		}
		time.Sleep(300 * time.Millisecond)
		return Outcome{Result: OK}
	})
	if st.GaveUp["budget-bytes"] < 2 {
		t.Errorf("gave up %v", st.GaveUp)
	}
}

// --max-requests-per-host covers retries: a request asked again after a
// failure is one more request to the host.
func TestPerHostBudgetCoversRetries(t *testing.T) {
	s := New(Config{PerHostConc: 4, MaxPerHost: 4, Retries: 2, ParkAfter: 100})
	go func() {
		for i := 0; i < 4; i++ {
			s.Push(&Item{Host: "a", V: i})
		}
		s.SeedsDone()
	}()
	var n atomic.Int64
	st := run(t, s, 4, func(it *Item) Outcome {
		n.Add(1)
		if it.tries == 0 {
			return Outcome{Result: Failed}
		}
		return Outcome{Result: OK}
	})
	if n.Load() > 4 {
		t.Errorf("%d requests to a host with a budget of 4 (gave up %v)", n.Load(), st.GaveUp)
	}
}

// A failed request waiting to be asked again when the budget runs out is
// given up when its wait ends; that was the last of the work, and the crawl
// must end then, not wait for something else to happen.
func TestRetryWaitingWhenTheBudgetEndsEndsTheCrawl(t *testing.T) {
	s := New(Config{PerHostConc: 2, Retries: 1, ParkAfter: 100})
	go func() {
		s.Push(&Item{Host: "a", V: 0})
		s.Push(&Item{Host: "b", V: 1})
		s.SeedsDone()
	}()
	st := run(t, s, 2, func(it *Item) Outcome {
		if it.V.(int) == 0 {
			return Outcome{Result: Failed} // waits 500 ms to be asked again
		}
		time.Sleep(100 * time.Millisecond)
		s.Exhaust("budget-bytes")
		return Outcome{Result: OK}
	})
	if st.GaveUp["budget-bytes"] != 1 {
		t.Errorf("gave up %v", st.GaveUp)
	}
}

// Under a request budget the host the user named gets most of it, though
// the domain has many other hosts with work queued.
func TestPreferredHostsGetMostOfTheBudget(t *testing.T) {
	// Paced by the global rate, as a crawl under a budget is.
	s := New(Config{PerHostConc: 2, MaxRequests: 100, GlobalInterval: 2 * time.Millisecond,
		Preferred: func(h string) bool { return h == "seed" }})
	go func() {
		for i := 0; i < 200; i++ {
			s.Push(&Item{Host: "seed", V: i})
		}
		for i := 0; i < 50; i++ {
			for j := 0; j < 10; j++ {
				s.Push(&Item{Host: fmt.Sprint("other", i), V: j})
			}
		}
		s.SeedsDone()
	}()
	var mu sync.Mutex
	per := map[string]int{}
	run(t, s, 4, func(it *Item) Outcome {
		mu.Lock()
		per[it.Host]++
		mu.Unlock()
		return Outcome{Result: OK}
	})
	others := 0
	for h, n := range per {
		if h != "seed" {
			others += n
		}
	}
	// The guarantee is that the preferred (seed) host gets most of the budget:
	// without this it would get ~3 of 100, the budget split across all hosts.
	// Whether the ~5% remainder actually reaches other hosts depends on their
	// being ready at the moments the preferred cap yields a slot, which is
	// timing- and machine-dependent, so we assert only the guarantee.
	if per["seed"] < 90 {
		t.Errorf("seed host %d of 100 requests, others %d; preferred host should get most of the budget (>=90)", per["seed"], others)
	}
}

// A host made preferred after it was met (the place a seed redirected to,
// www.prestashop.com to prestashop.com) gets the preferred share from then.
func TestPreferLater(t *testing.T) {
	s := New(Config{PerHostConc: 2, MaxRequests: 100, GlobalInterval: 2 * time.Millisecond,
		Preferred: func(h string) bool { return h == "seed" }})
	go func() {
		s.Push(&Item{Host: "moved", V: -1}) // met first, not yet preferred
		s.Prefer("moved")
		for i := 0; i < 200; i++ {
			s.Push(&Item{Host: "moved", V: i})
		}
		for i := 0; i < 50; i++ {
			for j := 0; j < 10; j++ {
				s.Push(&Item{Host: fmt.Sprint("other", i), V: j})
			}
		}
		s.SeedsDone()
	}()
	var mu sync.Mutex
	per := map[string]int{}
	run(t, s, 4, func(it *Item) Outcome {
		mu.Lock()
		per[it.Host]++
		mu.Unlock()
		return Outcome{Result: OK}
	})
	if per["moved"] < 90 {
		t.Errorf("the host preferred later got %d of 100 requests; want about 95", per["moved"])
	}
}

// A host whose pages are slower than its first ones, whatever the load,
// is not held at one request at a time: the cut does not make it faster,
// so the limit is given back.
func TestAdaptiveIgnoresLoadFreeSlowness(t *testing.T) {
	s := New(Config{PerHostConc: 2, Adaptive: true})
	var cur, late, lateTwo atomic.Int64
	const total = 300
	go func() {
		for i := 0; i < total; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	var done atomic.Int64
	run(t, s, 4, func(it *Item) Outcome {
		n := cur.Add(1)
		defer cur.Add(-1)
		d := done.Add(1)
		lat := 50 * time.Millisecond
		if d > 8 {
			lat = 900 * time.Millisecond // the same at any load
		}
		if d > 200 {
			late.Add(1)
			if n >= 2 {
				lateTwo.Add(1)
			}
		}
		time.Sleep(200 * time.Microsecond)
		return Outcome{Result: OK, Latency: lat}
	})
	if lateTwo.Load()*3 < late.Load() {
		t.Errorf("late in the run only %d of %d requests had company; the limit stayed cut", lateTwo.Load(), late.Load())
	}
}
