package fetch

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

// TLS impersonation. By default PAUK's TLS handshake is Go's, whose
// ClientHello (cipher list, extensions, curves, no GREASE) is an easy
// fingerprint: bot-management edges such as Cloudflare read it (a "JA3"
// hash) and may refuse a client that is plainly not a browser. With
// Config.TLSClient set, the handshake sends a real browser's ClientHello
// instead, through the utls library. This is the same "present as a real
// browser" approach as the browser header profile, one layer down. It does
// not solve or defeat a challenge: a CAPTCHA, a proof-of-work interstitial
// or a JavaScript challenge that is actually served is still recognised and
// listed, never passed.

// helloID maps a profile name to a utls ClientHello. The second value is
// false for "off" (no impersonation) and for an unknown name.
func helloID(name string) (utls.ClientHelloID, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "off", "go":
		return utls.ClientHelloID{}, false
	case "chrome":
		return utls.HelloChrome_Auto, true
	case "firefox":
		return utls.HelloFirefox_Auto, true
	case "safari":
		return utls.HelloSafari_Auto, true
	case "edge":
		return utls.HelloEdge_Auto, true
	case "ios":
		return utls.HelloIOS_Auto, true
	case "random", "randomized":
		return utls.HelloRandomizedALPN, true
	}
	return utls.ClientHelloID{}, false
}

// TLSProfiles are the accepted Config.TLSClient values, for help text and
// validation.
var TLSProfiles = []string{"off", "chrome", "firefox", "safari", "edge", "ios", "random"}

// errNotH2 is returned by the HTTP/2 transport's dial when the server did
// not negotiate HTTP/2 over the impersonated handshake, so the round trip
// falls back to HTTP/1.1.
var errNotH2 = errors.New("fetch: server did not negotiate HTTP/2")

// utlsConn adapts a utls connection to what net/http and x/net/http2 look
// for: a ConnectionState returning crypto/tls's type. It also lets
// checkCert see the peer certificates and resp.TLS be populated as usual.
type utlsConn struct {
	*utls.UConn
}

func (c *utlsConn) ConnectionState() tls.ConnectionState {
	s := c.UConn.ConnectionState()
	return tls.ConnectionState{
		Version:            s.Version,
		HandshakeComplete:  s.HandshakeComplete,
		CipherSuite:        s.CipherSuite,
		NegotiatedProtocol: s.NegotiatedProtocol,
		ServerName:         s.ServerName,
		PeerCertificates:   s.PeerCertificates,
		VerifiedChains:     s.VerifiedChains,
	}
}

// impersonator is a RoundTripper that sends a browser ClientHello. It keeps
// one HTTP/2 transport and one HTTP/1.1 transport, both dialing through the
// guarded dialer and utls; it tries HTTP/2 first and remembers the hosts
// that answered only HTTP/1.1.
type impersonator struct {
	h1     *http.Transport
	h2     *http2.Transport
	mu     sync.Mutex
	h1Only map[string]bool
	noH2   bool // --http1
}

// newImpersonator builds the transport for a profile. It is only reached
// when helloID returned ok, so id is a real browser hello.
func (c *Client) newImpersonator(id utls.ClientHelloID) *impersonator {
	im := &impersonator{h1Only: map[string]bool{}, noH2: c.cfg.DisableHTTP2}
	dial := func(requireH2 bool) func(context.Context, string, string) (net.Conn, error) {
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			return c.dialUTLS(ctx, network, addr, id, requireH2)
		}
	}
	im.h1 = &http.Transport{
		DialContext:            c.cfg.Dialer.DialContext, // plain http:// needs no TLS
		DialTLSContext:         dial(false),
		MaxIdleConns:           c.cfg.MaxIdleConns,
		MaxIdleConnsPerHost:    c.cfg.PerHostConns,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  c.cfg.HeaderTimeout,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 256 << 10,
		DisableKeepAlives:      c.cfg.DisableKeepAlv,
		// A utls connection is not a *tls.Conn, so the standard HTTP/2
		// upgrade would panic; HTTP/2 is handled by im.h2 instead.
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	im.h2 = &http2.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return c.dialUTLS(ctx, network, addr, id, true)
		},
		ReadIdleTimeout: 30 * time.Second,
	}
	return im
}

// dialUTLS dials through the guarded dialer and performs a browser-shaped
// TLS handshake. With requireH2 it insists on HTTP/2 (so the HTTP/2
// transport falls back cleanly when a host offers only HTTP/1.1).
func (c *Client) dialUTLS(ctx context.Context, network, addr string, id utls.ClientHelloID, requireH2 bool) (net.Conn, error) {
	raw, err := c.cfg.Dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	u := utls.UClient(raw, &utls.Config{
		ServerName:         host,
		InsecureSkipVerify: !c.cfg.TLSStrict,
	}, id)
	if err := u.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	if requireH2 && u.ConnectionState().NegotiatedProtocol != http2.NextProtoTLS {
		u.Close()
		return nil, errNotH2
	}
	return &utlsConn{UConn: u}, nil
}

func (im *impersonator) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || im.noH2 {
		return im.h1.RoundTrip(req)
	}
	host := req.URL.Host
	im.mu.Lock()
	only := im.h1Only[host]
	im.mu.Unlock()
	if !only {
		resp, err := im.h2.RoundTrip(req)
		if err == nil {
			return resp, nil
		}
		if !errors.Is(err, errNotH2) {
			return nil, err
		}
		im.mu.Lock()
		im.h1Only[host] = true
		im.mu.Unlock()
	}
	return im.h1.RoundTrip(req)
}

func (im *impersonator) close() {
	im.h1.CloseIdleConnections()
	im.h2.CloseIdleConnections()
}
