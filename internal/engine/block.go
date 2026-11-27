package engine

import (
	"context"
	"hash/fnv"
	"net/http"
	"net/url"
	"sync"

	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Blocks. A web application firewall that decides the crawler is a threat
// answers everything, for a while, with one page: usually a 403, with no
// Retry-After. Recorded as answers, those 403s would be listed and the
// links behind them lost. The first time a host that has answered 2xx gives
// a 403 with a body not seen before, one URL of that host that did answer
// 2xx is asked again. If it now gets the same page, the host is blocking
// the crawler: that page is remembered as the host's block page, and every
// answer with it is a refusal, backed off from like a 429. If not, the page
// is an ordinary 403 and is never checked again.

type blockState struct {
	// chk is held while one check runs (a request to the reference URL), so
	// that a burst of 403s makes one check and each waits for its verdict;
	// mu guards the fields and is never held across a request, so that the
	// answers of the host's other requests (noteAnswer) do not wait on it.
	chk       sync.Mutex
	mu        sync.Mutex
	okURL     string // a URL of the host that answered 2xx
	robotsURL string // the host's robots.txt, when it answered 2xx (a bot-facing file a wall often leaves open)
	block     uint64 // the host's block page, once confirmed
	legit     map[uint64]bool
	checks    int
	// Bot challenges of a host that answered before; see scopedChallenge.
	chals, chalChecks int
	chalScoped        bool // the last check found the challenge on some paths only
	oks               int  // 2xx answers of the host (noteAnswer)
	oksAtChal         int  // oks when the first challenge came
	// unlimited: a 2xx answer of the host carried no rate-limit header; see
	// routeLimited.
	unlimited bool
}

// maxBlockChecks bounds the checks per host: a host with many distinct 403
// pages is not asked again and again.
const maxBlockChecks = 8

func (e *Engine) blockFor(host string) *blockState {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.blocks[host]
	if b == nil {
		b = &blockState{legit: map[uint64]bool{}}
		e.blocks[host] = b
	}
	return b
}

// noteAnswer records a 2xx answer as the host's reference URL.
func (e *Engine) noteAnswer(u *url.URL, resp *fetch.Response) {
	if resp.Status < 200 || resp.Status >= 300 || u.RawQuery != "" || len(resp.Body) == 0 {
		return
	}
	b := e.blockFor(urlx.HostKey(u))
	b.mu.Lock()
	if b.okURL == "" {
		b.okURL = u.String()
	}
	b.oks++
	if !b.unlimited && !hasRateLimit(resp.Header) {
		b.unlimited = true
	}
	b.mu.Unlock()
}

// hasRateLimit reports whether h states a rate limit: the X-RateLimit-*
// headers most frameworks send, or the RateLimit fields of the IETF draft.
func hasRateLimit(h http.Header) bool {
	return h.Get("X-RateLimit-Limit") != "" || h.Get("RateLimit-Limit") != "" || h.Get("RateLimit-Policy") != "" || h.Get("RateLimit") != ""
}

// routeLimited reports whether a 429 for u comes from a limit on its route
// alone: the refusal states a limit while the host's ordinary answers state
// none. demo.bookstackapp.com allows 4 book exports a minute
// (X-RateLimit-Limit: 4 on /books/<book>/export/zip) and nothing else;
// waiting out each export's minute on the whole host had left 130 of 400
// requests done in ten minutes.
func (e *Engine) routeLimited(u *url.URL, resp *fetch.Response) bool {
	if !hasRateLimit(resp.Header) {
		return false
	}
	b := e.blockFor(urlx.HostKey(u))
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unlimited
}

// blocked reports whether resp is the host's block page, checking a 403 of
// a kind not seen before against the host's reference URL.
func (e *Engine) blocked(ctx context.Context, j *job, resp *fetch.Response) bool {
	if resp.Status != http.StatusForbidden || len(resp.Body) == 0 {
		return false
	}
	h := fnv.New64a()
	h.Write(resp.Body)
	sum := h.Sum64()
	b := e.blockFor(urlx.HostKey(j.u))
	b.chk.Lock()
	defer b.chk.Unlock()
	b.mu.Lock()
	switch {
	case b.block == sum:
		b.mu.Unlock()
		return true
	case b.legit[sum] || b.okURL == "" || b.okURL == j.u.String() || b.checks >= maxBlockChecks:
		b.mu.Unlock()
		return false
	}
	b.checks++
	okURL := b.okURL
	b.mu.Unlock()
	ref, err := urlx.Parse(okURL)
	if err != nil {
		return false
	}
	level := fetch.PlainHeaders
	if e.credsFor(ctx, ref) {
		level = fetch.AllHeaders
	}
	again, err := e.client.Do(ctx, http.MethodGet, ref, level)
	e.requests.Add(1)
	legit := err != nil || again.Status != http.StatusForbidden
	if !legit {
		h.Reset()
		h.Write(again.Body)
		legit = h.Sum64() != sum
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if legit {
		b.legit[sum] = true
		return false
	}
	b.block = sum
	e.cfg.Logf("%s answers with one 403 page, also where it answered before: it is blocking the crawl; backing off", urlx.HostKey(j.u))
	return true
}

// blockOutcome is what a request answered with the block page comes to.
func blockOutcome(j *job) sched.Outcome {
	j.err = "blocked by the site (403 block page)"
	return sched.Outcome{Result: sched.Throttled, Block: true}
}
