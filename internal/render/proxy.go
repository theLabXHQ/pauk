package render

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// DialFunc dials a TCP connection; PAUK passes its address-guarded dialer.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Proxy is a loopback forward proxy that is the browser's only way out.
// Every connection the browser makes is dialled by PAUK's guarded dialer, so
// a rendered page cannot reach private or cloud-metadata addresses any more
// than the HTTP engine can, DNS rebinding included.
type Proxy struct {
	ln       net.Listener
	srv      *http.Server
	dial     DialFunc
	tr       *http.Transport
	upstream *url.URL
	// auth is the Proxy-Authorization a client must send: a password made
	// for this run, which only the browser PAUK starts is given, so that
	// other programs on the machine cannot use the proxy.
	user, pass string
	auth       []byte
	// AllowMethod, when set, decides whether a plain-HTTP request with a
	// method other than GET, HEAD or OPTIONS may pass. Requests the page
	// sends while it is open are already judged through the DevTools
	// protocol; this catches those sent while a page is being torn down
	// (beacons, keep-alive requests), which outlive that interception.
	// Unset: all pass, and only the interception judges.
	AllowMethod func(method string, u *url.URL) bool
	// Check, when set, judges the destination of a request that leaves
	// through the upstream proxy, which dials it where the address guard
	// cannot see. Without an upstream proxy the guarded dialer judges.
	Check func(ctx context.Context, host string, port uint16) error
}

// StartProxy listens on a random loopback port. With an upstream proxy, the
// browser's traffic leaves through it, like the HTTP engine's; the address
// guard then applies to the upstream proxy, not to the final destination.
func StartProxy(dial DialFunc, upstream ...*url.URL) (*Proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		ln.Close()
		return nil, err
	}
	p := &Proxy{ln: ln, dial: dial, user: "pauk", pass: hex.EncodeToString(key[:])}
	p.auth = []byte("Basic " + base64.StdEncoding.EncodeToString([]byte(p.user+":"+p.pass)))
	if len(upstream) > 0 && upstream[0] != nil {
		p.upstream = upstream[0]
	}
	p.tr = &http.Transport{
		DialContext:           dial,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	if p.upstream != nil {
		p.tr.Proxy = http.ProxyURL(p.upstream)
	}
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 15 * time.Second}
	go p.srv.Serve(ln)
	return p, nil
}

// Addr returns host:port for --proxy-server.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// Auth returns "user:password" for the browser, which must authenticate.
func (p *Proxy) Auth() string { return p.user + ":" + p.pass }

// Close stops the proxy.
func (p *Proxy) Close() {
	p.srv.Close()
	p.tr.CloseIdleConnections()
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), p.auth) != 1 {
		w.Header().Set("Proxy-Authenticate", `Basic realm="pauk"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.tunnel(w, r)
		return
	}
	if !r.URL.IsAbs() {
		http.Error(w, "proxy requests only", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		if p.AllowMethod != nil && !p.AllowMethod(r.Method, r.URL) {
			http.Error(w, "method not allowed by the crawler", http.StatusForbidden)
			return
		}
	}
	if err := p.checkUpstream(r.Context(), r.URL.Host, r.URL.Scheme); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	resp, err := p.tr.RoundTrip(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vs := range resp.Header {
		w.Header()[k] = vs
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// checkUpstream applies Check to hostport when there is an upstream proxy.
func (p *Proxy) checkUpstream(ctx context.Context, hostport, scheme string) error {
	if p.upstream == nil || p.Check == nil {
		return nil
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host, port = hostport, "80"
		if scheme == "https" {
			port = "443"
		}
	}
	pn, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return fmt.Errorf("bad port in %q", hostport)
	}
	return p.Check(ctx, host, uint16(pn))
}

func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request) {
	if err := p.checkUpstream(r.Context(), r.Host, "https"); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	up, err := p.connect(ctx, r.Host)
	cancel()
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	down, _, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	down.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	var once sync.Once
	closeBoth := func() { once.Do(func() { up.Close(); down.Close() }) }
	go func() { io.Copy(up, down); closeBoth() }()
	go func() { io.Copy(down, up); closeBoth() }()
}

// connect opens a TCP path to target: directly, or as a CONNECT tunnel
// through the upstream proxy.
func (p *Proxy) connect(ctx context.Context, target string) (net.Conn, error) {
	if p.upstream == nil {
		return p.dial(ctx, "tcp", target)
	}
	addr := p.upstream.Host
	if p.upstream.Port() == "" {
		port := "80"
		if p.upstream.Scheme == "https" {
			port = "443"
		}
		addr = net.JoinHostPort(p.upstream.Hostname(), port)
	}
	c, err := p.dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if p.upstream.Scheme == "https" {
		tc := tls.Client(c, &tls.Config{ServerName: p.upstream.Hostname()})
		if err := tc.HandshakeContext(ctx); err != nil {
			c.Close()
			return nil, err
		}
		c = tc
	}
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if u := p.upstream.User; u != nil {
		pw, _ := u.Password()
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(u.Username()+":"+pw)) + "\r\n"
	}
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	}
	if _, err := c.Write([]byte(req + "\r\n")); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		c.Close()
		return nil, fmt.Errorf("upstream proxy refused CONNECT to %s: %s", target, resp.Status)
	}
	c.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		c.Close()
		return nil, fmt.Errorf("upstream proxy sent data before the tunnel was used")
	}
	return c, nil
}
