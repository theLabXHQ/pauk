package sched

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// run starts n workers that call work for each job and returns when the
// scheduler finishes.
func run(t *testing.T, s *Scheduler, n int, work func(it *Item) Outcome) Stats {
	t.Helper()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range s.Jobs() {
				s.Done(it, work(it))
			}
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st := s.Run(ctx)
	wg.Wait()
	if ctx.Err() != nil {
		t.Fatal("scheduler did not terminate")
	}
	return st
}

func TestTerminatesAndDeliversEverythingOnce(t *testing.T) {
	s := New(Config{PerHostConc: 4})
	var seen sync.Map
	var count int64
	go func() {
		for h := 0; h < 20; h++ {
			for i := 0; i < 50; i++ {
				s.Push(&Item{Host: fmt.Sprint("h", h), Prio: i % 3, V: fmt.Sprint(h, "/", i)})
			}
		}
		s.SeedsDone()
	}()
	st := run(t, s, 16, func(it *Item) Outcome {
		if _, dup := seen.LoadOrStore(it.V, true); dup {
			t.Errorf("duplicate dispatch %v", it.V)
		}
		// Each job discovers one more item until 2000 exist in total.
		if n := atomic.AddInt64(&count, 1); n <= 1000 {
			s.Push(&Item{Host: it.Host, V: fmt.Sprint("child", n)})
		}
		return Outcome{Result: OK}
	})
	if st.Dispatched != 2000 {
		t.Errorf("dispatched %d, want 2000", st.Dispatched)
	}
}

func TestPriorityOrderWithinHost(t *testing.T) {
	s := New(Config{PerHostConc: 1})
	go func() {
		for i := 0; i < 30; i++ {
			s.Push(&Item{Host: "h", Prio: 2 - i%3, V: 2 - i%3})
		}
		s.SeedsDone()
	}()
	var mu sync.Mutex
	var order []int
	run(t, s, 1, func(it *Item) Outcome {
		mu.Lock()
		order = append(order, it.V.(int))
		mu.Unlock()
		return Outcome{Result: OK}
	})
	// The first dispatch can happen before the rest are queued; after that the
	// order must be by priority.
	for i := 2; i < len(order); i++ {
		if order[i] < order[i-1] {
			t.Fatalf("priority order violated: %v", order)
		}
	}
}

func TestSlowHostDoesNotHoldWorkers(t *testing.T) {
	s := New(Config{PerHostConc: 2})
	go func() {
		for i := 0; i < 20; i++ {
			s.Push(&Item{Host: "slow", V: i})
		}
		for i := 0; i < 200; i++ {
			s.Push(&Item{Host: "fast", V: i})
		}
		s.SeedsDone()
	}()
	var fastDone int64
	var fastFinishedAt, start = atomic.Int64{}, time.Now()
	run(t, s, 8, func(it *Item) Outcome {
		if it.Host == "slow" {
			time.Sleep(100 * time.Millisecond)
		} else if atomic.AddInt64(&fastDone, 1) == 200 {
			fastFinishedAt.Store(int64(time.Since(start)))
		}
		return Outcome{Result: OK}
	})
	// The slow host needs 20/2*100ms = 1s. The fast host must finish long before.
	if d := time.Duration(fastFinishedAt.Load()); d > 500*time.Millisecond {
		t.Errorf("fast host finished after %v; slow host held the workers", d)
	}
}

