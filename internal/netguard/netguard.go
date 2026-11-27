// Package netguard decides, at connect time, which IP addresses PAUK may
// talk to, and provides a caching dialer that enforces the decision.
//
// The check runs on the address the socket is about to connect to, so it
// cannot be bypassed by odd host spellings, redirects or DNS rebinding.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrBlocked is wrapped by every refusal.
var ErrBlocked = errors.New("blocked by address guard")

var (
	metadataAddrs = []netip.Addr{
		netip.MustParseAddr("169.254.169.254"), // AWS, GCP, Azure, others
		netip.MustParseAddr("169.254.170.2"),   // AWS ECS task metadata
		netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud
		netip.MustParseAddr("fd00:ec2::254"),   // AWS IPv6
		netip.MustParseAddr("168.63.129.16"),   // Azure WireServer (a public address)
		netip.MustParseAddr("192.0.0.192"),     // Oracle Cloud
	}
	// Whole ranges that hold metadata services: link-local IPv4 (AWS ECS and
	// EKS Pod Identity sit beside 169.254.169.254) and AWS's IPv6 block.
	metadataNets = []netip.Prefix{
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("fd00:ec2::/64"),
	}
	metadataHosts = map[string]bool{
		"metadata.google.internal": true,
		"metadata.azure.internal":  true,
		"metadata":                 true,
	}
	nonPublic = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("240.0.0.0/4"),
	}
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
)

// Policy is the address policy. The zero value blocks everything that is not
// a public unicast address.
type Policy struct {
	AllowPrivate  bool
	AllowMetadata bool

	mu      sync.RWMutex
	allowed map[netip.AddrPort]bool // exact address and port allowed by the seed exception
	nets    []netip.Prefix          // --allow-cidr
}

// AllowAddr permits one exact address and port (the seed exception). Other
// ports of a non-public address stay blocked: a target on 10.0.0.5:443 must
// not be able to send the crawler to 10.0.0.5:6379.
func (p *Policy) AllowAddr(a netip.Addr, port uint16) {
	p.mu.Lock()
	if p.allowed == nil {
		p.allowed = map[netip.AddrPort]bool{}
	}
	p.allowed[netip.AddrPortFrom(a.Unmap(), port)] = true
	p.mu.Unlock()
}

// AllowPrefix permits a CIDR range.
func (p *Policy) AllowPrefix(n netip.Prefix) {
	p.mu.Lock()
	p.nets = append(p.nets, n)
	p.mu.Unlock()
}

// IsMetadata reports whether a is a cloud metadata address.
func IsMetadata(a netip.Addr) bool {
	a = a.Unmap()
	if nat64.Contains(a) { // NAT64: judge the embedded IPv4 address
		b := a.As16()
		a = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	for _, m := range metadataAddrs {
		if a == m {
			return true
		}
	}
	for _, n := range metadataNets {
		if n.Contains(a) {
			return true
		}
	}
	return false
}

// IsPublic reports whether a is a public unicast address.
func IsPublic(a netip.Addr) bool {
	a = a.Unmap()
	if nat64.Contains(a) { // NAT64: judge the embedded IPv4 address
		b := a.As16()
		a = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsUnspecified() ||
		a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() ||
		a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, n := range nonPublic {
		if n.Contains(a) {
			return false
		}
	}
	return true
}

// Check returns nil when a connection to a, on any port, is permitted.
func (p *Policy) Check(a netip.Addr) error { return p.CheckPort(a, 0) }

// CheckPort returns nil when a connection to a on the port is permitted.
func (p *Policy) CheckPort(a netip.Addr, port uint16) error {
	a = a.Unmap()
	if IsMetadata(a) {
		if p.AllowMetadata {
			return nil
		}
		return fmt.Errorf("%w: %s is a cloud metadata address", ErrBlocked, a)
	}
	if IsPublic(a) || p.AllowPrivate {
		return nil
	}
	p.mu.RLock()
	ok := port != 0 && p.allowed[netip.AddrPortFrom(a, port)]
	if !ok {
		for _, n := range p.nets {
			if n.Contains(a) {
				ok = true
				break
			}
		}
	}
	p.mu.RUnlock()
	if ok {
		return nil
	}
	return fmt.Errorf("%w: %s is not a public address", ErrBlocked, a)
}

// CheckHost applies the name-based rules that do not need resolution.
func (p *Policy) CheckHost(host string) error {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if metadataHosts[h] && !p.AllowMetadata {
		return fmt.Errorf("%w: %s is a cloud metadata host", ErrBlocked, host)
	}
	return nil
}

// Dialer resolves through a cache and connects only to permitted addresses.
type Dialer struct {
	Policy   *Policy
	Timeout  time.Duration
	Resolver *net.Resolver
	// LookupFunc, when set, replaces the resolver. Tests use it to play a
	// DNS server that changes its answers.
	LookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)
	TTL        time.Duration // positive cache lifetime; default 5 minutes
	NegTTL     time.Duration // negative cache lifetime; default 30 seconds

	mu    sync.Mutex
	cache map[string]*dnsEntry
}

type dnsEntry struct {
	once    sync.Once
	addrs   []netip.Addr
	err     error
	expires time.Time
}

// Lookup returns the cached address set of host, resolving it once.
func (d *Dialer) Lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a}, nil
	}
	now := time.Now()
	d.mu.Lock()
	if d.cache == nil {
		d.cache = map[string]*dnsEntry{}
	}
	e := d.cache[host]
	if e == nil || (!e.expires.IsZero() && now.After(e.expires)) {
		e = &dnsEntry{}
		d.cache[host] = e
	}
	d.mu.Unlock()
	e.once.Do(func() {
		r := d.Resolver
		if r == nil {
			r = net.DefaultResolver
		}
		// The lookup serves every caller that waits for this name, so it
		// must not end because the first caller's request was cancelled.
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if d.LookupFunc != nil {
			e.addrs, e.err = d.LookupFunc(lctx, host)
		} else {
			e.addrs, e.err = r.LookupNetIP(lctx, "ip", host)
		}
		cancel()
		ttl, neg := d.TTL, d.NegTTL
		if ttl == 0 {
			ttl = 5 * time.Minute
		}
		if neg == 0 {
			neg = 30 * time.Second
		}
		var de *net.DNSError
		if errors.As(e.err, &de) && (de.IsTimeout || de.IsTemporary) {
			neg = 2 * time.Second // a resolver hiccup, not an answer
		}
		d.mu.Lock()
		if e.err != nil {
			e.expires = time.Now().Add(neg)
		} else {
			e.expires = time.Now().Add(ttl)
		}
		d.mu.Unlock()
	})
	return e.addrs, e.err
}

