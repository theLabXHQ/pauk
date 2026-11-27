package engine

import (
	"context"
	"net/http"
	"strings"

	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Bot challenges. A site behind a bot-management service may answer a
// client it does not trust with a challenge: a small page whose script, or
// a CAPTCHA, a browser must pass before the site answers. PAUK does not
// solve challenges: passing them on purpose is evasion, which it has no
// part in. It recognises them, lists none of them as pages of the site,
// and says so. A host that answered before and then challenges (a rate
// rule) is backed off from like a block, since such challenges end; a host
// that challenges from the first request is given up at once, since waiting
// does not end it — unless its robots.txt answered, which means the
// bot-facing files and the sitemaps they name may be open even behind the
// wall, so those are still fetched and the walled HTML pages are listed as
// challenged. None of this passes a challenge.

// strongChallenge are markers of a challenge page in any answer.
var strongChallenge = [][]byte{[]byte("<title>just a moment"), []byte("<title>attention required"),
	[]byte("_incapsula_resource"), []byte("captcha-delivery.com"), []byte("px-captcha"), []byte("awswafintegration"),
	// The proof-of-work walls of Anubis and go-away, which sr.ht put in
	// front of its pages during one run (418 "Checking you are not a bot",
	// 98 of 400 requests).
	[]byte("<title>checking you are not a bot"), []byte("<title>vercel security checkpoint"), []byte("/.within.website/x/cmd/anubis/"), []byte("go-away/cmd/go-away/")}

// weakChallenge are markers that count only in a refusal (403, 418, 429, 503):
// a site's own pages may load a challenge script or a CAPTCHA widget. The
// refusals of a bot-management edge count too, though they ask nothing:
// Akamai's "Access Denied", whose reference points at errors.edgesuite.net
// (www.homedepot.com refused every request so, each body naming its URL),
// and an identity check (www.ticketmaster.com).
var weakChallenge = [][]byte{[]byte("checking your browser"), []byte("checking if the site connection is secure"),
	[]byte("enable javascript and cookies"), []byte("verify you are human"), []byte("are you a robot"),
	[]byte("/cdn-cgi/challenge-platform/"), []byte("cf-chl-"), []byte("captcha"),
	[]byte("errors.edgesuite.net"), []byte("errors&#46;edgesuite&#46;net"), []byte("identity verified"),
	// Kasada's interstitial, sent with 429 (www.realtor.com); its client
	// also runs on ordinary pages (www.nike.com), so only in a refusal.
	[]byte("kpsdk.start=")}

// isChallenge reports whether resp is a bot challenge. It runs on every
// answer, so it reads at most the first 16 KB of a page (64 KB of a
// refusal) and copies nothing.
func isChallenge(resp *fetch.Response) bool {
	if strings.EqualFold(resp.Header.Get("Cf-Mitigated"), "challenge") ||
		// Vercel's Security Checkpoint: 429 "We're verifying your browser"
		// (www.bombas.com), which PAUK had waited out as a rate limit.
		strings.EqualFold(resp.Header.Get("X-Vercel-Mitigated"), "challenge") {
		return true
	}
	refusal := resp.Status == http.StatusForbidden || resp.Status == http.StatusTooManyRequests || resp.Status == http.StatusServiceUnavailable ||
		resp.Status == http.StatusTeapot // go-away's answer to a client it checks
	limit := 16 << 10
	if refusal {
		limit = 64 << 10
	}
	if len(resp.Body) == 0 || len(resp.Body) > limit || !strings.Contains(resp.ContentType, "html") {
		return false
	}
	for _, m := range strongChallenge {
		if containsFold(resp.Body, m) {
			return true
		}
	}
	if !refusal {
		return false
	}
	for _, m := range weakChallenge {
		if containsFold(resp.Body, m) {
			return true
		}
	}
	return false
}

// containsFold reports whether b contains the lower-case ASCII marker m,
// ignoring the case of b.
func containsFold(b, m []byte) bool {
	if len(m) == 0 {
		return true
	}
	c0, c1 := m[0], m[0]
	if c0 >= 'a' && c0 <= 'z' {
		c1 = c0 - 'a' + 'A'
	}
	for i := 0; i+len(m) <= len(b); i++ {
		if b[i] != c0 && b[i] != c1 {
			continue
		}
		j := 1
		for ; j < len(m); j++ {
			x := b[i+j]
			if x >= 'A' && x <= 'Z' {
				x += 'a' - 'A'
			}
			if x != m[j] {
				break
			}
		}
		if j == len(m) {
			return true
		}
	}
	return false
}

// challengeOutcome is what a challenged request comes to.
func (e *Engine) challengeOutcome(ctx context.Context, j *job) sched.Outcome {
	host := urlx.HostKey(j.u)
	b := e.blockFor(host)
	b.mu.Lock()
	answered := b.okURL != ""
	// A host whose robots.txt answered has a bot-facing file, and the
	// sitemaps it names, that a wall often leaves open even when it
	// challenges the HTML pages. That is enough to treat the challenge as
	// covering some paths only, so the open resources are still fetched,
	// without waiting for an HTML page to answer first.
	probeOpen := answered || b.robotsURL != ""
	b.mu.Unlock()
	j.err = "bot challenge (not solved)"
	if probeOpen && e.scopedChallenge(ctx, j, b) {
		// Some paths behind a wall, the rest open: a MediaWiki site may put
		// Anubis in front of index.php?title=Special:… only. Backing off from
		// the whole host for those would spend the budget on other hosts while
		// the open paths go uncrawled. The URL is listed as challenged; the
		// host goes on.
		if e.strs.Add("chal-path|" + host) {
			e.cfg.Logf("%s answers some pages with a bot challenge (%s) and others without; those pages are skipped (PAUK does not solve challenges)", host, j.u.String())
		}
		r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
		r.Disposition, r.Reason, r.Error = output.Error, "bot-challenge", j.err
		e.memberDone(j, r, 0)
		return sched.Outcome{Result: sched.OK}
	}
	if answered {
		if e.strs.Add("chal-rate|" + host) {
			e.cfg.Logf("%s now answers with a bot challenge; backing off and asking again more slowly (PAUK does not solve challenges)", host)
		}
		return sched.Outcome{Result: sched.Throttled, Block: true}
	}
	if e.strs.Add("chal|" + host) {
		e.cfg.Logf("%s answers with a bot challenge or a bot-management refusal from the first request; PAUK does not solve challenges, so the host is given up. "+
			"With permission, crawl it with a session that passed the challenge (-H 'Cookie: ...') or from an allowlisted address", host)
	}
	return sched.Outcome{Result: sched.Throttled, Park: "bot-challenge"}
}

// scopedChallenge reports whether a challenge on j, from a host that has
// answered before, covers only some of its paths: the host's reference URL,
// asked again, is answered without one. A challenge on every path (a rate
// rule) covers the reference too. The verdict is checked again at the 2nd,
// 4th, 8th… challenge, so that a rate rule that starts later is seen.
func (e *Engine) scopedChallenge(ctx context.Context, j *job, b *blockState) bool {
	b.chk.Lock()
	defer b.chk.Unlock()
	b.mu.Lock()
	// The reference is a URL of the host known to answer: a page that
	// answered 2xx, or failing that its open robots.txt. If the challenged
	// URL is the reference itself, there is nothing to compare against.
	refURL := b.okURL
	if refURL == "" {
		refURL = b.robotsURL
	}
	if refURL == "" || refURL == j.u.String() {
		b.mu.Unlock()
		return false
	}
	b.chals++
	if b.chals == 1 {
		b.oksAtChal = b.oks
	}
	if b.chals >= 16 && (b.oks-b.oksAtChal)*8 < b.chals {
		// Challenged on nearly every page since the first challenge, though
		// the reference URL still answers: www.walmart.com sent every page
		// to /blocked?url=… while its home page (cached) answered, and 157
		// of 400 requests went to pages redirected there. A wall over all
		// but a few cached pages is a rate rule for the crawl.
		b.mu.Unlock()
		return false
	}
	if b.chals&(b.chals-1) != 0 || b.chalChecks >= maxBlockChecks {
		v := b.chalScoped
		b.mu.Unlock()
		return v
	}
	b.chalChecks++
	b.mu.Unlock()
	ref, err := urlx.Parse(refURL)
	if err != nil {
		return false
	}
	level := fetch.PlainHeaders
	if e.credsFor(ctx, ref) {
		level = fetch.AllHeaders
	}
	again, err := e.client.Do(ctx, http.MethodGet, ref, level)
	e.requests.Add(1)
	v := err == nil && again.Status >= 200 && again.Status < 300 && !isChallenge(again)
	b.mu.Lock()
	b.chalScoped = v
	b.mu.Unlock()
	return v
}
