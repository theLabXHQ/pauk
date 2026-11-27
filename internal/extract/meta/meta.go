// Package meta extracts URLs from robots.txt, XML sitemaps, HTTP headers and
// CSS. It performs no I/O.
package meta

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
)

func resolve(base *url.URL, ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", false
	}
	u, err := base.Parse(ref)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	u.Fragment = ""
	return u.String(), true
}

// Robots returns the paths and sitemaps named in a robots.txt body. Paths
// with wildcards are cut at the first wildcard, since the prefix is still a
// real location hint.
func Robots(body []byte, base *url.URL) []discover.Candidate {
	var out []discover.Candidate
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	n := 0
	for sc.Scan() && n < 5000 {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:i]))
		val := strings.TrimSpace(line[i+1:])
		if val == "" {
			continue
		}
		switch key {
		case "allow", "disallow":
			if j := strings.IndexAny(val, "*$"); j >= 0 {
				val = val[:j]
			}
			if val == "" || val == "/" {
				continue
			}
			if u, ok := resolve(base, val); ok {
				out = append(out, discover.Candidate{URL: u, Kind: discover.KindLink, Source: "robots", Tag: key, Conf: discover.Declared})
				n++
			}
		case "sitemap":
			if u, ok := resolve(base, val); ok {
				out = append(out, discover.Candidate{URL: u, Kind: discover.KindMeta, Source: "robots", Tag: "sitemap", Conf: discover.Declared})
				n++
			}
		}
	}
	return out
}

// Sitemap returns the <loc> entries of a sitemap or sitemap index, up to max.
// Entries of an index are returned with KindMeta so they are fetched and
// parsed in turn. When the entries carry <lastmod> dates that differ, the
// newest come first (a stable sort; entries without a date keep their place
// after the dated ones): under a request budget the pages a site changed
// last are the likeliest to be live, and old sitemaps name many that are
// gone. Dates that are all alike say nothing and leave the order alone.
func Sitemap(body []byte, base *url.URL, max int) []discover.Candidate {
	type entry struct {
		c       discover.Candidate
		lastmod string
	}
	var es []entry
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	inIndex := false
	var parent string
	cur := -1     // the entry the current <url> or <sitemap> element opened
	pending := "" // a <lastmod> met before the element's <loc>
	for len(es) < max {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			switch name {
			case "sitemapindex":
				inIndex = true
			case "sitemap", "url":
				parent, cur, pending = name, -1, ""
			case "loc":
				var s string
				if err := dec.DecodeElement(&s, &t); err != nil {
					continue
				}
				u, ok := resolve(base, s)
				if !ok {
					continue
				}
				kind := discover.KindLink
				if inIndex || parent == "sitemap" {
					kind = discover.KindMeta
				}
				es = append(es, entry{c: discover.Candidate{URL: u, Kind: kind, Source: "sitemap", Tag: "loc", Conf: discover.Declared}})
				if t.Name.Space == "" || !strings.Contains(t.Name.Space, "image") {
					if cur < 0 {
						cur = len(es) - 1
						es[cur].lastmod = pending
					}
				}
			case "lastmod":
				var s string
				if err := dec.DecodeElement(&s, &t); err == nil {
					if cur >= 0 && cur < len(es) {
						es[cur].lastmod = strings.TrimSpace(s)
					} else {
						pending = strings.TrimSpace(s)
					}
				}
			}
		}
	}
	dates := map[string]bool{}
	for _, e := range es {
		if e.lastmod != "" {
			dates[e.lastmod] = true
		}
	}
	if len(dates) > 1 {
		// ISO 8601 dates of one form sort as text.
		sort.SliceStable(es, func(i, j int) bool {
			a, b := es[i].lastmod, es[j].lastmod
			if (a == "") != (b == "") {
				return a != ""
			}
			return a > b
		})
	}
	out := make([]discover.Candidate, len(es))
	for i, e := range es {
		out[i] = e.c
	}
	return out
}

// LooksLikeSitemap reports whether body is plausibly a sitemap document.
func LooksLikeSitemap(body []byte) bool {
	head := body
	if len(head) > 2048 {
		head = head[:2048]
	}
	return bytes.Contains(head, []byte("<urlset")) || bytes.Contains(head, []byte("<sitemapindex"))
}

var resourceMetaRe = regexp.MustCompile(`(?i)resource_metadata\s*=\s*"?([^",\s]+)`)

var linkRe = regexp.MustCompile(`<([^>]+)>\s*((?:;[^,]*)*)`)

// Headers returns URLs named by response headers other than Location.
// skipHeaders are read elsewhere or never hold a location worth following.
var skipHeaders = map[string]bool{"Location": true, "Content-Location": true, "Link": true, "Refresh": true, "X-Powered-By": true,
	"X-Frame-Options": true, "X-Content-Type-Options": true, "X-Xss-Protection": true, "X-Request-Id": true, "X-Cache": true,
	"X-Served-By": true, "X-Timer": true, "X-Runtime": true, "X-Robots-Tag": true, "X-Ua-Compatible": true}

