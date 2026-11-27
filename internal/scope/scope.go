// Package scope decides whether a URL may be crawled, and says why.
package scope

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/net/publicsuffix"
)

// Mode is the default rule derived from the seeds.
type Mode string

const (
	// RegistrableDomain allows every host under the seed's registrable domain
	// (example.com allows www.example.com and api.example.com).
	RegistrableDomain Mode = "rdn"
	// Host allows only the seed's exact host name, any port and scheme.
	Host Mode = "host"
	// Origin allows only the seed's scheme, host and port.
	Origin Mode = "origin"
	// Prefix allows only URLs of the seed's origin whose path starts with
	// the seed's directory: a seed of https://example.com/app/start allows
	// everything under https://example.com/app/.
	Prefix Mode = "prefix"
)

// Scope is an ordered rule set: excludes, then includes, then the seed rule.
// It is safe for concurrent use. Only Widen changes it after construction.
type Scope struct {
	mu       sync.RWMutex
	mode     Mode
	domains  map[string]bool // registrable domains or host names
	targets  map[string]bool // seed hosts with their ports; see targetKey
	prefixes []string        // scheme://host/dir/ of each seed, for the prefix mode
	origins  map[string]bool
	includes []*regexp.Regexp
	excludes []*regexp.Regexp
}

// New builds a scope from seeds and optional include/exclude regular
// expressions matched against the full URL.
func New(mode Mode, seeds []*url.URL, include, exclude []string) (*Scope, error) {
	s := &Scope{mode: mode, domains: map[string]bool{}, origins: map[string]bool{}, targets: map[string]bool{}}
	switch mode {
	case RegistrableDomain, Host, Origin, Prefix:
	default:
		return nil, fmt.Errorf("unknown scope mode %q", mode)
	}
	for _, u := range seeds {
		s.origins[u.Scheme+"://"+u.Host] = true
		if mode == Prefix {
			dir := u.Path
			if i := strings.LastIndexByte(dir, '/'); i >= 0 {
				dir = dir[:i+1]
			} else {
				dir = "/"
			}
			s.prefixes = append(s.prefixes, u.Scheme+"://"+u.Host+dir)
		}
		h := u.Hostname()
		s.domains[h] = true
		s.targets[targetKey(u)] = true
		if mode == RegistrableDomain {
			s.domains[registrable(h)] = true
		}
	}
	for _, p := range include {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("include %q: %w", p, err)
		}
		s.includes = append(s.includes, re)
	}
	for _, p := range exclude {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("exclude %q: %w", p, err)
		}
		s.excludes = append(s.excludes, re)
	}
	return s, nil
}

// registrable returns the registrable domain of host, or host itself for IP
// literals, single-label names and names the public-suffix list rejects.
func registrable(host string) string {
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return host
	}
	d, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return host
	}
	return d
}

// Decide reports whether u is in scope and names the rule that decided.
func (s *Scope) Decide(u *url.URL) (bool, string) {
	raw := u.String()
	u = withoutDotSegments(u) // "/app/../admin" is judged where servers take it
	full := u.String()
	for _, re := range s.excludes {
		if re.MatchString(full) || re.MatchString(raw) {
			return false, "exclude:" + re.String()
		}
	}
	for _, re := range s.includes {
		if re.MatchString(full) {
			return true, "include:" + re.String()
		}
	}
	h := u.Hostname()
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch s.mode {
	case Prefix:
		at := u.Scheme + "://" + u.Host + u.Path
		for _, p := range s.prefixes {
			if strings.HasPrefix(at, p) || at+"/" == p {
				return true, "seed-prefix"
			}
		}
		return false, "not-under-seed-path"
	case Origin:
		if s.origins[u.Scheme+"://"+u.Host] {
			return true, "seed-origin"
		}
		return false, "not-seed-origin"
	case Host:
		if s.domains[h] {
			return true, "seed-host"
		}
		return false, "not-seed-host"
	}
	if s.domains[h] || s.domains[registrable(h)] {
		return true, "seed-domain"
	}
	return false, "not-seed-domain"
}

// withoutDotSegments returns u with "." and ".." path segments removed, also
// when they are spelled "%2e"; u itself when it has none.
func withoutDotSegments(u *url.URL) *url.URL {
	p := u.EscapedPath()
	if !strings.Contains(p, "/.") && !strings.Contains(strings.ToLower(p), "%2e") {
		return u
	}
	lp := strings.NewReplacer("%2e", ".", "%2E", ".").Replace(p)
	segs := strings.Split(lp, "/")
	out := make([]string, 0, len(segs))
	for i, seg := range segs {
		last := i == len(segs)-1
		switch seg {
		case ".":
			if last {
				out = append(out, "")
			}
		case "..":
			if len(out) > 1 {
				out = out[:len(out)-1]
			}
			if last {
				out = append(out, "")
			}
		default:
			out = append(out, seg)
		}
	}
	c := *u
	clean := strings.Join(out, "/")
	if clean == "" || clean[0] != '/' {
		clean = "/" + clean
	}
	if dec, err := url.PathUnescape(clean); err == nil {
		c.Path, c.RawPath = dec, clean
	}
	return &c
}

// IsOrigin reports whether scheme, host and port of u are those of a seed or
// of a place a seed redirected to.
func (s *Scope) IsOrigin(u *url.URL) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.origins[u.Scheme+"://"+u.Host]
}

// IsTarget reports whether u is on a host that was named as a seed, or that
// a seed redirected to: the hosts the user vouched for, as opposed to
// everything the scope mode lets in.
func (s *Scope) IsTarget(u *url.URL) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.targets[targetKey(u)]
}

// AddTarget marks a URL already in scope as a target the user named: the
// place a seed redirected to on its own domain (www.prestashop.com to
// prestashop.com), whose host then gets the seeds' share of a budget.
func (s *Scope) AddTarget(u *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.targets[targetKey(u)] = true
}

// targetKey identifies a target: the host name and the port. The two
// standard web ports count as one, so that a site named by its http address
// is the same target at its https address; any other port is a different
// service, which the user did not name.
func targetKey(u *url.URL) string {
	p := u.Port()
	if p == "" || p == "80" || p == "443" {
		p = "web"
	}
	return strings.ToLower(u.Hostname()) + "|" + p
}

// Widen adds the place a seed redirected to, when it is the same site under
// another scheme, port or host label: "http://example.com" answering with a
// redirect to "https://www.example.com" names the same target. It reports
// whether the scope changed. A target on another registrable domain is
// added only for a permanent redirect (301, 308): a site that moved
// (www.helly-hansen.com to www.hellyhansen.com, www.olympus-lifescience.com
// to evidentscientific.com) says where it is now; a temporary one may be a
// sign-in service the seed sends visitors to.
func (s *Scope) Widen(seed, to *url.URL, permanent bool) bool {
	if registrable(seed.Hostname()) != registrable(to.Hostname()) && !permanent {
		return false
	}
	for _, re := range s.excludes {
		if re.MatchString(to.String()) {
			return false
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, h := to.Scheme+"://"+to.Host, to.Hostname()
	if s.origins[o] && s.domains[h] && s.targets[targetKey(to)] {
		return false
	}
	s.origins[o], s.domains[h], s.targets[targetKey(to)] = true, true, true
	if s.mode == RegistrableDomain {
		// The site's new domain is in scope as the seed's own was.
		s.domains[registrable(h)] = true
	}
	return true
}
