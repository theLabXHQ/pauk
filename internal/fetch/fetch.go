// Package fetch performs single HTTP requests for the crawler. It never
// follows redirects: each hop is returned so the caller can apply scope,
// address and budget checks to it.
package fetch

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theLabXHQ/pauk/internal/netguard"
)

// Config configures a Client.
type Config struct {
	Dialer         *netguard.Dialer
	Timeout        time.Duration // whole request, including body
	HeaderTimeout  time.Duration
	MaxBody        int64
	PerHostConns   int
	MaxIdleConns   int
	UserAgent      string
	Headers        http.Header // sent on every in-scope request
	TLSStrict      bool        // refuse invalid certificates
	DisableHTTP2   bool
	Proxy          *url.URL
	DisableKeepAlv bool
	NoCookies      bool // do not keep cookies between requests
	// TLSClient, when set to a browser name (see TLSProfiles), sends that
	// browser's TLS ClientHello through utls instead of Go's. Ignored with
	// a proxy, where the handshake would be to the proxy.
	TLSClient string
	// Profile selects the set of headers every request carries: "" for the
	// plain default, "browser" for the headers a desktop Chrome sends on a
	// navigation. The User-Agent is set separately.
	Profile string
}

// Response is a completed exchange.
type Response struct {
	Status      int
	Header      http.Header
	Body        []byte
	Truncated   bool // body was longer than MaxBody
	Proto       string
	Elapsed     time.Duration // until headers
	Total       time.Duration
	ContentType string // lower-case media type without parameters
	ReqHeader   http.Header
	Started     time.Time
	// Remote is the address the connection went to: the server, or the
	// proxy when one is configured.
	Remote string
}

// Class is a coarse error class that drives retry and pacing decisions.
type Class string

const (
	ClassNone     Class = ""
	ClassBlocked  Class = "blocked-by-guard"
	ClassDNS      Class = "dns"
	ClassConnect  Class = "connect"
	ClassTLS      Class = "tls"
	ClassTimeout  Class = "timeout"
	ClassReset    Class = "reset"
	ClassProtocol Class = "protocol"
	ClassCanceled Class = "canceled"
)

// Retryable reports whether a failure of this class is worth retrying.
func (c Class) Retryable() bool {
	switch c {
	case ClassConnect, ClassTimeout, ClassReset, ClassDNS:
		return true
	}
	return false
}

// Client is safe for concurrent use.
type Client struct {
	cfg Config
	hc  *http.Client
	tr  *http.Transport

	tlsMu   sync.Mutex
	tlsBad  map[string]string // host -> verification error
	tlsSeen map[string]struct{}
	certOK  map[string]bool // host:port -> certificate verified, for CertOK
	bufs    sync.Pool
	imp     *impersonator // non-nil when a TLS client profile is active
}

