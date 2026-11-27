package netguard

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

// Security matrix: the rows that concern name resolution are tested here;
// the rest are in internal/engine.

func listen(t *testing.T, addr string) (net.Listener, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", addr, err)
	}
	var n atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln, &n
}

// S5: a name that resolves to an allowed address first and to a private one
// later (DNS rebinding). The second connection is refused. Here 127.0.0.1
// stands in for the public address (it is allowed by prefix) and 127.0.0.2
// for the private one.
func TestS05_RebindingIsRefused(t *testing.T) {
	pub, pubHits := listen(t, "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(pub.Addr().String())
	priv, privHits := listen(t, "127.0.0.2:"+port)
	_ = priv
	pol := &Policy{}
	pol.AllowPrefix(netip.MustParsePrefix("127.0.0.1/32"))
	var calls atomic.Int64
	d := &Dialer{Policy: pol, Timeout: 2 * time.Second, TTL: 20 * time.Millisecond,
		LookupFunc: func(ctx context.Context, host string) ([]netip.Addr, error) {
			if calls.Add(1) == 1 {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.2")}, nil
		}}
	ctx := context.Background()
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort("rebind.test", port))
	if err != nil {
		t.Fatalf("first connection: %v", err)
	}
	c.Close()
	time.Sleep(40 * time.Millisecond) // the cached answer expires
	if _, err := d.DialContext(ctx, "tcp", net.JoinHostPort("rebind.test", port)); !errors.Is(err, ErrBlocked) {
		t.Fatalf("second connection: want ErrBlocked, got %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if pubHits.Load() != 1 || privHits.Load() != 0 {
		t.Errorf("connections: allowed address %d, private address %d; want 1 and 0", pubHits.Load(), privHits.Load())
	}
}

// S6: a name with one allowed and one private address record. The private
// address is never dialled, whatever the order of the records.
func TestS06_PrivateRecordIsNeverDialled(t *testing.T) {
	pub, pubHits := listen(t, "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(pub.Addr().String())
	_, privHits := listen(t, "127.0.0.2:"+port)
	pol := &Policy{}
	pol.AllowPrefix(netip.MustParsePrefix("127.0.0.1/32"))
	d := &Dialer{Policy: pol, Timeout: 2 * time.Second,
		LookupFunc: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("127.0.0.1")}, nil
		}}
	for i := 0; i < 5; i++ {
		c, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort("mixed.test", port))
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		c.Close()
	}
	time.Sleep(20 * time.Millisecond)
	if privHits.Load() != 0 || pubHits.Load() != 5 {
		t.Errorf("connections: allowed address %d, private address %d; want 5 and 0", pubHits.Load(), privHits.Load())
	}
}

func TestMetadataClassAddresses(t *testing.T) {
	for _, s := range []string{"169.254.169.254", "169.254.170.23", "168.63.129.16", "192.0.0.192", "fd00:ec2::23", "64:ff9b::a9fe:a9fe", "::ffff:169.254.169.254"} {
		a := netip.MustParseAddr(s)
		if !IsMetadata(a) {
			t.Errorf("%s is not judged a metadata address", s)
		}
		if err := (&Policy{AllowPrivate: true}).Check(a); err == nil {
			t.Errorf("%s allowed with --allow-private", s)
		}
	}
	if IsMetadata(netip.MustParseAddr("93.184.216.34")) {
		t.Error("a public address judged metadata")
	}
}
