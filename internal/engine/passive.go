package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/scope"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Passive sources: public archives that list URLs they once saw on a host.
// Asking them sends the target's host name to a third party, so it happens
// only when the user names the source. What they return is old: every URL
// is a guess, requested and judged like any other guess before it is listed.
//
// The endpoints are variables so that tests can point them at a local server.
var (
	waybackCDX      = "https://web.archive.org/cdx/search/cdx"
	commonCrawlInfo = "https://index.commoncrawl.org/collinfo.json"
)

// passive asks the configured archives about every seed host and gates what
// they return.
func (e *Engine) passive(ctx context.Context, seeds []*url.URL) {
	if len(e.cfg.Passive) == 0 {
		return
	}
	max := e.cfg.PassiveMax
	if max <= 0 {
		max = 5000
	}
	// The archives answer slowly and at length; they get their own client.
	// It uses the guarded dialer and carries none of the user's headers.
	client := fetch.New(fetch.Config{Dialer: e.dialer, Timeout: 90 * time.Second, MaxBody: 32 << 20,
		PerHostConns: 2, UserAgent: e.cfg.UserAgent, TLSStrict: true, NoCookies: true, Proxy: e.cfg.Proxy})
	defer client.Close()
	done := map[string]bool{}
	for _, seed := range seeds {
		name, domain := seed.Hostname(), false
		if e.cfg.Scope == scope.RegistrableDomain {
			if d, err := publicsuffix.EffectiveTLDPlusOne(name); err == nil {
				name, domain = d, true
			}
		}
		if done[name] || ctx.Err() != nil {
			continue
		}
		done[name] = true
		for _, src := range e.cfg.Passive {
			var urls []string
			var err error
			switch src {
			case "wayback":
				urls, err = e.wayback(ctx, client, name, domain, max)
			case "commoncrawl":
				urls, err = e.commonCrawl(ctx, client, name, domain, max)
			default:
				e.cfg.Logf("passive: unknown source %q (wayback, commoncrawl)", src)
				continue
			}
			if err != nil {
				e.cfg.Logf("passive: %s: %v", src, err)
				continue
			}
			n := 0
			parent := &job{depth: 0, u: seed}
			for _, raw := range urls {
				u, perr := urlx.Parse(raw)
				if perr != nil || (u.Scheme != "http" && u.Scheme != "https") {
					continue
				}
				if u.Hostname() == seed.Hostname() {
					// Archives hold the http:// form of sites long since
					// moved to https; ask the origin the user named.
					u.Scheme, u.Host = seed.Scheme, seed.Host
				}
				if e.gate(discover.Candidate{URL: u.String(), Kind: discover.KindLink, Source: "archive", Tag: src, Conf: discover.Inferred}, parent) {
					n++
				}
			}
			e.releaseHolds(parent)
			e.cfg.Logf("passive: %s returned %d URLs for %s, %d new", src, len(urls), name, n)
		}
	}
}

func (e *Engine) archiveGet(ctx context.Context, c *fetch.Client, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(ctx, "GET", u, fetch.NoHeaders)
	e.requests.Add(1)
	if err != nil {
		return nil, err
	}
	e.bytes.Add(int64(len(resp.Body)))
	if resp.Status != 200 {
		return nil, &statusError{resp.Status}
	}
	return resp.Body, nil
}

type statusError struct{ code int }

func (s *statusError) Error() string { return "status " + strconv.Itoa(s.code) }

func (e *Engine) wayback(ctx context.Context, c *fetch.Client, name string, domain bool, max int) ([]string, error) {
	q := url.Values{"url": {name}, "fl": {"original"}, "collapse": {"urlkey"}, "limit": {strconv.Itoa(max)}}
	q.Set("matchType", "host")
	if domain {
		q.Set("matchType", "domain")
	}
	body, err := e.archiveGet(ctx, c, waybackCDX+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() && len(out) < max {
		if l := strings.TrimSpace(sc.Text()); strings.HasPrefix(l, "http") {
			out = append(out, l)
		}
	}
	return out, nil
}

func (e *Engine) commonCrawl(ctx context.Context, c *fetch.Client, name string, domain bool, max int) ([]string, error) {
	info, err := e.archiveGet(ctx, c, commonCrawlInfo)
	if err != nil {
		return nil, err
	}
	var colls []struct {
		API string `json:"cdx-api"`
	}
	if err := json.Unmarshal(info, &colls); err != nil || len(colls) == 0 || colls[0].API == "" {
		return nil, &statusError{0}
	}
	pat := name + "/*"
	if domain {
		pat = "*." + name
	}
	q := url.Values{"url": {pat}, "output": {"json"}, "fl": {"url"}, "limit": {strconv.Itoa(max)}}
	body, err := e.archiveGet(ctx, c, colls[0].API+"?"+q.Encode())
	if err != nil {
		if se, ok := err.(*statusError); ok && se.code == 404 {
			return nil, nil // the index has nothing for this host
		}
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() && len(out) < max {
		var row struct{ URL string }
		if json.Unmarshal(sc.Bytes(), &row) == nil && row.URL != "" && !seen[row.URL] {
			seen[row.URL] = true
			out = append(out, row.URL)
		}
	}
	return out, nil
}