// New builds a Client.
func New(cfg Config) *Client {
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 4 << 20
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.HeaderTimeout <= 0 {
		cfg.HeaderTimeout = cfg.Timeout
	}
	if cfg.PerHostConns <= 0 {
		cfg.PerHostConns = 8
	}
	if cfg.MaxIdleConns <= 0 {
		cfg.MaxIdleConns = 512
	}
	c := &Client{cfg: cfg, tlsBad: map[string]string{}, tlsSeen: map[string]struct{}{}}
	c.bufs.New = func() any { return new(bytes.Buffer) }
	tr := &http.Transport{
		DialContext:            cfg.Dialer.DialContext,
		ForceAttemptHTTP2:      !cfg.DisableHTTP2, // a custom DialContext otherwise disables HTTP/2
		MaxIdleConns:           cfg.MaxIdleConns,
		MaxIdleConnsPerHost:    cfg.PerHostConns,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  cfg.HeaderTimeout,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 256 << 10,
		DisableKeepAlives:      cfg.DisableKeepAlv,
		TLSClientConfig: &tls.Config{
			// Strict mode lets the handshake verify. Otherwise any
			// certificate is accepted and checkCert records the problem.
			InsecureSkipVerify: !cfg.TLSStrict,
			ClientSessionCache: tls.NewLRUClientSessionCache(1024),
		},
	}
	if cfg.DisableHTTP2 {
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	if cfg.Proxy != nil {
		tr.Proxy = http.ProxyURL(cfg.Proxy)
	}
	c.tr = tr
	var jar http.CookieJar
	if !cfg.NoCookies {
		// Cookies a site sets are kept and sent back by the usual domain
		// rules, as a browser would: session and consent gates depend on it.
		jar = newJar()
	}
	c.hc = &http.Client{
		Jar:       jar,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if id, ok := helloID(cfg.TLSClient); ok && cfg.Proxy == nil {
		c.imp = c.newImpersonator(id)
		c.hc.Transport = c.imp
	}
	return c
}

// proxiedTarget applies the address policy to the target of a request that
// goes through a proxy (see netguard.Dialer.CheckProxied).
func (c *Client) proxiedTarget(ctx context.Context, u *url.URL) error {
	if c.cfg.Proxy == nil {
		return nil
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" || u.Scheme == "wss" {
			port = "443"
		}
	}
	pn, _ := strconv.ParseUint(port, 10, 16)
	return c.cfg.Dialer.CheckProxied(ctx, u.Hostname(), uint16(pn))
}

// checkCert verifies the certificate chain a response arrived over, once per
// host, and records the result. In the default (non-strict) mode the
// handshake accepts any certificate so that misconfigured hosts can still be
// crawled; this is where the problem is noticed instead of silently ignored.
func (c *Client) checkCert(host string, cs *tls.ConnectionState) {
	if cs == nil || len(cs.PeerCertificates) == 0 {
		return
	}
	c.tlsMu.Lock()
	_, done := c.tlsSeen[host]
	c.tlsSeen[host] = struct{}{}
	c.tlsMu.Unlock()
	if done {
		return
	}
	opts := x509.VerifyOptions{DNSName: host, Intermediates: x509.NewCertPool()}
	for _, cert := range cs.PeerCertificates[1:] {
		opts.Intermediates.AddCert(cert)
	}
	if _, err := cs.PeerCertificates[0].Verify(opts); err != nil {
		c.tlsMu.Lock()
		c.tlsBad[host] = err.Error()
		c.tlsMu.Unlock()
	}
}

// TLSProblems returns the hosts whose certificate did not verify.
func (c *Client) TLSProblems() map[string]string {
	c.tlsMu.Lock()
	defer c.tlsMu.Unlock()
	out := make(map[string]string, len(c.tlsBad))
	for k, v := range c.tlsBad {
		out[k] = v
	}
	return out
}

// TLSVerified reports whether host's certificate verified (true when unknown).
func (c *Client) TLSVerified(host string) bool {
	c.tlsMu.Lock()
	_, bad := c.tlsBad[host]
	c.tlsMu.Unlock()
	return !bad
}

// HasCookies reports whether requests to u would carry cookies, whether
// given to the client or set by the site during the crawl.
func (c *Client) HasCookies(u *url.URL) bool {
	return c.hc.Jar != nil && len(c.hc.Jar.Cookies(u)) > 0
}

// SetCookies gives the client a session: the cookies are sent to the hosts
// they belong to, and cookies that responses set are kept from then on. It
// must be called before the first request.
func (c *Client) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if c.hc.Jar == nil {
		c.hc.Jar = newJar()
	}
	c.hc.Jar.SetCookies(u, cookies)
}

// SetHeader adds a header to every request that carries credentials. It must
// be called before the first request.
func (c *Client) SetHeader(name, value string) {
	if c.cfg.Headers == nil {
		c.cfg.Headers = http.Header{}
	}
	c.cfg.Headers.Set(name, value)
}

// CertOK reports whether host presents a certificate that verifies. The
// answer is found with one extra handshake per host and then remembered. It
// is asked before credentials are sent, because the crawl itself accepts
// invalid certificates.
func (c *Client) CertOK(ctx context.Context, u *url.URL) bool {
	if u.Scheme != "https" {
		return true
	}
	host := u.Hostname()
	c.tlsMu.Lock()
	ok, known := c.certOK[u.Host]
	c.tlsMu.Unlock()
	if known {
		return ok
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(host, "443")
	}
	raw, err := c.cfg.Dialer.DialContext(ctx, "tcp", addr)
	if err == nil {
		tc := tls.Client(raw, &tls.Config{ServerName: host})
		err = tc.HandshakeContext(ctx)
		raw.Close()
	}
	if ctx.Err() != nil {
		return false // unknown; ask again next time
	}
	c.tlsMu.Lock()
	if c.certOK == nil {
		c.certOK = map[string]bool{}
	}
	c.certOK[u.Host] = err == nil
	if err != nil {
		c.tlsBad[host] = err.Error()
	}
	c.tlsMu.Unlock()
	return err == nil
}

// Close releases idle connections.
func (c *Client) Close() {
	c.tr.CloseIdleConnections()
	if c.imp != nil {
		c.imp.close()
	}
}

// How much of the user's configured headers a request carries.
const (
	NoHeaders    = 0 // none: a request to a host outside the scope
	PlainHeaders = 1 // all but credentials
	AllHeaders   = 2 // everything
)