// CheckProxied judges a target that a proxy will dial in PAUK's place, so
// that the guard never sees the connection. An IP address is judged as it
// is. A host name is resolved here as well, and refused when it names an
// address the policy refuses; a name that does not resolve here is left to
// the proxy, which may know names this machine does not. The proxy may
// still resolve a name otherwise (split DNS): this is a check, not a
// guarantee.
func (d *Dialer) CheckProxied(ctx context.Context, host string, port uint16) error {
	if d == nil || d.Policy == nil {
		return nil
	}
	host = strings.Trim(host, "[]")
	if a, err := netip.ParseAddr(host); err == nil {
		return d.Policy.CheckPort(a.Unmap(), port)
	}
	if err := d.Policy.CheckHost(host); err != nil {
		return err
	}
	addrs, err := d.Lookup(ctx, host)
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if err := d.Policy.CheckPort(a.Unmap(), port); err != nil {
			return fmt.Errorf("%w (%s, through the proxy)", err, host)
		}
	}
	return nil
}

// DialContext implements the http.Transport dial hook.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if err := d.Policy.CheckHost(host); err != nil {
		return nil, err
	}
	addrs, err := d.Lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	nd := &net.Dialer{
		Timeout: d.Timeout,
		// Re-check the literal address the kernel is asked to connect to.
		ControlContext: func(_ context.Context, _, addr string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(addr)
			if err != nil {
				return fmt.Errorf("%w: unparseable address %q", ErrBlocked, addr)
			}
			return d.Policy.CheckPort(ap.Addr(), ap.Port())
		},
	}
	pn, _ := strconv.ParseUint(port, 10, 16)
	var firstErr error
	for _, a := range addrs {
		if err := d.Policy.CheckPort(a, uint16(pn)); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		c, err := nd.DialContext(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
		if err == nil {
			return c, nil
		}
		if firstErr == nil || errors.Is(firstErr, ErrBlocked) {
			firstErr = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no addresses for %s", host)
	}
	return nil, firstErr
}

// AllowSeed implements the seed exception for a seed URL: when its host
// resolves only to non-public addresses, exactly those addresses are allowed
// on the seed's port. It returns the addresses it allowed.
func (d *Dialer) AllowSeed(ctx context.Context, u *url.URL) []netip.Addr {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" || u.Scheme == "wss" {
			port = "443"
		}
	}
	return d.AllowSeedHost(ctx, u.Hostname(), port)
}

// AllowSeedHost is AllowSeed for a host and port.
func (d *Dialer) AllowSeedHost(ctx context.Context, host, port string) []netip.Addr {
	pn, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return nil
	}
	addrs, err := d.Lookup(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil
	}
	for _, a := range addrs {
		if IsPublic(a) || IsMetadata(a) {
			return nil
		}
	}
	for _, a := range addrs {
		d.Policy.AllowAddr(a, uint16(pn))
		// The two standard web ports are one target: a site named by its
		// http address is the same site at its https address.
		switch pn {
		case 80:
			d.Policy.AllowAddr(a, 443)
		case 443:
			d.Policy.AllowAddr(a, 80)
		}
	}
	return addrs
}
