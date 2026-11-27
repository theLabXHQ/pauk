package fetch

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"

	"io"
	"net"
	"net/http"
	"net/url"
	"time"
	"unicode/utf8"
)

// Listen opens a WebSocket connection to u (an http or https URL; the
// caller maps ws and wss), sends nothing but the handshake, and returns the
// text the server sends within wait, up to max bytes. Binary messages are
// kept when they are valid UTF-8. The connection is then closed.
func (c *Client) Listen(ctx context.Context, u *url.URL, headers int, wait time.Duration, max int) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	host := u.Host
	if u.Port() == "" {
		if u.Scheme == "https" {
			host = net.JoinHostPort(u.Hostname(), "443")
		} else {
			host = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	if c.cfg.Proxy != nil {
		return nil, 0, errors.New("websocket listening is not done through a proxy")
	}
	conn, err := c.cfg.Dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()
	if u.Scheme == "https" {
		tc := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: !c.cfg.TLSStrict, NextProtos: []string{"http/1.1"}})
		if err := tc.HandshakeContext(ctx); err != nil {
			return nil, 0, err
		}
		conn = tc
	}
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Origin", u.Scheme+"://"+u.Host)
	if headers != NoHeaders {
		for k, vs := range c.cfg.Headers {
			if headers == AllHeaders || !Sensitive(k) {
				req.Header[k] = vs
			}
		}
	}
	if headers == AllHeaders && c.hc.Jar != nil {
		for _, ck := range c.hc.Jar.Cookies(u) {
			req.AddCookie(ck)
		}
	}
	if err := req.Write(conn); err != nil {
		return nil, 0, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return body, resp.StatusCode, nil
	}
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(h[:]) {
		return nil, resp.StatusCode, errors.New("bad websocket handshake")
	}
	end := time.Now().Add(wait)
	conn.SetReadDeadline(end)
	var out []byte
	var msg []byte
	for len(out) < max {
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			break
		}
		op := hdr[0] & 0x0f
		n := uint64(hdr[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(br, b[:]); err != nil {
				return out, 101, nil
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(br, b[:]); err != nil {
				return out, 101, nil
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		var mask [4]byte
		if hdr[1]&0x80 != 0 {
			io.ReadFull(br, mask[:])
		}
		if n > uint64(max) {
			break
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			break
		}
		if hdr[1]&0x80 != 0 {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8: // close
			return out, 101, nil
		case 0x9, 0xA: // ping, pong: not answered; the read is short
			continue
		}
		msg = append(msg, payload...)
		if hdr[0]&0x80 != 0 { // final fragment
			if utf8.Valid(msg) {
				out = append(out, msg...)
				out = append(out, '\n')
			}
			msg = msg[:0]
		}
	}
	// A polite close frame (masked, as a client must send).
	conn.SetWriteDeadline(time.Now().Add(time.Second))
	var m [4]byte
	rand.Read(m[:])
	conn.Write([]byte{0x88, 0x80, m[0], m[1], m[2], m[3]})
	return out, 101, nil
}

// StreamWait is how long a server-sent event stream is read before it is
// closed.
const StreamWait = 2 * time.Second