// Sensitive reports whether a header name carries a credential.
func Sensitive(name string) bool {
	n := strings.ToLower(name)
	for _, w := range []string{"cookie", "authorization", "token", "auth", "key", "secret", "session", "password", "credential"} {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// Do performs one request. headers is NoHeaders, PlainHeaders or AllHeaders.
func (c *Client) Do(ctx context.Context, method string, u *url.URL, headers int) (*Response, error) {
	return c.DoBody(ctx, method, u, headers, "", nil)
}

// DoBody is Do with a request body of the given content type.
func (c *Client) DoBody(ctx context.Context, method string, u *url.URL, headers int, contentType string, body []byte) (*Response, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	if method == "" {
		method = http.MethodGet
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	var remote string
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(ci httptrace.GotConnInfo) {
		if a, ok := ci.Conn.RemoteAddr().(*net.TCPAddr); ok {
			remote = a.IP.String()
		}
	}})
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if c.cfg.Profile == "browser" {
		for k, v := range browserHeaders {
			req.Header.Set(k, v)
		}
	}
	if headers != NoHeaders {
		for k, vs := range c.cfg.Headers {
			if headers == AllHeaders || !Sensitive(k) {
				req.Header[k] = vs
			}
		}
	}
	if err := c.proxiedTarget(ctx, u); err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.TLS != nil && !c.cfg.TLSStrict {
		c.checkCert(u.Hostname(), resp.TLS)
	}
	r := &Response{
		Status:    resp.StatusCode,
		Header:    resp.Header,
		Proto:     resp.Proto,
		Elapsed:   time.Since(start),
		ReqHeader: req.Header,
		Started:   start,
		Remote:    remote,
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		if i := strings.IndexByte(ct, ';'); i >= 0 {
			ct = ct[:i]
		}
		r.ContentType = strings.ToLower(strings.TrimSpace(ct))
	}
	if r.ContentType == "text/event-stream" {
		// A stream does not end; what arrives in a short while is read.
		t := time.AfterFunc(StreamWait, func() { resp.Body.Close() })
		defer t.Stop()
	}
	buf := c.bufs.Get().(*bytes.Buffer)
	buf.Reset()
	_, rerr := buf.ReadFrom(io.LimitReader(resp.Body, c.cfg.MaxBody+1))
	if int64(buf.Len()) > c.cfg.MaxBody {
		r.Truncated = true
		buf.Truncate(int(c.cfg.MaxBody))
		// Not draining: closing drops the connection, which is cheaper than
		// reading an arbitrarily large remainder.
	}
	resp.Body.Close()
	r.Body = append([]byte(nil), buf.Bytes()...)
	if buf.Cap() <= 1<<20 { // do not let the pool retain large buffers
		c.bufs.Put(buf)
	}
	r.Total = time.Since(start)
	if rerr != nil && len(r.Body) == 0 {
		return nil, rerr
	}
	if rerr != nil {
		r.Truncated = true
	}
	return r, nil
}

// Classify maps an error from Do to a Class.
func Classify(err error) Class {
	if err == nil {
		return ClassNone
	}
	if errors.Is(err, netguard.ErrBlocked) {
		return ClassBlocked
	}
	if errors.Is(err, context.Canceled) {
		return ClassCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ClassTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return ClassDNS
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ClassTimeout
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "tls:"), strings.Contains(s, "x509:"), strings.Contains(s, "certificate"):
		return ClassTLS
	case strings.Contains(s, "connection refused"), strings.Contains(s, "no route to host"),
		strings.Contains(s, "network is unreachable"):
		return ClassConnect
	case strings.Contains(s, "connection reset"), strings.Contains(s, "EOF"), strings.Contains(s, "broken pipe"):
		return ClassReset
	}
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" {
		return ClassConnect
	}
	return ClassProtocol
}

// RetryAfter parses a Retry-After header (seconds or HTTP date). It returns 0
// when absent or invalid, and caps the result at max.
func RetryAfter(h http.Header, max time.Duration) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	var d time.Duration
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		d = time.Duration(n) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = time.Until(t)
	}
	if d < 0 {
		return 0
	}
	if d > max {
		d = max
	}
	return d
}

// BrowserUserAgent is the User-Agent that goes with the "browser" profile.
const BrowserUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"

// browserHeaders are what a desktop Chrome adds to a top-level navigation.
// They make the request look ordinary to filters that only check headers;
// the TLS handshake still is Go's.
var browserHeaders = map[string]string{
	"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8",
	"Sec-Ch-Ua":                 `"Chromium";v="141", "Not?A_Brand";v="8"`,
	"Sec-Ch-Ua-Mobile":          "?0",
	"Sec-Ch-Ua-Platform":        `"Linux"`,
	"Sec-Fetch-Dest":            "document",
	"Sec-Fetch-Mode":            "navigate",
	"Sec-Fetch-Site":            "none",
	"Sec-Fetch-User":            "?1",
	"Upgrade-Insecure-Requests": "1",
}
