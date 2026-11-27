package render

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// The egress proxy listens on loopback, where any program of the machine
// can reach it: without the password made for the run it serves nothing,
// neither plain requests nor tunnels.
func TestProxyServesOnlyTheBrowserItWasMadeFor(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer site.Close()
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	ask := func(method, target, auth string) int {
		c, err := net.DialTimeout("tcp", px.Addr(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		req := method + " " + target + " HTTP/1.1\r\nHost: " + strings.TrimPrefix(site.URL, "http://") + "\r\n"
		if auth != "" {
			req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(auth)) + "\r\n"
		}
		c.Write([]byte(req + "\r\n"))
		c.SetDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	host := strings.TrimPrefix(site.URL, "http://")
	for _, c := range []struct {
		method, target, auth string
		want                 int
	}{
		{"GET", site.URL + "/", "", http.StatusProxyAuthRequired},
		{"CONNECT", host, "", http.StatusProxyAuthRequired},
		{"GET", site.URL + "/", "pauk:guess", http.StatusProxyAuthRequired},
		{"GET", site.URL + "/", px.Auth(), http.StatusOK},
		{"CONNECT", host, px.Auth(), http.StatusOK},
	} {
		if got := ask(c.method, c.target, c.auth); got != c.want {
			t.Errorf("%s %s with %q: %d, want %d", c.method, c.target, c.auth, got, c.want)
		}
	}
}

// With an upstream proxy the browser's destinations are dialled where the
// address guard cannot see them: Check judges them first.
func TestProxyChecksDestinationsBeforeTheUpstream(t *testing.T) {
	var hits int
	var mu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	}))
	defer up.Close()
	uu, _ := url.Parse(up.URL)
	px, err := StartProxy((&net.Dialer{Timeout: 5 * time.Second}).DialContext, uu)
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	px.Check = func(ctx context.Context, host string, port uint16) error {
		if host == "inside.test" {
			return errors.New("not a public address")
		}
		return nil
	}
	pu, _ := url.Parse("http://" + px.Auth() + "@" + px.Addr())
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 5 * time.Second}
	for _, tc := range []struct {
		target string
		want   int
	}{{"http://inside.test/", http.StatusForbidden}, {"http://outside.test/", http.StatusOK}} {
		resp, err := c.Get(tc.target)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d, want %d", tc.target, resp.StatusCode, tc.want)
		}
	}
	if hits != 1 {
		t.Errorf("upstream asked %d times, want 1", hits)
	}
}
