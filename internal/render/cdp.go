// Package render drives a Chromium browser over the Chrome DevTools Protocol
// to load pages that need JavaScript, and reports what the page requested
// and what its DOM finally contained.
//
// The protocol runs over a pair of pipes (--remote-debugging-pipe): no port
// is opened, and no WebSocket library is needed.
package render

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// event is one protocol event for a session.
type event struct {
	Method  string
	Params  json.RawMessage
	Session string
}

type wireMsg struct {
	ID        int64           `json:"id,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// conn is a CDP connection over NUL-delimited JSON pipes.
type conn struct {
	w      io.WriteCloser
	wmu    sync.Mutex
	nextID atomic.Int64

	mu       sync.Mutex
	pending  map[int64]chan wireMsg
	sessions map[string]chan event
	closed   bool
	err      error
	done     chan struct{}
	dropped  atomic.Int64
}

func newConn(r io.Reader, w io.WriteCloser) *conn {
	c := &conn{w: w, pending: map[int64]chan wireMsg{}, sessions: map[string]chan event{}, done: make(chan struct{})}
	go c.read(r)
	return c
}

func (c *conn) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	var err error
	for {
		var raw []byte
		raw, err = br.ReadBytes(0)
		if err != nil {
			break
		}
		var m wireMsg
		if json.Unmarshal(raw[:len(raw)-1], &m) != nil {
			continue
		}
		c.mu.Lock()
		if m.ID != 0 {
			ch := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		ch := c.sessions[m.SessionID]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- event{m.Method, m.Params, m.SessionID}:
			default:
				// Never block the reader: a page that floods events loses
				// some of them instead of stalling every other page.
				c.dropped.Add(1)
			}
		}
	}
	c.mu.Lock()
	c.closed, c.err = true, err
	for id, ch := range c.pending {
		delete(c.pending, id)
		close(ch)
	}
	c.mu.Unlock()
	close(c.done)
}

// subscribe returns the event channel of a session ("" is the browser).
func (c *conn) subscribe(session string) chan event {
	ch := make(chan event, 8192)
	c.mu.Lock()
	c.sessions[session] = ch
	c.mu.Unlock()
	return ch
}

// route delivers the events of another session (a frame or worker of the
// page) to an existing channel.
func (c *conn) route(session string, ch chan event) {
	c.mu.Lock()
	c.sessions[session] = ch
	c.mu.Unlock()
}

func (c *conn) unsubscribe(session string) {
	c.mu.Lock()
	delete(c.sessions, session)
	c.mu.Unlock()
}

var errClosed = errors.New("browser connection closed")

// call sends a command and waits for its result.
func (c *conn) call(ctx context.Context, session, method string, params, result any) error {
	id := c.nextID.Add(1)
	m := wireMsg{ID: id, SessionID: session, Method: method}
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		m.Params = b
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ch := make(chan wireMsg, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errClosed
	}
	c.pending[id] = ch
	c.mu.Unlock()
	c.wmu.Lock()
	_, err = c.w.Write(append(b, 0))
	c.wmu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return errClosed
		}
		if r.Error != nil {
			return fmt.Errorf("%s: %s", method, r.Error.Message)
		}
		if result != nil && len(r.Result) > 0 {
			return json.Unmarshal(r.Result, result)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// send issues a command without waiting for the result.
func (c *conn) send(session, method string, params any) {
	m := wireMsg{ID: c.nextID.Add(1), SessionID: session, Method: method}
	if params != nil {
		m.Params, _ = json.Marshal(params)
	}
	b, _ := json.Marshal(m)
	c.wmu.Lock()
	c.w.Write(append(b, 0))
	c.wmu.Unlock()
}
