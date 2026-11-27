package netguard

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestPolicy(t *testing.T) {
	p := &Policy{}
	blocked := []string{
		"127.0.0.1", "10.0.0.5", "172.16.3.4", "192.168.1.1", "169.254.169.254",
		"169.254.1.1", "100.64.0.1", "0.0.0.0", "::1", "fe80::1", "fc00::1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "64:ff9b::7f00:1", "fd00:ec2::254",
		"100.100.100.200", "224.0.0.1",
	}
	for _, s := range blocked {
		if err := p.Check(netip.MustParseAddr(s)); !errors.Is(err, ErrBlocked) {
			t.Errorf("%s: want blocked, got %v", s, err)
		}
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111", "::ffff:8.8.8.8"} {
		if err := p.Check(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s: want allowed, got %v", s, err)
		}
	}
}

func TestSeedExceptionIsExact(t *testing.T) {
	p := &Policy{}
	p.AllowAddr(netip.MustParseAddr("10.0.0.5"), 8443)
	if err := p.CheckPort(netip.MustParseAddr("10.0.0.5"), 8443); err != nil {
		t.Errorf("seed address blocked: %v", err)
	}
	if err := p.CheckPort(netip.MustParseAddr("10.0.0.5"), 6379); err == nil {
		t.Error("another port of the seed address allowed")
	}
	if err := p.CheckPort(netip.MustParseAddr("10.0.0.6"), 8443); err == nil {
		t.Error("neighbour of seed address allowed")
	}
	// Metadata stays blocked even with AllowPrivate.
	q := &Policy{AllowPrivate: true}
	if err := q.Check(netip.MustParseAddr("169.254.169.254")); err == nil {
		t.Error("metadata allowed by AllowPrivate")
	}
	if err := q.Check(netip.MustParseAddr("192.168.0.1")); err != nil {
		t.Errorf("AllowPrivate ineffective: %v", err)
	}
	if err := p.CheckHost("metadata.google.internal."); err == nil {
		t.Error("metadata host allowed")
	}
}

func TestDialerBlocksLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	d := &Dialer{Policy: &Policy{}, Timeout: 2 * time.Second}
	ctx := context.Background()
	if _, err := d.DialContext(ctx, "tcp", ln.Addr().String()); !errors.Is(err, ErrBlocked) {
		t.Fatalf("loopback dial: want ErrBlocked, got %v", err)
	}
	// Odd spellings of loopback resolve to the same address and are blocked too.
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if _, err := d.DialContext(ctx, "tcp", net.JoinHostPort("localhost", port)); err == nil {
		t.Fatal("localhost dial allowed")
	}
	// The seed exception allows exactly this address.
	if got := d.AllowSeedHost(ctx, "127.0.0.1", "1"); len(got) != 1 {
		t.Fatalf("AllowSeedHost = %v", got)
	}
	if _, err := d.DialContext(ctx, "tcp", ln.Addr().String()); !errors.Is(err, ErrBlocked) {
		t.Fatalf("another port of the seed address: want ErrBlocked, got %v", err)
	}
	if got := d.AllowSeedHost(ctx, "127.0.0.1", port); len(got) != 1 {
		t.Fatalf("AllowSeedHost = %v", got)
	}
	c, err := d.DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("seed dial: %v", err)
	}
	c.Close()
}
