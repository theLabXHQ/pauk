package fetch

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sync"

	"golang.org/x/net/publicsuffix"
)

// Limits on what a site may store in the jar, close to those of browsers. A
// site that sets thousands of cookies would otherwise get them all back in
// every request, in a header no server accepts.
const (
	maxCookiesPerHost = 150
	maxCookieBytes    = 4096 // name and value
)

// boundedJar is a cookie jar that keeps a bounded number of cookies per
// host and drops oversized ones.
type boundedJar struct {
	inner *cookiejar.Jar
	mu    sync.Mutex
	names map[string]map[string]bool // host -> cookie names stored
}

func newJar() *boundedJar {
	j, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	return &boundedJar{inner: j, names: map[string]map[string]bool{}}
}

func (b *boundedJar) Cookies(u *url.URL) []*http.Cookie { return b.inner.Cookies(u) }

func (b *boundedJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	host := u.Hostname()
	keep := cookies[:0:0]
	b.mu.Lock()
	seen := b.names[host]
	if seen == nil {
		seen = map[string]bool{}
		b.names[host] = seen
	}
	for _, c := range cookies {
		if len(c.Name)+len(c.Value) > maxCookieBytes {
			continue
		}
		if !seen[c.Name] {
			if len(seen) >= maxCookiesPerHost {
				continue
			}
			seen[c.Name] = true
		}
		keep = append(keep, c)
	}
	b.mu.Unlock()
	if len(keep) > 0 {
		b.inner.SetCookies(u, keep)
	}
}
