package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const blockPage = "<html><body><h1>Access denied</h1><p>Blocked by policy.</p></body></html>"

// A site that blocks the crawler for a moment, answering everything with
// one 403 page: the crawl waits and comes back, lists every page, and lists
// no block page.
func TestBlockPageIsBackedOffFrom(t *testing.T) {
	var mu sync.Mutex
	var served int
	var until time.Time
	var blocked atomic.Int64
	var links strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&links, `<a href="/p/%d">%d</a>`, i, i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		served++
		if served == 25 {
			until = time.Now().Add(1500 * time.Millisecond)
		}
		ban := time.Now().Before(until)
		mu.Unlock()
		if ban {
			blocked.Add(1)
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, blockPage)
			return
		}
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, "<html><body>"+links.String()+"</body></html>")
		case strings.HasPrefix(r.URL.Path, "/p/") && isNumber(strings.TrimPrefix(r.URL.Path, "/p/")):
			fmt.Fprintf(w, "<html><body><p>page %s</p></body></html>", r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false; c.Concurrency = 4; c.PerHostConc = 4 })
	if blocked.Load() == 0 {
		t.Fatal("the test site never blocked")
	}
	pages := 0
	for _, r := range recs {
		if !r.Printable() {
			continue
		}
		if r.Status == http.StatusForbidden {
			t.Errorf("block page listed: %s", r.URL)
		}
		if strings.Contains(r.URL, "/p/") {
			pages++
		}
	}
	if pages != 60 {
		t.Errorf("%d of 60 pages listed after the block", pages)
		for _, r := range recs {
			if strings.Contains(r.URL, "/p/1") {
				t.Logf("%s %s status=%d soft=%v err=%s reason=%s", r.URL, r.Disposition, r.Status, r.Soft404, r.Error, r.Reason)
			}
		}
	}
}

// A site whose forbidden pages share one 403 page, while it goes on serving
// the rest: those are ordinary answers, listed, and nothing is held back.
func TestOrdinary403IsNotABlock(t *testing.T) {
	var links strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&links, `<a href="/open/%d">o</a><a href="/private/%d">p</a>`, i, i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, "<html><body>"+links.String()+"</body></html>")
		case strings.HasPrefix(r.URL.Path, "/private/"):
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, blockPage)
		case strings.HasPrefix(r.URL.Path, "/open/"):
			fmt.Fprintf(w, "<html><body><p>%s</p></body></html>", r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	start := time.Now()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false })
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("crawl took %v: ordinary 403s were backed off from", d)
	}
	n := 0
	for _, r := range recs {
		if strings.Contains(r.URL, "/private/") && r.Status == http.StatusForbidden && r.Printable() {
			n++
		}
	}
	if n != 20 {
		t.Errorf("%d of 20 forbidden pages listed", n)
	}
}
