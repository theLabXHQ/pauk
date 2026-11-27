package engine

import (
	"net/url"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Hosts that send every page to the same path on another host, or on the
// same host under another scheme (http:// links to an https site, one 301
// each). A sitemap
// that names the bare host (terravia.uz/en/guides/dubai) while the site
// lives at www.terravia.uz has each page answered with a 308 to the same
// path there: 78 of 266 requests of a crawl. Once a host has done so
// aliasSample times, to one other host, and has answered no page itself,
// its pages are asked for at that host directly. A rewritten URL that then
// answers 404 (or redirects back) counts against the rule and is asked for
// as it was written.

const aliasSample = 3

type aliasState struct {
	to            string // scheme://host the pages were sent to
	yes, no, miss uint16
	mixed         bool // pages were sent to more than one host
}

func (s aliasState) on() bool {
	return !s.mixed && s.to != "" && s.yes >= aliasSample && int(s.yes) > 4*(int(s.no)+int(s.miss))
}

// aliasJob reports whether the rule may apply to j.
func aliasJob(j *job) bool {
	return j.body == nil && !j.head && j.probe == nil && j.cal == nil && j.cand.Source != "known" &&
		j.cand.Conf != discover.Inferred && j.cand.Kind != discover.KindRedirect
}

// addAlias rewrites a page of a host that sends every page elsewhere to
// that host. It returns false when the rewritten URL was already met.
func (e *Engine) addAlias(j *job) bool {
	if j.unslash != "" || j.cand.Tag == "unslash" || !aliasJob(j) {
		return true
	}
	e.mu.Lock()
	s := e.aliases[urlx.HostKey(j.u)]
	e.mu.Unlock()
	if !s.on() {
		return true
	}
	to, err := url.Parse(s.to)
	if err != nil {
		return true
	}
	nu := *j.u
	nu.Scheme, nu.Host = to.Scheme, to.Host
	if ok, _ := e.scope.Decide(&nu); !ok {
		return true
	}
	key := e.hasher.Sum("GET", urlx.Canonical(&nu, e.canon), nil)
	if !e.seen.Add(key) {
		return false
	}
	e.jr.Seen(key)
	j.unslash = j.u.String()
	j.u, j.us = &nu, nu.String()
	return true
}

// aliasSeen learns from one answer of a host. It returns true when j was
// rewritten and the rewrite found nothing: j has been queued as written.
func (e *Engine) aliasSeen(j *job, status int, redirectTo string) bool {
	if !aliasJob(j) && j.unslash == "" {
		return false
	}
	if j.unslash != "" {
		ou, err := urlx.Parse(j.unslash)
		if err != nil || urlx.HostKey(ou) == urlx.HostKey(j.u) {
			return false // a slash rewrite, judged by slashSeen
		}
		missed := status == 404 || status == 410 ||
			status >= 300 && status < 400 && strings.TrimSuffix(redirectTo, "/") == strings.TrimSuffix(j.unslash, "/")
		if !missed {
			return false
		}
		k := urlx.HostKey(ou)
		e.mu.Lock()
		s := e.aliases[k]
		s.miss = min(s.miss+1, 60000)
		e.aliases[k] = s
		e.mu.Unlock()
		nj := *j
		nj.u, nj.us, nj.unslash = ou, "", ""
		nj.cand.Tag = "unslash"
		nj.holds, nj.owner = nil, nil
		e.sch.Push(&sched.Item{Host: urlx.HostKey(ou), Prio: e.prio(j.depth, 1, ou, &nj.cand), V: &nj})
		return true
	}
	k := urlx.HostKey(j.u)
	e.mu.Lock()
	defer e.mu.Unlock()
	s, known := e.aliases[k]
	if !known && len(e.aliases) >= 100000 {
		return false
	}
	switch {
	case (status == 301 || status == 308) && redirectTo != "":
		t, err := url.Parse(redirectTo)
		if err != nil || t.Host == j.u.Host && t.Scheme == j.u.Scheme || t.Path != j.u.Path || t.RawQuery != j.u.RawQuery {
			return false // not the same page on another host or scheme
		}
		to := t.Scheme + "://" + t.Host
		if s.to == "" {
			s.to = to
		} else if s.to != to {
			s.mixed = true
		}
		s.yes = min(s.yes+1, 60000)
	case status >= 200 && status < 300:
		s.no = min(s.no+1, 60000)
	default:
		return false
	}
	e.aliases[k] = s
	return false
}