func Headers(h http.Header, base *url.URL) []discover.Candidate {
	var out []discover.Candidate
	for _, v := range h.Values("Link") {
		for _, m := range linkRe.FindAllStringSubmatch(v, 50) {
			u, ok := resolve(base, m[1])
			if !ok {
				continue
			}
			kind := discover.KindLink
			params := strings.ToLower(m[2])
			if strings.Contains(params, "stylesheet") || strings.Contains(params, "preload") ||
				strings.Contains(params, "icon") || strings.Contains(params, "preconnect") ||
				strings.Contains(params, "dns-prefetch") {
				kind = discover.KindResource
			}
			out = append(out, discover.Candidate{URL: u, Kind: kind, Source: "header", Tag: "Link", Conf: discover.Declared})
		}
	}
	if v := h.Get("Content-Location"); v != "" {
		if u, ok := resolve(base, v); ok {
			out = append(out, discover.Candidate{URL: u, Kind: discover.KindLink, Source: "header", Tag: "Content-Location", Conf: discover.Declared})
		}
	}
	// RFC 9728: a protected resource names its metadata document in the
	// challenge it sends (Bearer resource_metadata="...").
	for _, v := range h.Values("Www-Authenticate") {
		if m := resourceMetaRe.FindStringSubmatch(v); m != nil {
			if u, ok := resolve(base, m[1]); ok {
				out = append(out, discover.Candidate{URL: u, Kind: discover.KindAPI, Source: "header", Tag: "resource_metadata", Conf: discover.Declared})
			}
		}
	}
	if v := h.Get("Refresh"); v != "" {
		if i := strings.Index(strings.ToLower(v), "url="); i >= 0 {
			if u, ok := resolve(base, strings.Trim(v[i+4:], `"' `)); ok {
				out = append(out, discover.Candidate{URL: u, Kind: discover.KindLink, Source: "header", Tag: "Refresh", Conf: discover.Declared})
			}
		}
	}
	// Custom headers that carry a location: X-Export-Location, X-Api-Url,
	// X-Next-Page and the like.
	for name, vs := range h {
		if skipHeaders[name] || len(vs) == 0 {
			continue
		}
		ln := strings.ToLower(name)
		if !strings.HasPrefix(ln, "x-") && !strings.Contains(ln, "location") && !strings.Contains(ln, "url") &&
			!strings.Contains(ln, "uri") && !strings.Contains(ln, "endpoint") && !strings.Contains(ln, "href") {
			continue
		}
		v := strings.TrimSpace(vs[0])
		if len(v) < 2 || len(v) > 2048 || strings.ContainsAny(v, " \t<>\",;") {
			continue
		}
		if !(strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") || v[0] == '/' && v[1] != '/') {
			continue
		}
		if u, ok := resolve(base, v); ok {
			out = append(out, discover.Candidate{URL: u, Kind: discover.KindLink, Source: "header", Tag: name, Conf: discover.Inferred})
		}
	}
	for _, name := range []string{"Content-Security-Policy", "Content-Security-Policy-Report-Only"} {
		for _, v := range h.Values(name) {
			for _, dir := range strings.Split(v, ";") {
				f := strings.Fields(dir)
				if len(f) >= 2 && strings.EqualFold(f[0], "report-uri") {
					for _, tok := range f[1:] {
						if u, ok := resolve(base, tok); ok {
							// Browsers POST violation reports there; www.ebay.com names a
							// new one (a report id) on every page, and asking each with GET
							// took 36 of 400 requests.
							out = append(out, discover.Candidate{URL: u, Method: "POST", Kind: discover.KindAPI, Source: "header", Tag: "csp-report-uri", Conf: discover.Declared})
						}
					}
				}
			}
		}
	}
	if v := h.Get("SourceMap"); v != "" {
		if u, ok := resolve(base, v); ok {
			out = append(out, discover.Candidate{URL: u, Kind: discover.KindSourceMap, Source: "header", Tag: "SourceMap", Conf: discover.Declared})
		}
	}
	return out
}

var cssURLRe = regexp.MustCompile(`(?i)url\(\s*['"]?([^'")\s]+)['"]?\s*\)|@import\s+['"]([^'"]+)['"]`)

// CSS returns url(...) and @import references.
// cssCommentRe matches CSS comments, from which nothing is loaded.
var cssCommentRe = regexp.MustCompile(`(?s)/\*.*?\*/`)

// cssMapRe matches the comment that names a style sheet's source map.
var cssMapRe = regexp.MustCompile(`/\*\s*[#@]\s*sourceMappingURL=([^\s*]+)\s*\*/`)

func CSS(body []byte, base *url.URL) []discover.Candidate {
	var out []discover.Candidate
	// The one comment a browser's tools act on: the source map. Bootstrap's
	// style sheet names its map so; the comments were stripped before it was
	// read, and no crawler of the SignalR sample's bench found the map.
	if m := cssMapRe.FindSubmatch(body); m != nil && !bytes.HasPrefix(m[1], []byte("data:")) {
		if u, ok := resolve(base, string(m[1])); ok {
			out = append(out, discover.Candidate{URL: u, Kind: discover.KindSourceMap, Source: "css", Tag: "sourceMappingURL", Conf: discover.Declared})
		}
	}
	body = cssCommentRe.ReplaceAll(body, nil)
	for _, m := range cssURLRe.FindAllSubmatch(body, 2000) {
		ref := string(m[1])
		if ref == "" {
			ref = string(m[2])
		}
		if strings.HasPrefix(ref, "data:") {
			continue
		}
		if u, ok := resolve(base, ref); ok {
			out = append(out, discover.Candidate{URL: u, Kind: discover.KindResource, Source: "css", Tag: "url", Conf: discover.Declared})
		}
	}
	return out
}

// SourceMapSources returns nothing fetchable by itself; it reads a source map
// and returns the embedded original sources so they can be analysed like
// scripts. Only sourcesContent is used; no further requests are implied.
func SourceMapSources(r io.Reader, max int) [][]byte {
	// A minimal streaming-free decode: source maps are JSON objects whose
	// sourcesContent member is an array of strings.
	var sm struct {
		SourcesContent []string `json:"sourcesContent"`
	}
	if err := jsonDecode(r, &sm); err != nil {
		return nil
	}
	var out [][]byte
	for _, s := range sm.SourcesContent {
		if s == "" {
			continue
		}
		out = append(out, []byte(s))
		if len(out) >= max {
			break
		}
	}
	return out
}
