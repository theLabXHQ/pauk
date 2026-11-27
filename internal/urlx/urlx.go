// Package urlx implements PAUK's three-key URL model.
//
// For every URL the crawler keeps:
//   - the fetch URL: what is actually requested, changed as little as possible;
//   - the dedup key: a hash of a canonical form, used only to decide "seen";
//   - the template key: the URL with variable parts replaced by typed
//     placeholders, used for budgets and novelty.
//
// Normalization never changes what is requested.
package urlx

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/url"
	"sort"
	"strings"

	"golang.org/x/net/idna"
)

// ErrUnsupported is returned for URLs that are not http or https.
var ErrUnsupported = errors.New("unsupported scheme")

// Parse parses an absolute http(s) URL and applies the safe normalizations
// that every HTTP client applies anyway: lower-case scheme and host, IDNA
// host, default port removed, fragment removed, empty path becomes "/".
func Parse(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, ErrUnsupported
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return nil, errors.New("empty host")
	}
	if !isASCII(host) {
		if a, err := idna.Lookup.ToASCII(host); err == nil {
			host = a
		}
	}
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") { // IPv6 literal
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	u.Host = host
	u.Fragment = ""
	u.RawFragment = ""
	if u.Path == "" {
		u.Path = "/"
		u.RawPath = ""
	}
	u.RawQuery = escapeQuery(u.RawQuery)
	return u, nil
}

// escapeQuery percent-encodes the characters a browser encodes in a query
// string before sending it and that net/url leaves as they are. A raw space
// would otherwise end the request line early.
func escapeQuery(q string) string {
	n := 0
	for i := 0; i < len(q); i++ {
		switch c := q[i]; {
		case c <= ' ' || c == '"' || c == '<' || c == '>' || c == 0x7f:
			n++
		}
	}
	if n == 0 {
		return q
	}
	const hex = "0123456789ABCDEF"
	b := make([]byte, 0, len(q)+2*n)
	for i := 0; i < len(q); i++ {
		switch c := q[i]; {
		case c <= ' ' || c == '"' || c == '<' || c == '>' || c == 0x7f:
			b = append(b, '%', hex[c>>4], hex[c&15])
		default:
			b = append(b, c)
		}
	}
	return string(b)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// HostKey identifies the connection target: scheme://host[:port].
func HostKey(u *url.URL) string { return u.Scheme + "://" + u.Host }

// CanonOptions selects the unsafe normalizations applied to the dedup key.
type CanonOptions struct {
	SortQuery   bool     // treat ?a=1&b=2 and ?b=2&a=1 as the same
	DropParams  []string // parameter names removed from the key (e.g. utm_source)
	IgnoreSlash bool     // treat /a and /a/ as the same
}

// Canonical returns the canonical string used for deduplication.
func Canonical(u *url.URL, o CanonOptions) string {
	var b strings.Builder
	b.Grow(len(u.Host) + len(u.Path) + len(u.RawQuery) + 10)
	b.WriteString(u.Scheme)
	b.WriteString("://")
	b.WriteString(u.Host)
	p := normEscapes(u.EscapedPath())
	p = removeDotSegments(p)
	// A session id carried as a path parameter names the visitor, not the page.
	if i := strings.IndexByte(p, ';'); i >= 0 {
		if l := strings.ToLower(p[i:]); strings.HasPrefix(l, ";jsessionid=") || strings.HasPrefix(l, ";phpsessid=") {
			p = p[:i]
		}
	}
	if o.IgnoreSlash && len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	b.WriteString(p)
	q := u.RawQuery
	if q != "" {
		if o.SortQuery || len(o.DropParams) > 0 {
			parts := strings.Split(q, "&")
			kept := parts[:0]
			for _, kv := range parts {
				if kv == "" {
					continue
				}
				name := kv
				if i := strings.IndexByte(kv, '='); i >= 0 {
					name = kv[:i]
				}
				if contains(o.DropParams, strings.ToLower(name)) {
					continue
				}
				kept = append(kept, kv)
			}
			if o.SortQuery {
				sort.Strings(kept)
			}
			q = strings.Join(kept, "&")
		}
		if q != "" {
			b.WriteByte('?')
			b.WriteString(normEscapes(q))
		}
	}
	return b.String()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// normEscapes upper-cases percent-escapes and decodes escapes of unreserved
// characters (RFC 3986 section 6.2.2).
func normEscapes(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			v := unhex(s[i+1])<<4 | unhex(s[i+2])
			if isUnreserved(v) {
				b.WriteByte(v)
			} else {
				b.WriteByte('%')
				b.WriteByte(upperHex(s[i+1]))
				b.WriteByte(upperHex(s[i+2]))
			}
			i += 2
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}
func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}
func upperHex(c byte) byte {
	if c >= 'a' && c <= 'f' {
		return c - 32
	}
	return c
}
func isUnreserved(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// removeDotSegments implements RFC 3986 section 5.2.4, preserving a trailing slash.
func removeDotSegments(p string) string {
	if !strings.Contains(p, "/.") {
		return p
	}
	segs := strings.Split(p, "/")
	out := make([]string, 0, len(segs))
	for i, s := range segs {
		last := i == len(segs)-1
		switch s {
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
			out = append(out, s)
		}
	}
	r := strings.Join(out, "/")
	if !strings.HasPrefix(r, "/") {
		r = "/" + r
	}
	return r
}

// Hasher derives dedup keys. The key is per run so that a hostile site cannot
// precompute colliding URLs; it is stored with the run state so that a resumed
// run derives the same keys.
type Hasher struct {
	Key [16]byte
}

// Sum returns the 64-bit dedup key for a request identity.
func (h *Hasher) Sum(method, canonical string, body []byte) uint64 {
	d := sha256.New()
	d.Write(h.Key[:])
	if method == "" {
		method = "GET"
	}
	d.Write([]byte(method))
	d.Write([]byte{0})
	d.Write([]byte(canonical))
	if len(body) > 0 {
		d.Write([]byte{0})
		d.Write(body)
	}
	var sum [sha256.Size]byte
	return binary.LittleEndian.Uint64(d.Sum(sum[:0]))
}

// Template returns the path with variable-looking segments replaced by typed
// placeholders, followed by the sorted query parameter names, and reports
// whether the URL has a query string.
//
//	/users/123/posts/9f8e...  ->  /users/{int}/posts/{hash}
//	/cal?m=3&y=2026           ->  /cal?m&y
func Template(u *url.URL) (tmpl string, hasQuery bool) {
	var b strings.Builder
	p := u.EscapedPath()
	b.Grow(len(p) + 16)
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			if i > start {
				b.WriteString(typeSegment(p[start:i]))
			}
			if i < len(p) {
				b.WriteByte('/')
			}
			start = i + 1
		}
	}
	if u.RawQuery != "" {
		hasQuery = true
		parts := strings.Split(u.RawQuery, "&")
		names := make([]string, 0, len(parts))
		for _, kv := range parts {
			if kv == "" {
				continue
			}
			if i := strings.IndexByte(kv, '='); i >= 0 {
				kv = kv[:i]
			}
			names = append(names, kv)
		}
		sort.Strings(names)
		b.WriteByte('?')
		for i, n := range names {
			if i > 0 && n == names[i-1] {
				continue
			}
			if i > 0 {
				b.WriteByte('&')
			}
			b.WriteString(n)
		}
	}
	return b.String(), hasQuery
}

