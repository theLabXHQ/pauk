package fetch

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/netguard"
)

func isGREASE(v uint16) bool { return v&0x0f0f == 0x0a0a }

func impClient(t *testing.T, profile string) *Client {
	t.Helper()
	return New(Config{
		Dialer:    &netguard.Dialer{Policy: &netguard.Policy{AllowPrivate: true}, Timeout: 5 * time.Second},
		Timeout:   5 * time.Second,
		TLSClient: profile,
		MaxBody:   1 << 20,
	})
}

// With a browser profile the ClientHello carries GREASE and a browser's
// cipher list, which Go's own client never sends; the request still works
// and negotiates HTTP/2.
func TestImpersonateSendsBrowserHello(t *testing.T) {
	var mu sync.Mutex
	var greased bool
	var nCiphers int
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "proto=%s", r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			nCiphers = len(h.CipherSuites)
			for _, cs := range h.CipherSuites {
				if isGREASE(cs) {
					greased = true
				}
			}
			mu.Unlock()
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	c := impClient(t, "chrome")
	defer c.Close()
	resp, err := c.Do(context.Background(), http.MethodGet, mustURL(t, srv.URL), PlainHeaders)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !greased {
		t.Errorf("no GREASE cipher in the ClientHello (%d ciphers); impersonation not applied", nCiphers)
	}
	if resp.Status != 200 {
		t.Errorf("status %d", resp.Status)
	}
	if resp.Proto != "HTTP/2.0" {
		t.Errorf("proto %q, want HTTP/2.0", resp.Proto)
	}
	// A self-signed httptest certificate records a TLS problem only if
	// resp.TLS reached checkCert, so this also proves it was populated.
	if len(c.TLSProblems()) == 0 {
		t.Error("resp.TLS was not populated (checkCert never ran)")
	}
}

// "off" keeps Go's handshake: no GREASE.
func TestNoImpersonateNoGREASE(t *testing.T) {
	var mu sync.Mutex
	var greased bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	srv.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		for _, cs := range h.CipherSuites {
			if isGREASE(cs) {
				greased = true
			}
		}
		mu.Unlock()
		return nil, nil
	}}
	srv.StartTLS()
	defer srv.Close()
	c := impClient(t, "off")
	defer c.Close()
	if _, err := c.Do(context.Background(), http.MethodGet, mustURL(t, srv.URL), PlainHeaders); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if greased {
		t.Error("GREASE present without a profile")
	}
}

// A server that offers only HTTP/1.1 is still crawled: the round trip falls
// back from HTTP/2 to HTTP/1.1.
func TestImpersonateFallsBackToHTTP1(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "proto=%s", r.Proto)
	}))
	srv.EnableHTTP2 = false
	srv.StartTLS()
	defer srv.Close()
	c := impClient(t, "firefox")
	defer c.Close()
	resp, err := c.Do(context.Background(), http.MethodGet, mustURL(t, srv.URL), PlainHeaders)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 200 || string(resp.Body) != "proto=HTTP/1.1" {
		t.Errorf("status %d body %q", resp.Status, resp.Body)
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
