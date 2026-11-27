package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

const challengeHTML = `<!doctype html><html><head><title>Just a moment...</title>
<script>document.cookie="c=1";location.reload()</script></head><body>Checking your browser.</body></html>`

// akamaiDenied is the refusal of Akamai's edge, as www.homedepot.com sent it.
const akamaiDenied = `<HTML><HEAD>
<TITLE>Access Denied</TITLE>
</HEAD><BODY>
<H1>Access Denied</H1>
You don't have permission to access "http&#58;&#47;&#47;www&#46;example&#46;com&#47;" on this server.<P>
Reference&#32;&#35;18&#46;a5ce2d8b&#46;1795355446&#46;202dc277
<P>https&#58;&#47;&#47;errors&#46;edgesuite&#46;net&#47;18&#46;a5ce2d8b&#46;1795355446&#46;202dc277</P>
</BODY>
</HTML>`

func TestIsChallenge(t *testing.T) {
	h := func(kv ...string) http.Header {
		x := http.Header{}
		for i := 0; i+1 < len(kv); i += 2 {
			x.Set(kv[i], kv[i+1])
		}
		return x
	}
	for _, c := range []struct {
		name string
		resp fetch.Response
		want bool
	}{
		{"cf-mitigated header", fetch.Response{Status: 403, Header: h("Cf-Mitigated", "challenge"), ContentType: "text/html", Body: []byte("x")}, true},
		{"vercel checkpoint header", fetch.Response{Status: 429, Header: h("X-Vercel-Mitigated", "challenge"), ContentType: "text/html", Body: []byte("x")}, true},
		{"vercel checkpoint page", fetch.Response{Status: 429, ContentType: "text/html", Body: []byte("<html><head><title>Vercel Security Checkpoint</title></head><body>We are verifying your browser</body></html>")}, true},
		{"just a moment, 503", fetch.Response{Status: 503, Header: h(), ContentType: "text/html", Body: []byte(challengeHTML)}, true},
		{"just a moment, 200", fetch.Response{Status: 200, Header: h(), ContentType: "text/html", Body: []byte(challengeHTML)}, true},
		{"a page that loads a challenge script", fetch.Response{Status: 200, Header: h(), ContentType: "text/html",
			Body: []byte(`<html><head><title>Shop</title><script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script></head><body><a href="/a">a</a></body></html>`)}, false},
		{"a login page with a CAPTCHA widget", fetch.Response{Status: 200, Header: h(), ContentType: "text/html",
			Body: []byte(`<html><head><title>Sign in</title></head><body><form><div class="g-recaptcha"></div></form></body></html>`)}, false},
		{"a 403 that asks for a CAPTCHA", fetch.Response{Status: 403, Header: h(), ContentType: "text/html", Body: []byte(`<html><body>Please solve the captcha.</body></html>`)}, true},
		{"Akamai's Access Denied", fetch.Response{Status: 403, Header: h("Server", "AkamaiGHost"), ContentType: "text/html", Body: []byte(akamaiDenied)}, true},
		{"Akamai's Access Denied, 200", fetch.Response{Status: 200, Header: h(), ContentType: "text/html", Body: []byte(akamaiDenied)}, false},
		{"an identity check", fetch.Response{Status: 403, Header: h(), ContentType: "text/html",
			Body: []byte(`<html><head><title>Let&#39;s Get Your Identity Verified</title></head><body></body></html>`)}, true},
		{"go-away's proof-of-work wall, 418", fetch.Response{Status: 418, Header: h(), ContentType: "text/html",
			Body: []byte(`<!DOCTYPE html><html><head><title>Checking you are not a bot</title><link rel="stylesheet" href="/.well-known/.git.example/git/go-away/cmd/go-away/assets/static/anubis/style.css"/></head><body></body></html>`)}, true},
		{"Anubis, 200", fetch.Response{Status: 200, Header: h(), ContentType: "text/html",
			Body: []byte(`<html><head><title>Making sure you&#39;re not a bot!</title><script src="/.within.website/x/cmd/anubis/static/js/main.mjs"></script></head></html>`)}, true},
		{"Kasada's interstitial, 429", fetch.Response{Status: 429, Header: h(), ContentType: "text/html",
			Body: []byte(`<!DOCTYPE html><html><head></head><body><title>example.com</title><script>window.KPSDK={};KPSDK.now=typeof performance!=='undefined'?performance.now.bind(performance):Date.now.bind(Date);KPSDK.start=KPSDK.now();</script><script src="/149e9513-01fa-4fb0-aad4-566afd725d1b/2d206a39-8ed7-437e-a3be-862e0f06eea3/ips.js"></script></body></html>`)}, true},
		{"a page that runs Kasada's client, 200", fetch.Response{Status: 200, Header: h(), ContentType: "text/html",
			Body: []byte(`<html><head><title>Shop</title><script>KPSDK.start=KPSDK.now();</script></head><body><a href="/a">a</a></body></html>`)}, false},
		{"an ordinary 403", fetch.Response{Status: 403, Header: h(), ContentType: "text/html", Body: []byte(`<html><body>Forbidden</body></html>`)}, false},
	} {
		if got := isChallenge(&c.resp); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A host that challenges from the first request: nothing of it is listed,
// and the crawl ends at once instead of asking for every link.
func TestChallengeFromTheStartEndsTheHost(t *testing.T) {
	var mu sync.Mutex
	served := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		served++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, challengeHTML)
	}))
	defer srv.Close()
	start := time.Now()
	recs, _ := crawl(t, srv.URL+"/", nil)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the crawl took %v", d)
	}
	for _, r := range recs {
		if r.Printable() {
			t.Errorf("listed from a challenged host: %+v", r)
		}
	}
	if served > 12 {
		t.Errorf("%d requests to a host that challenges every one", served)
	}
}

