package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
)

// Parameter mining: after the crawl, endpoints are asked, with GET only,
// whether they act on parameter names they were never seen with. Each name
// carries a value unique to it, so a value that comes back in the answer
// names its parameter at once; a group of names that changes the status or
// the size of the answer is split in halves until the name that does it is
// found.

// MineOptions bounds the work.
type MineOptions struct {
	Targets  []string // URLs to probe, most promising first
	Names    []string // names seen on the site; tried before the built-in ones
	Max      int      // endpoints probed (0 = 25)
	PerURL   int      // requests per endpoint (0 = 40)
	Chunk    int      // names per request (0 = 30)
	MaxNames int      // names tried per endpoint (0 = 300)
}

// minedParam is one finding.
type minedParam struct {
	name, evidence string
}

// builtinParams are names applications commonly act on without linking
// them: switches, debug and format selectors, redirects, identifiers.
var builtinParams = strings.Fields(`id ids uid user user_id userid username name email q query search s term keyword keywords
filter filters sort order orderby sortby dir direction page p offset limit size per_page pagesize count start end from to
type category cat tag tags status state mode view format output callback jsonp json xml raw pretty fields include exclude
expand embed lang locale language country region currency debug test dev verbose trace preview draft admin role access
token key api_key apikey auth code secret signature sig hash session sid redirect redirect_uri redirect_url return returnurl
return_to next url uri target dest destination continue goto file filename path dir folder doc document template theme
action cmd command exec do op method func function event ref source src lat lng date time year month day version v
width height color style layout download export print share read edit delete hidden show all full detail details summary`)

// probe is one answer reduced to what the comparison needs.
type probeAns struct {
	status int
	size   int
	body   []byte
}

// MineParams probes the targets and emits a "param" record per finding. It
// returns the number of findings.
func (e *Engine) MineParams(ctx context.Context, o MineOptions) int {
	if o.Max <= 0 {
		o.Max = 25
	}
	if o.PerURL <= 0 {
		o.PerURL = 40
	}
	if o.Chunk <= 0 {
		o.Chunk = 30
	}
	if o.MaxNames <= 0 {
		o.MaxNames = 300
	}
	if e.scope == nil {
		return 0 // called before Run: there is no scope to keep to
	}
	if !e.runEnd.IsZero() { // --max-time covers the mining too
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, e.runEnd)
		defer cancel()
	}
	pace := e.minePace()
	found, done := 0, 0
	for _, t := range o.Targets {
		if done >= o.Max || ctx.Err() != nil {
			break
		}
		u, err := url.Parse(t)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		if in, _ := e.scope.Decide(u); !in || e.unsafeGET(u) || assetExt[strings.TrimPrefix(strings.ToLower(pathExt(u.Path)), ".")] {
			continue
		}
		done++
		for _, p := range e.mineOne(ctx, u, o, pace) {
			found++
			sep := "?"
			if u.RawQuery != "" {
				sep = "&"
			}
			e.emit(&output.Record{Type: "param", URL: t + sep + url.QueryEscape(p.name) + "=", Kind: "param", Source: "mine",
				Attr: p.name, Reason: p.evidence, Parent: t, Disposition: "reported", Confidence: "observed"})
		}
	}
	return found
}

// Requests returns the number of requests sent so far, mining included.
func (e *Engine) Requests() int64 { return e.requests.Load() }

func pathExt(p string) string {
	if i := strings.LastIndexByte(p, '.'); i > strings.LastIndexByte(p, '/') {
		return p[i:]
	}
	return ""
}

// minePace returns the pause between two mining requests that keeps them
// under the crawl's rate limits.
func (e *Engine) minePace() time.Duration {
	var d time.Duration
	if e.cfg.Rate > 0 {
		d = time.Duration(float64(time.Second) / e.cfg.Rate)
	}
	if e.cfg.HostRate > 0 {
		if hd := time.Duration(float64(time.Second) / e.cfg.HostRate); hd > d {
			d = hd
		}
	}
	return d
}

