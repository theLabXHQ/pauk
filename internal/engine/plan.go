package engine

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"runtime"
	"runtime/metrics"
	"strings"

	"github.com/theLabXHQ/pauk/internal/render"
	"github.com/theLabXHQ/pauk/internal/scope"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

func parseSeeds(seeds []string) ([]*url.URL, error) {
	var out []*url.URL
	for _, s := range seeds {
		if !strings.Contains(s, "://") {
			s = "https://" + s
		}
		u, err := urlx.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("seed %q: %w", s, err)
		}
		out = append(out, u)
	}
	return out, nil
}

// BuildScope returns the scope a crawl with this configuration would use.
func BuildScope(cfg Config) (*scope.Scope, error) {
	seeds, err := parseSeeds(cfg.Seeds)
	if err != nil {
		return nil, err
	}
	if len(seeds) == 0 {
		return nil, fmt.Errorf("no seeds")
	}
	if cfg.Scope == "" {
		cfg.Scope = scope.RegistrableDomain
	}
	return scope.New(cfg.Scope, seeds, cfg.Include, cfg.Exclude)
}

// DryRun prints what the crawl would start with: the seeds and how the
// address guard judges them, the files requested for every host, and what
// the browser tier would use. It resolves the seeds' names and sends no
// request.
func (e *Engine) DryRun(ctx context.Context, w io.Writer) error {
	seeds, err := parseSeeds(e.cfg.Seeds)
	if err != nil {
		return err
	}
	sc, err := scope.New(e.cfg.Scope, seeds, e.cfg.Include, e.cfg.Exclude)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "scope: %s\n", e.cfg.Scope)
	fmt.Fprintln(w, "first requests:")
	done := map[string]bool{}
	for _, u := range seeds {
		ok, rule := sc.Decide(u)
		note := ""
		if !ok {
			note = "  (out of scope by rule " + rule + ": would not be requested)"
		}
		addrs, lerr := e.dialer.Lookup(ctx, u.Hostname())
		switch {
		case lerr != nil:
			note += fmt.Sprintf("  (does not resolve: %v)", lerr)
		default:
			blocked := 0
			for _, a := range addrs {
				if e.dialer.Policy.Check(a) != nil {
					blocked++
				}
			}
			if blocked == len(addrs) && len(addrs) > 0 {
				note += fmt.Sprintf("  (resolves to non-public %v: allowed as a seed, on this port only)", addrs)
			}
		}
		fmt.Fprintf(w, "  GET %s%s\n", u, note)
		hk := urlx.HostKey(u)
		if done[hk] {
			continue
		}
		done[hk] = true
		if e.cfg.ObeyRobots {
			fmt.Fprintf(w, "  GET %s/robots.txt  (obeyed)\n", hk)
		}
		if e.cfg.KnownFiles {
			for _, p := range knownFiles {
				fmt.Fprintf(w, "  GET %s%s\n", hk, p)
			}
			if e.cfg.APIDocs {
				for _, p := range apiDocPaths {
					fmt.Fprintf(w, "  GET %s%s\n", hk, p)
				}
			}
		}
	}
	for _, src := range e.cfg.Passive {
		fmt.Fprintf(w, "  archive %s is asked for URLs of the seed hosts (the host names leave this machine)\n", src)
	}
	if n := len(e.cfg.Extra); n > 0 {
		fmt.Fprintf(w, "  %d URLs from --seed-from files\n", n)
	}
	fmt.Fprintf(w, "limits: depth %d, concurrency %d (%d per host), requests %s, time %s\n", e.cfg.MaxDepth, e.cfg.Concurrency, e.cfg.PerHostConc,
		orUnlimited(e.cfg.MaxRequests), orUnlimited(int64(e.cfg.MaxTime.Seconds())))
	switch {
	case e.cfg.SubmitPOST:
		fmt.Fprintln(w, "forms: GET and POST forms are submitted once each (state on the target may change)")
	case e.cfg.SubmitGET:
		fmt.Fprintln(w, "forms: GET forms are submitted once each")
	default:
		fmt.Fprintln(w, "forms: reported, never submitted")
	}
	if len(e.cfg.Headers) > 0 || e.cfg.AuthFlow != nil {
		where := "the target hosts only"
		if e.cfg.CredsEverywhere {
			where = "every in-scope host"
		}
		fmt.Fprintf(w, "credentials: sent to %s\n", where)
	}
	if e.cfg.Render != "off" || e.cfg.AuthFlow != nil {
		p := e.cfg.BrowserPath
		if p == "" {
			if p, err = render.FindBrowser(); err != nil {
				fmt.Fprintf(w, "browser: %v\n", err)
				return nil
			}
		}
		fmt.Fprintf(w, "browser: %s (render %s, %d tabs)\n", p, e.cfg.Render, e.cfg.RenderPages)
	}
	return nil
}

func orUnlimited(n int64) string {
	if n <= 0 {
		return "unlimited"
	}
	return fmt.Sprint(n)
}

// Live is a snapshot of the running crawl's counters.
type Live struct {
	Requests     int64            `json:"requests"`
	Bytes        int64            `json:"bytes"`
	Unique       int              `json:"unique"`
	Duplicates   int64            `json:"duplicates"`
	Rendered     int64            `json:"rendered"`
	Status       map[int]int64    `json:"status"`
	Errors       map[string]int64 `json:"errors"`
	Dispositions map[string]int64 `json:"dispositions"`
	HeapBytes    uint64           `json:"heap_bytes"`
	Goroutines   int              `json:"goroutines"`
	JournalBytes int64            `json:"journal_bytes,omitempty"`
}

// Live returns the counters of the crawl so far. Safe to call at any time.
func (e *Engine) Live() Live {
	l := Live{Requests: e.requests.Load(), Bytes: e.bytes.Load(), Unique: e.seen.Len(), Duplicates: e.dups.Load(),
		Status: map[int]int64{}, Errors: map[string]int64{}, Dispositions: map[string]int64{}, Goroutines: runtime.NumGoroutine()}
	e.cmu.Lock()
	for k, v := range e.status {
		l.Status[k] = v
	}
	for k, v := range e.errs {
		l.Errors[k] = v
	}
	for k, v := range e.disp {
		l.Dispositions[k] = v
	}
	e.cmu.Unlock()
	l.Rendered = e.renderedLive.Load()
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	l.HeapBytes = s[0].Value.Uint64()
	l.JournalBytes, _ = e.jr.Size()
	return l
}