// typeSegment replaces a path segment by a placeholder when it looks like an
// identifier value. A file extension is kept: "123.html" -> "{int}.html".
func typeSegment(seg string) string {
	ext := ""
	if i := strings.LastIndexByte(seg, '.'); i > 0 && len(seg)-i <= 6 {
		ext = seg[i:]
		seg = seg[:i]
	}
	switch {
	case isDigits(seg):
		return "{int}" + ext
	case isUUID(seg):
		return "{uuid}" + ext
	case isDate(seg):
		return "{date}" + ext
	case len(seg) >= 16 && isHexString(seg):
		return "{hash}" + ext
	}
	return seg + ext
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isHex(s[i]) {
			return false
		}
	}
	return true
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if s[i] != '-' {
				return false
			}
		} else if !isHex(s[i]) {
			return false
		}
	}
	return true
}

// isDate matches YYYY-MM-DD.
func isDate(s string) bool {
	return len(s) == 10 && s[4] == '-' && s[7] == '-' &&
		isDigits(s[:4]) && isDigits(s[5:7]) && isDigits(s[8:])
}

// Ext returns the lower-case file extension of the URL path without the dot,
// or "".
func Ext(u *url.URL) string {
	p := u.Path
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		p = p[i+1:]
	}
	if i := strings.LastIndexByte(p, '.'); i >= 0 && len(p)-i <= 8 {
		return strings.ToLower(p[i+1:])
	}
	return ""
}
