package engine

import (
	"net/url"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Hosts that add or strip a final slash on every page's path. docs.npmjs.com
// links its pages as /about-npm and answers each with a 301 to /about-npm/:
// two requests a page, 225 of the 351 a budgeted crawl sent.
// developer.mozilla.org does the reverse for the pages it links with a
// slash (/docs/Web/HTML/Guides/Cheatsheet/ to .../Cheatsheet): 2,557 of the
// 18,021 requests of a crawl to the end. Once a host has done one of these
// several times more often than not, its pages are asked for in the form it
// redirects to, as each comes up. A rewritten path that then answers 404 (or
// redirects back) counts against the rule and is asked for again as it was
// written, so a wrong guess costs what the redirect would have.

// slashState counts, per host and direction, what paths the rule could
// change did: redirected to the other form (yes), answered as they were
// (no), and how often rewriting them found nothing (miss).
type slashState struct{ yes, no, miss uint16 }

func (s slashState) on() bool {
	return s.yes >= 3 && int(s.yes) > 2*(int(s.no)+int(s.miss))
}

// slashable is a path a slash may be added to: not the root, no final
// slash, no query, and no file's extension in its last segment. A dot alone
// does not make a file: plugins.jquery.com names its pages
// /jquery.inputmask and /handsontable/0.9.16, and adds the slash to each.
func slashable(u *url.URL) bool {
	p := u.Path
	if p == "" || p == "/" || strings.HasSuffix(p, "/") || u.RawQuery != "" {
		return false
	}
	ext := urlx.Ext(u)
	return !assetExt[ext] && !pageExt[ext] && ext != "js" && ext != "mjs" && ext != "map" && ext != "wasm"
}

// strippable is a path whose final slash may be removed: a directory other
// than the root, no query.
func strippable(u *url.URL) bool {
	p := u.Path
	return len(p) > 1 && strings.HasSuffix(p, "/") && !strings.HasSuffix(p, "//") && u.RawQuery == ""
}

// slashJob reports whether the rule may apply to j at all.
func slashJob(j *job) bool {
	// Not a guess (a path read from a script's strings): it may well not
	// exist, and on data.gov 9 such paths were asked for twice, slashed and
	// as written, both 404.
	return j.body == nil && !j.head && j.probe == nil && j.cal == nil && j.cand.Kind == discover.KindLink &&
		j.cand.Source != "known" && j.cand.Conf != discover.Inferred
}

// slashKey is the state key of j's host in one direction.
func slashKey(u *url.URL, strip bool) string {
	if strip {
		return "-" + urlx.HostKey(u)
	}
	return urlx.HostKey(u)
}

// addSlash rewrites a page of a host that adds (or strips) slashes to the
// form the host redirects to. It returns false when that form was already
// met: nothing to fetch.
func (e *Engine) addSlash(j *job) bool {
	if j.unslash != "" || j.cand.Tag == "unslash" || !slashJob(j) {
		return true
	}
	add, strip := slashable(j.u), strippable(j.u)
	if !add && !strip {
		return true
	}
	e.mu.Lock()
	on := e.slashes[slashKey(j.u, strip)].on()
	e.mu.Unlock()
	if !on {
		return true
	}
	nu := *j.u
	if add {
		nu.Path += "/"
		if nu.RawPath != "" {
			nu.RawPath += "/"
		}
	} else {
		nu.Path = strings.TrimSuffix(nu.Path, "/")
		nu.RawPath = strings.TrimSuffix(nu.RawPath, "/")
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

// slashSeen learns from one answer to a GET of a page. It returns true when
// j was rewritten and the rewrite found nothing: j has been queued again as
// written, and this answer is not the page's.
func (e *Engine) slashSeen(j *job, status int, redirectTo string) bool {
	if !slashJob(j) && j.unslash == "" {
		return false
	}
	if j.unslash != "" {
		orig := j.unslash
		ou, err := urlx.Parse(orig)
		if err != nil || urlx.HostKey(ou) != urlx.HostKey(j.u) {
			return false // another host: a rewrite of aliasSeen's
		}
		missed := status == 404 || status == 410 ||
			status >= 300 && status < 400 && strings.TrimSuffix(redirectTo, "/") == strings.TrimSuffix(orig, "/")
		if !missed {
			return false
		}
		k := slashKey(ou, strippable(ou))
		e.mu.Lock()
		s := e.slashes[k]
		s.miss = min(s.miss+1, 60000)
		e.slashes[k] = s
		e.mu.Unlock()
		nj := *j
		nj.u, nj.us, nj.unslash = ou, "", ""
		nj.cand.Tag = "unslash"
		nj.holds, nj.owner = nil, nil
		e.sch.Push(&sched.Item{Host: urlx.HostKey(ou), Prio: e.prio(j.depth, 1, ou, &nj.cand), V: &nj})
		return true
	}
	add, strip := slashable(j.u), strippable(j.u)
	if !add && !strip {
		return false
	}
	base := j.u.Scheme + "://" + j.u.Host
	other := base + j.u.Path + "/"
	if strip {
		other = base + strings.TrimSuffix(j.u.Path, "/")
	}
	k := slashKey(j.u, strip)
	e.mu.Lock()
	defer e.mu.Unlock()
	s, known := e.slashes[k]
	if !known && len(e.slashes) >= 100000 {
		return false
	}
	switch {
	case (status == 301 || status == 308) && redirectTo == other:
		s.yes = min(s.yes+1, 60000)
	case status >= 200 && status < 300:
		s.no = min(s.no+1, 60000)
	default:
		return false
	}
	e.slashes[k] = s
	return false
}