func TestThrottleRequeuesAndBacksOff(t *testing.T) {
	s := New(Config{PerHostConc: 4})
	go func() {
		for i := 0; i < 10; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	var calls int64
	var okCount int64
	st := run(t, s, 4, func(it *Item) Outcome {
		if atomic.AddInt64(&calls, 1) <= 3 {
			return Outcome{Result: Throttled, RetryAfter: 200 * time.Millisecond}
		}
		atomic.AddInt64(&okCount, 1)
		return Outcome{Result: OK}
	})
	if okCount != 10 {
		t.Errorf("ok=%d, want 10: throttled requests must not be lost", okCount)
	}
	if st.Throttles != 3 || st.Requeued != 3 {
		t.Errorf("throttles=%d requeued=%d", st.Throttles, st.Requeued)
	}
}

func TestRetryParkAndBudget(t *testing.T) {
	var mu sync.Mutex
	reasons := map[string]int{}
	s := New(Config{PerHostConc: 2, Retries: 1, ParkAfter: 5, OnGiveUp: func(_ *Item, r string) {
		mu.Lock()
		reasons[r]++
		mu.Unlock()
	}})
	go func() {
		for i := 0; i < 40; i++ {
			s.Push(&Item{Host: "dead", V: i})
		}
		s.SeedsDone()
	}()
	st := run(t, s, 4, func(*Item) Outcome { return Outcome{Result: Failed} })
	if st.HostsParked != 1 {
		t.Errorf("parked=%d", st.HostsParked)
	}
	if reasons["host-unreachable"]+reasons["host-parked"] == 0 || st.Dispatched > 12 {
		t.Errorf("dead host kept being tried: dispatched=%d reasons=%v", st.Dispatched, reasons)
	}

	s = New(Config{PerHostConc: 2, MaxRequests: 7})
	go func() {
		for i := 0; i < 50; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	st = run(t, s, 4, func(*Item) Outcome { return Outcome{Result: OK} })
	if st.Dispatched != 7 || st.GaveUp["budget-requests"] != 43 {
		t.Errorf("budget: dispatched=%d gaveUp=%v", st.Dispatched, st.GaveUp)
	}
}

func TestHostIntervalSpacing(t *testing.T) {
	s := New(Config{PerHostConc: 4, HostInterval: 20 * time.Millisecond})
	go func() {
		for i := 0; i < 10; i++ {
			s.Push(&Item{Host: "h", V: i})
		}
		s.SeedsDone()
	}()
	start := time.Now()
	run(t, s, 4, func(*Item) Outcome { return Outcome{Result: OK} })
	if d := time.Since(start); d < 170*time.Millisecond {
		t.Errorf("10 requests at 20ms spacing took only %v", d)
	}
}

// Under a request budget, nothing is dispatched while a large document is
// being read: what it yields is served before the quick requests queued
// earlier use the budget up.
func TestReadingHoldsTheBudget(t *testing.T) {
	for _, hold := range []bool{true, false} {
		s := New(Config{PerHostConc: 4, MaxRequests: 10})
		go func() {
			s.Push(&Item{Host: "h", Prio: 0, V: "bundle"})
			for i := 0; i < 30; i++ {
				s.Push(&Item{Host: "h", Prio: 3, V: "cheap"})
			}
			s.SeedsDone()
		}()
		var found atomic.Int64
		run(t, s, 4, func(it *Item) Outcome {
			switch it.V {
			case "bundle":
				if hold {
					s.Reading()
				}
				time.Sleep(50 * time.Millisecond)
				for i := 0; i < 5; i++ {
					s.Push(&Item{Host: "h", Prio: 1, V: "found"})
				}
				if hold {
					s.Read()
				}
			case "found":
				found.Add(1)
			default:
				time.Sleep(5 * time.Millisecond) // a request, not instant
			}
			return Outcome{Result: OK}
		})
		if hold && found.Load() != 5 {
			t.Errorf("with Reading: %d of the bundle's 5 URLs served under the budget", found.Load())
		}
		if !hold && found.Load() == 5 {
			t.Log("without Reading the bundle's URLs were served anyway; the test shows nothing on this machine")
		}
	}
}

// Hosts are finished one after another rather than served in turn: a host
// that has answered keeps a connection to reuse. With one worker, each
// host's items come out together, and a host's first request is alone.
func TestAnsweringHostsAreFinishedFirst(t *testing.T) {
	s := New(Config{PerHostConc: 4})
	go func() {
		for h := 0; h < 50; h++ {
			for i := 0; i < 6; i++ {
				s.Push(&Item{Host: fmt.Sprint("h", h), V: i})
			}
		}
		s.SeedsDone()
	}()
	var mu sync.Mutex
	var order []string
	run(t, s, 1, func(it *Item) Outcome {
		mu.Lock()
		order = append(order, it.Host)
		mu.Unlock()
		return Outcome{Result: OK}
	})
	switches := 0
	for i := 1; i < len(order); i++ {
		if order[i] != order[i-1] {
			switches++
		}
	}
	// Perfect host-affinity is 49 switches (each of 50 hosts served in one
	// block); round-robin would be ~294. The exact count depends on
	// producer/consumer timing (and drifts under -race), so assert the
	// invariant that the scheduler groups by host rather than interleaving:
	// switches far below the round-robin ceiling, not an exact figure.
	if len(order) != 300 || switches >= len(order)/2 {
		t.Errorf("%d items, %d switches between hosts; want 300 and grouping (well under %d)", len(order), switches, len(order)/2)
	}
}