// A host that starts challenging once the crawl is fast, for a moment: the
// crawl backs off, comes back, and lists every page and no challenge.
func TestRateChallengeIsBackedOffFrom(t *testing.T) {
	var mu sync.Mutex
	var served int
	var until time.Time
	var links strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&links, `<a href="/p/%d">%d</a>`, i, i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		served++
		if served == 20 {
			until = time.Now().Add(1500 * time.Millisecond)
		}
		ch := time.Now().Before(until)
		mu.Unlock()
		if ch {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Cf-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, challengeHTML)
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
	pages := 0
	for _, r := range recs {
		if r.Printable() && strings.Contains(r.URL, "/p/") {
			pages++
			if r.Status != 200 {
				t.Errorf("listed with status %d: %s", r.Status, r.URL)
			}
		}
	}
	if pages != 50 {
		t.Errorf("%d of 50 pages listed after the challenge", pages)
	}
}

// A host that puts a wall in front of some paths only (Anubis on
// index.php?title=Special:… of wiki.archlinux.org): those are skipped and
// listed as challenged, the open pages are all listed, and the host is not
// slowed down for them.
func TestChallengeOnSomePathsSkipsThoseOnly(t *testing.T) {
	var links strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&links, `<a href="/p/%d">%d</a><a href="/special/%d">s</a>`, i, i, i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch {
		case strings.HasPrefix(r.URL.Path, "/special/"):
			fmt.Fprint(w, challengeHTML) // 200, as Anubis answers
		case r.URL.Path == "/":
			fmt.Fprint(w, "<html><body>"+links.String()+"</body></html>")
		case strings.HasPrefix(r.URL.Path, "/p/") && isNumber(strings.TrimPrefix(r.URL.Path, "/p/")):
			fmt.Fprintf(w, "<html><body><p>page %s</p></body></html>", r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	start := time.Now()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false; c.Concurrency = 4; c.PerHostConc = 4 })
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the crawl took %v: the host was backed off from", d)
	}
	pages, walled := 0, 0
	for _, r := range recs {
		switch {
		case r.Printable() && strings.Contains(r.URL, "/special/"):
			t.Errorf("challenge listed as a page: %+v", r)
		case strings.Contains(r.URL, "/special/") && r.Reason == "bot-challenge":
			walled++
		case r.Printable() && strings.Contains(r.URL, "/p/"):
			pages++
		}
	}
	if pages != 30 || walled != 30 {
		t.Errorf("%d of 30 open pages listed, %d of 30 walled ones recorded as challenged", pages, walled)
	}
}

// A host whose only limit is on one route (Laravel's throttle on book
// exports, demo.bookstackapp.com): a 429 there that states the limit, while
// the other answers state none, makes that URL wait or give up; the rest of
// the host goes on at its rate, and every page is listed.
func TestRouteLimitDoesNotStopTheHost(t *testing.T) {
	var links strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&links, `<a href="/p/%d">%d</a><a href="/p/%d/export/zip">z</a>`, i, i, i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/export/zip"):
			w.Header().Set("X-RateLimit-Limit", "4")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("Retry-After", "60")
			http.Error(w, "Too Many Attempts.", http.StatusTooManyRequests)
		case r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html><body>"+links.String()+"</body></html>")
		case strings.HasPrefix(r.URL.Path, "/p/") && isNumber(strings.TrimPrefix(r.URL.Path, "/p/")):
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, "<html><body><p>page %s</p></body></html>", r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	start := time.Now()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles = false; c.MaxRequests = 200 })
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("the crawl took %v: the host waited out the route's limit", d)
	}
	pages := 0
	for _, r := range recs {
		if r.Printable() && strings.Contains(r.URL, "/p/") && !strings.Contains(r.URL, "export") && r.Status == 200 {
			pages++
		}
	}
	if pages != 20 {
		t.Errorf("%d of 20 pages listed", pages)
	}
}

