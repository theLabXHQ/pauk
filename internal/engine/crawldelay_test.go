package engine

import (
	"testing"
	"time"
)

func TestCappedCrawlDelay(t *testing.T) {
	cases := []struct {
		name     string
		cap      time.Duration
		declared time.Duration
		want     time.Duration
	}{
		{"above cap is clamped", 2 * time.Second, 10 * time.Second, 2 * time.Second},
		{"below cap is kept", 2 * time.Second, 500 * time.Millisecond, 500 * time.Millisecond},
		{"equal to cap is kept", 2 * time.Second, 2 * time.Second, 2 * time.Second},
		{"zero cap honours in full", 0, 10 * time.Second, 10 * time.Second},
		{"no declared delay stays zero", 2 * time.Second, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := &Engine{cfg: Config{MaxCrawlDelay: c.cap}}
			if got := e.cappedCrawlDelay(c.declared); got != c.want {
				t.Errorf("cappedCrawlDelay(%v) with cap %v = %v, want %v", c.declared, c.cap, got, c.want)
			}
		})
	}
}
