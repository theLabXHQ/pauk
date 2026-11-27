package engine

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ImportCookie is one cookie of a session exported from a browser.
type ImportCookie struct {
	Domain     string // host, without a leading dot
	Subdomains bool   // also sent to the domain's subdomains
	Path       string
	Secure     bool
	Expires    time.Time // zero for a session cookie
	Name       string
	Value      string
}

// ParseCookiesTxt reads the Netscape cookies.txt format that browser
// extensions and curl write: domain, include-subdomains, path, secure,
// expiry (Unix seconds), name and value, separated by tabs. Lines starting
// with #HttpOnly_ are cookies too; other # lines are comments.
func ParseCookiesTxt(r io.Reader) ([]ImportCookie, error) {
	var out []ImportCookie
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimRight(sc.Text(), "\r")
		line = strings.TrimPrefix(line, "#HttpOnly_")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) == 6 {
			f = append(f, "") // a cookie with an empty value
		}
		if len(f) != 7 {
			return nil, fmt.Errorf("line %d: want 7 tab-separated fields, got %d", n, len(f))
		}
		c := ImportCookie{
			Domain:     strings.ToLower(strings.TrimPrefix(f[0], ".")),
			Subdomains: strings.EqualFold(f[1], "TRUE") || strings.HasPrefix(f[0], "."),
			Path:       f[2],
			Secure:     strings.EqualFold(f[3], "TRUE"),
			Name:       f[5],
			Value:      f[6],
		}
		if exp, err := strconv.ParseInt(f[4], 10, 64); err == nil && exp > 0 {
			c.Expires = time.Unix(exp, 0)
		}
		if c.Domain == "" || c.Name == "" {
			return nil, fmt.Errorf("line %d: no domain or name", n)
		}
		out = append(out, c)
	}
	return out, sc.Err()
}

// importCookies puts the configured cookies into the client's jar. Only
// cookies of a host in scope are taken, so that a whole browser export may
// be given without sending its other sessions anywhere; expired ones are
// skipped. Their values are redacted from the output like other session
// identifiers.
func (e *Engine) importCookies() {
	if len(e.cfg.Cookies) == 0 {
		return
	}
	now := time.Now()
	took, expired, outside := 0, 0, 0
	for _, c := range e.cfg.Cookies {
		if !c.Expires.IsZero() && c.Expires.Before(now) {
			expired++
			continue
		}
		scheme := "http"
		if c.Secure {
			scheme = "https"
		}
		u := &url.URL{Scheme: scheme, Host: c.Domain, Path: "/"}
		if ok, _ := e.scope.Decide(u); !ok {
			outside++
			continue
		}
		hc := &http.Cookie{Name: c.Name, Value: c.Value, Path: c.Path, Secure: c.Secure}
		if c.Subdomains {
			hc.Domain = c.Domain
		}
		if !c.Expires.IsZero() {
			hc.Expires = c.Expires
		}
		if len(c.Value) >= 16 {
			e.red.add(c.Value)
		}
		e.client.SetCookies(u, []*http.Cookie{hc})
		took++
	}
	e.cfg.Logf("cookies: %d taken for hosts in scope, %d of other hosts left out, %d expired", took, outside, expired)
}