// www.walmart.com: every page is sent to /blocked?url=… (a challenge)
// while the home page, cached, still answers. Once nearly every request
// since the first challenge was challenged, the wall is taken for a rate
// rule over the crawl (the host is backed off from), not for a wall over
// some paths, though the reference URL still answers.
func TestNearlyEveryPageChallengedIsARateRule(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html><body>home</body></html>")
	}))
	defer srv.Close()
	e, err := New(Config{Seeds: []string{srv.URL + "/"}})
	if err != nil {
		t.Fatal(err)
	}
	ref, _ := url.Parse(srv.URL + "/")
	b := e.blockFor(urlx.HostKey(ref))
	// The last check of the reference found the wall on some paths only.
	b.okURL, b.oks, b.chalScoped, b.chalChecks = ref.String(), 5, true, maxBlockChecks
	scoped := 0
	for i := 0; i < 30; i++ {
		u, _ := url.Parse(fmt.Sprintf("%s/blocked?url=/p/%d", srv.URL, i))
		if e.scopedChallenge(context.Background(), &job{u: u}, b) {
			scoped++
		}
	}
	if scoped > 15 {
		t.Errorf("%d of 30 challenges taken as a wall over some paths; want a rate rule after 16", scoped)
	}
	// The open pages of a host that walls off some paths keep it scoped.
	b2 := e.blockFor("http://other.test")
	b2.okURL, b2.chalScoped, b2.chalChecks = ref.String(), true, maxBlockChecks
	for i := 0; i < 30; i++ {
		u, _ := url.Parse(fmt.Sprintf("%s/special/%d", srv.URL, i))
		b2.mu.Lock()
		b2.oks += 3 // three open pages answered for each walled one
		b2.mu.Unlock()
		if !e.scopedChallenge(context.Background(), &job{u: u}, b2) {
			t.Fatalf("challenge %d of a host whose other pages answer taken as a rate rule", i)
		}
	}
}

// A host that challenges its HTML pages from the first request but serves
// robots.txt and the sitemap it names (as Shopify and Cloudflare fronts such
// as www.yeti.com and www.avito.ru do): PAUK does not abandon the host, it
// fetches the open bot-facing files and the sitemap's open pages, and lists
// the walled HTML pages as challenged. It solves no challenge.
func TestOpenRobotsAndSitemapCrawledThroughAChallenge(t *testing.T) {
	var sm strings.Builder
	sm.WriteString(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&sm, "<url><loc>/open/%d</loc></url><url><loc>/p/%d</loc></url>", i, i)
	}
	sm.WriteString(`</urlset>`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/robots.txt":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprintf(w, "User-agent: *\nSitemap: %s\n", "/sitemap.xml")
		case r.URL.Path == "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, sm.String())
		case strings.HasPrefix(r.URL.Path, "/open/"):
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, "<html><body><p>open %s</p></body></html>", r.URL.Path)
		default:
			// The HTML pages (/ and /p/*) are walled.
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, challengeHTML)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.Concurrency = 4; c.PerHostConc = 4; c.ObeyRobots = true })
	open, walled, gotRobots, gotSitemap := 0, 0, false, false
	for _, r := range recs {
		switch {
		case strings.Contains(r.URL, "/open/") && r.Disposition == output.Fetched && r.Status == 200:
			open++
		case strings.Contains(r.URL, "/p/") && r.Reason == "bot-challenge":
			walled++
		case strings.HasSuffix(r.URL, "/robots.txt") && r.Status == 200:
			gotRobots = true
		case strings.HasSuffix(r.URL, "/sitemap.xml") && r.Status == 200:
			gotSitemap = true
		case r.Printable() && (strings.HasSuffix(r.URL, "/") || strings.Contains(r.URL, "/p/")):
			t.Errorf("challenge listed as a page: %+v", r)
		}
	}
	if open != 10 {
		t.Errorf("%d of 10 open sitemap pages crawled through the challenge (want 10)", open)
	}
	if walled != 10 {
		t.Errorf("%d of 10 walled pages recorded as challenged (want 10)", walled)
	}
	if !gotRobots || !gotSitemap {
		t.Errorf("open bot-facing files not fetched: robots=%v sitemap=%v", gotRobots, gotSitemap)
	}
}
