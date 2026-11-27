package engine

import (
	"net/http"
	"strings"
	"sync"

	"github.com/theLabXHQ/pauk/internal/fetch"
)

// redactor replaces the run's secret values wherever they would be written:
// in records, in the HAR file and in stored responses. A target can echo a
// credential back, in a page or in a redirect URL; without this, the token
// the user supplied would end up in a report.
type redactor struct {
	mu   sync.RWMutex
	vals map[string]bool
	rep  *strings.Replacer
}

// minSecret is the shortest value treated as a secret. Shorter ones ("1",
// "true") occur everywhere by chance.
const minSecret = 6

func (r *redactor) add(vals ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if len(v) < minSecret || r.vals[v] {
			continue
		}
		if r.vals == nil {
			r.vals = map[string]bool{}
		}
		r.vals[v] = true
		changed = true
	}
	if !changed {
		return
	}
	pairs := make([]string, 0, 2*len(r.vals))
	for v := range r.vals {
		pairs = append(pairs, v, "REDACTED")
	}
	r.rep = strings.NewReplacer(pairs...)
}

// addHeader takes the secret parts of a header value: the token of an
// Authorization header, the values of a Cookie header, else the whole value.
func (r *redactor) addHeader(name, value string) {
	if !fetch.Sensitive(name) {
		return
	}
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "Proxy-Authorization":
		if _, tok, ok := strings.Cut(value, " "); ok {
			r.add(tok)
		}
		r.add(value)
	case "Cookie":
		for _, part := range strings.Split(value, ";") {
			if _, v, ok := strings.Cut(part, "="); ok {
				r.add(v)
			}
		}
	default:
		r.add(value)
	}
}

func (r *redactor) do(s string) string {
	if s == "" {
		return s
	}
	r.mu.RLock()
	rep := r.rep
	r.mu.RUnlock()
	if rep == nil {
		return s
	}
	return rep.Replace(s)
}