func (e *Engine) mineOne(ctx context.Context, u *url.URL, o MineOptions, pace time.Duration) []minedParam {
	used := 0
	last := time.Time{}
	get := func(q url.Values) (probeAns, bool) {
		if used >= o.PerURL || ctx.Err() != nil || e.cfg.MaxRequests > 0 && e.requests.Load() >= e.cfg.MaxRequests {
			return probeAns{}, false // --max-requests covers the mining too
		}
		if wait := pace - time.Since(last); pace > 0 && wait > 0 {
			select {
			case <-ctx.Done():
				return probeAns{}, false
			case <-time.After(wait):
			}
		}
		used++
		last = time.Now()
		ru := *u
		if len(q) > 0 {
			extra := q.Encode()
			if ru.RawQuery != "" {
				ru.RawQuery += "&" + extra
			} else {
				ru.RawQuery = extra
			}
		}
		if e.cfg.ObeyRobots && !e.robotsAllow(ctx, &ru) {
			return probeAns{}, false // a rule on the query (Disallow: /*?debug=)
		}
		level := fetch.PlainHeaders
		if e.credsFor(ctx, &ru) {
			level = fetch.AllHeaders
		}
		resp, err := e.client.Do(ctx, "GET", &ru, level)
		e.requests.Add(1)
		if err != nil {
			return probeAns{}, false
		}
		return probeAns{status: resp.Status, size: len(resp.Body), body: resp.Body}, true
	}
	a, ok1 := get(nil)
	b, ok2 := get(nil)
	if !ok1 || !ok2 || a.status != b.status || a.status == 404 || a.status >= 500 {
		return nil // an endpoint that does not answer the same twice cannot be compared
	}
	noise := a.size - b.size
	if noise < 0 {
		noise = -noise
	}
	have := map[string]bool{}
	for k := range u.Query() {
		have[k] = true
	}
	var names []string
	seen := map[string]bool{}
	for _, list := range [][]string{o.Names, builtinParams} {
		for _, n := range list {
			if n == "" || have[n] || seen[n] || len(n) > 40 || len(names) >= o.MaxNames {
				continue
			}
			seen[n] = true
			names = append(names, n)
		}
	}
	token := func() string {
		var b [4]byte
		rand.Read(b[:])
		return "pk" + hex.EncodeToString(b[:])
	}
	// changed reports whether an answer differs from the baseline by more
	// than the names' own values could explain.
	changed := func(r probeAns, reflected int) (bool, string) {
		if r.status != a.status {
			return true, "status " + strconv.Itoa(a.status) + " → " + strconv.Itoa(r.status)
		}
		// The values that came back account for part of the size.
		d := r.size - reflected - a.size
		if d < 0 {
			d = -d
		}
		if d > 2*noise+24 {
			return true, fmt.Sprintf("answer size %d → %d bytes", a.size, r.size)
		}
		return false, ""
	}
	var out []minedParam
	found := map[string]bool{}
	echo := false
	var narrow func(group []string) bool
	// narrow finds, by halving, which names of a group change the answer.
	narrow = func(group []string) bool {
		q := url.Values{}
		vals := map[string]string{}
		for _, n := range group {
			v := token()
			vals[n] = v
			q.Set(n, v)
		}
		r, ok := get(q)
		if !ok {
			return false
		}
		refl, reflBytes := 0, 0
		for _, n := range group {
			if c := bytes.Count(r.body, []byte(vals[n])); c > 0 {
				refl++
				reflBytes += c * len(vals[n])
			}
		}
		if refl > 10 {
			// The whole query string comes back (a canonical link, a
			// debug echo): every name is reflected, none is known.
			echo = true
			return false
		}
		for _, n := range group {
			if !found[n] && bytes.Contains(r.body, []byte(vals[n])) {
				found[n] = true
				out = append(out, minedParam{n, "value reflected in the answer"})
			}
		}
		ch, why := changed(r, reflBytes)
		if !ch {
			return true
		}
		if len(group) == 1 {
			if !found[group[0]] {
				found[group[0]] = true
				out = append(out, minedParam{group[0], why})
			}
			return true
		}
		mid := len(group) / 2
		return narrow(group[:mid]) && narrow(group[mid:])
	}
	for i := 0; i < len(names); i += o.Chunk {
		if !narrow(names[i:min(i+o.Chunk, len(names))]) {
			break
		}
		if len(out) > 20 {
			break // an endpoint that reacts to everything is not telling which names it knows
		}
	}
	if echo {
		return []minedParam{{"*", "any parameter's value is reflected in the answer"}}
	}
	if len(out) > 20 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}
