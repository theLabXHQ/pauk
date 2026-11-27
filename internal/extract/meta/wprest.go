package meta

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// WordPress REST API index. GET /wp-json/ (or /?rest_route=/) answers with
// {"namespaces": [...], "routes": {"/wp/v2/posts": {...}, ...}}. The route
// keys are paths under the index, not under the site root, and their
// variable parts are regular expressions: "/wp/v2/posts/(?P<id>[\d]+)".
// Read as plain strings they name paths that do not exist (/wp/v2/posts).

var wpGroup = regexp.MustCompile(`\(\?P<([A-Za-z_][A-Za-z0-9_]*)>(?:[^()]|\([^()]*\))*\)`)

// WPRestIndex returns the routes of a WordPress REST index document at
// docURL, or nil when body is not one. Routes with variable parts are
// templates; routes that do not take GET are endpoints of their first
// method.
func WPRestIndex(body []byte, docURL *url.URL, max int) []discover.Candidate {
	t := bytes.TrimLeft(body, " \t\r\n")
	if len(t) == 0 || t[0] != '{' || !bytes.Contains(body, []byte(`"namespaces"`)) || !bytes.Contains(body, []byte(`"routes"`)) {
		return nil
	}
	var doc struct {
		Namespaces []string `json:"namespaces"`
		Routes     map[string]struct {
			Methods []string `json:"methods"`
		} `json:"routes"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Namespaces) == 0 || len(doc.Routes) == 0 {
		return nil
	}
	keys := make([]string, 0, len(doc.Routes))
	for k := range doc.Routes {
		if strings.HasPrefix(k, "/") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	q := docURL.Query()
	_, byQuery := q["rest_route"]
	var out []discover.Candidate
	for _, k := range keys {
		if len(out) >= max {
			break
		}
		route := wpGroup.ReplaceAllString(k, "{$1}")
		if strings.ContainsAny(route, "()[]\\?*+|^$") {
			continue // a pattern this reader does not turn into a template
		}
		u := *docURL
		u.Fragment, u.RawFragment = "", ""
		if byQuery {
			qq := url.Values{}
			for name, v := range q {
				qq[name] = v
			}
			qq.Set("rest_route", route)
			u.RawQuery = strings.NewReplacer("%7B", "{", "%7D", "}", "%2F", "/").Replace(qq.Encode())
		} else {
			base := u.Path
			if !strings.HasSuffix(base, "/") {
				base += "/"
			}
			u.Path, u.RawPath, u.RawQuery = base+strings.TrimPrefix(route, "/"), "", ""
		}
		method := ""
		if ms := doc.Routes[k].Methods; len(ms) > 0 && !contains(ms, "GET") {
			method = strings.ToUpper(ms[0])
		}
		full := strings.NewReplacer("%7B", "{", "%7D", "}").Replace(u.String())
		out = append(out, discover.Candidate{URL: full, Method: method, Kind: discover.KindAPI, Source: "wp-rest", Tag: "route",
			Conf: discover.Declared, Template: strings.Contains(route, "{")})
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}
