// Package cdpconn is a minimal Chrome DevTools Protocol connection over
// Chromium's --remote-debugging-pipe. One connection carries many flattened
// sessions (browser, tabs, cross-origin iframes); each implements cdp.Session,
// so the typed commands in cdproto work on any of them.
package cdpconn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
)

var (
	// ErrClosed reports that the browser connection is gone.
	ErrClosed = errors.New("browser connection closed")
	// ErrDetached reports that the tab or frame behind a session is gone.
	ErrDetached = errors.New("page or frame was closed")
)

// Conn multiplexes sessions over one pipe.
type Conn struct {
	r  io.ReadCloser
	w  io.WriteCloser
	wm sync.Mutex // serialises writes

	mu       sync.Mutex
	nextID   int64
	pending  map[int64]pendingCall
	sessions map[target.SessionID]*Session
	closed   bool
	done     chan struct{}
}

type pendingCall struct {
	session target.SessionID
	reply   chan reply
}

type reply struct {
	result jsonv2.Value
	err    error
}

// New starts reading from r. Messages in both directions are NUL-terminated.
func New(r io.ReadCloser, w io.WriteCloser) *Conn {
	c := &Conn{
		r: r, w: w,
		pending:  map[int64]pendingCall{},
		sessions: map[target.SessionID]*Session{},
		done:     make(chan struct{}),
	}
	c.Session("")
	go c.read()
	return c
}

// Done is closed when the connection ends.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Close ends the connection and fails all pending calls.
func (c *Conn) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	for id, p := range c.pending {
		p.reply <- reply{err: ErrClosed}
		delete(c.pending, id)
	}
	for id, s := range c.sessions {
		s.stop()
		delete(c.sessions, id)
	}
	c.mu.Unlock()
	close(c.done)
	c.w.Close()
	c.r.Close()
}

// Root is the browser-level session.
func (c *Conn) Root() *Session { return c.Session("") }

// Session returns the session with the id, creating its local state on first use.
func (c *Conn) Session(id target.SessionID) *Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.sessions[id]; s != nil {
		return s
	}
	s := &Session{conn: c, id: id, wake: make(chan struct{}, 1), done: make(chan struct{}), listeners: map[int]func(string, jsonv2.Value){}}
	if c.closed {
		s.stop()
		return s
	}
	c.sessions[id] = s
	go s.dispatch()
	return s
}

func (c *Conn) read() {
	defer c.Close()
	br := bufio.NewReaderSize(c.r, 1<<20)
	for {
		raw, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var m cdproto.Message
		if err := jsonv2.Unmarshal(raw[:len(raw)-1], &m, jsonv2.AllowInvalidUTF8(true)); err != nil {
			continue
		}
		if m.ID != 0 {
			c.mu.Lock()
			p, ok := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.mu.Unlock()
			if ok {
				r := reply{result: m.Result}
				if m.Error != nil {
					r.err = m.Error
				}
				p.reply <- r
			}
			continue
		}
		c.mu.Lock()
		s := c.sessions[m.SessionID]
		c.mu.Unlock()
		if string(m.Method) == target.AttachedToTarget.Method {
			// Create the child now, so none of its events can arrive before it exists.
			var ev target.EventAttachedToTarget
			if jsonv2.Unmarshal(m.Params, &ev) == nil {
				c.Session(ev.SessionID)
			}
		}
		if s != nil {
			s.push(event{string(m.Method), m.Params})
		}
		if string(m.Method) == target.DetachedFromTarget.Method {
			var ev target.EventDetachedFromTarget
			if jsonv2.Unmarshal(m.Params, &ev) == nil {
				c.detach(ev.SessionID)
			}
		}
	}
}

// detach fails the session's pending calls, which Chromium never answers.
func (c *Conn) detach(id target.SessionID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.sessions[id]; s != nil {
		s.stop()
		delete(c.sessions, id)
	}
	for cid, p := range c.pending {
		if p.session == id {
			p.reply <- reply{err: ErrDetached}
			delete(c.pending, cid)
		}
	}
}

type event struct {
	method string
	params jsonv2.Value
}

// Session is one flattened CDP session.
type Session struct {
	conn *Conn
	id   target.SessionID

	mu        sync.Mutex
	queue     []event
	listeners map[int]func(string, jsonv2.Value)
	nextL     int
	wake      chan struct{}
	done      chan struct{}
	stopped   bool
}

var _ cdp.Session = (*Session)(nil)

// ID is the CDP session id, empty for the root session.
func (s *Session) ID() target.SessionID { return s.id }

// Child returns the session for a target attached through this connection.
func (s *Session) Child(id target.SessionID) *Session { return s.conn.Session(id) }

// Done is closed when the session's target goes away.
func (s *Session) Done() <-chan struct{} { return s.done }

// Call implements cdp.Session.
func (s *Session) Call(ctx context.Context, method string, params, result any) error {
	wait, err := s.send(ctx, method, params, result)
	if err != nil {
		return err
	}
	return wait()
}

// send writes a command; wait blocks for its reply.
func (s *Session) send(ctx context.Context, method string, params, result any) (wait func() error, err error) {
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}
	raw, err := jsonv2.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	c := s.conn
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	if s.isStopped() {
		c.mu.Unlock()
		return nil, ErrDetached
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = pendingCall{s.id, ch}
	c.mu.Unlock()

	msg, err := jsonv2.Marshal(&cdproto.Message{ID: id, SessionID: s.id, Method: cdproto.MethodType(method), Params: raw})
	if err == nil {
		c.wm.Lock()
		_, err = c.w.Write(append(msg, 0))
		c.wm.Unlock()
	}
	if err != nil {
		c.forget(id)
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	return func() error {
		select {
		case r := <-ch:
			if r.err != nil {
				return fmt.Errorf("%s: %w", method, r.err)
			}
			if result == nil || len(r.result) == 0 {
				return nil
			}
			return jsonv2.Unmarshal(r.result, result, jsonv2.AllowInvalidUTF8(true))
		case <-ctx.Done():
			c.forget(id)
			return fmt.Errorf("%s: %w", method, context.Cause(ctx))
		}
	}, nil
}

// Batch sends commands in order without waiting for replies, whose results are
// discarded. A target paused at start may answer only once it is resumed.
type Batch struct {
	*Session
	waits []func() error
}

// Call implements cdp.Session. Errors from the browser surface in Wait.
func (b *Batch) Call(ctx context.Context, method string, params, _ any) error {
	wait, err := b.send(ctx, method, params, nil)
	if err == nil {
		b.waits = append(b.waits, wait)
	}
	return err
}

// Wait blocks until every command was answered.
func (b *Batch) Wait() error {
	var errs []error
	for _, wait := range b.waits {
		errs = append(errs, wait())
	}
	return errors.Join(errs...)
}

func (c *Conn) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// Listen calls fn for every event, in order, on the session's own goroutine.
// fn may issue calls, but it delays later events of this session while it runs.
func (s *Session) Listen(fn func(method string, params jsonv2.Value)) (cancel func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextL
	s.nextL++
	s.listeners[id] = fn
	return func() {
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}
}

// Subscribe implements cdp.Session. Prefer Listen: a subscriber that stops
// reading without cancelling stalls the session's events.
func (s *Session) Subscribe(method string) (<-chan jsonv2.Value, func()) {
	ch := make(chan jsonv2.Value, 64)
	stop := make(chan struct{})
	cancel := s.Listen(func(m string, p jsonv2.Value) {
		if m != method {
			return
		}
		select {
		case ch <- p:
		case <-stop:
		case <-s.done:
		}
	})
	var once sync.Once
	return ch, func() { once.Do(func() { close(stop); cancel() }) }
}

func (s *Session) push(e event) {
	s.mu.Lock()
	s.queue = append(s.queue, e)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Session) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *Session) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped {
		s.stopped = true
		close(s.done)
	}
}

// dispatch delivers queued events. The queue is unbounded so that a handler
// waiting for a reply never blocks the reader that has to deliver it.
func (s *Session) dispatch() {
	for {
		s.mu.Lock()
		batch := s.queue
		s.queue = nil
		s.mu.Unlock()
		for _, e := range batch {
			s.mu.Lock()
			fns := make([]func(string, jsonv2.Value), 0, len(s.listeners))
			for i := range s.nextL {
				if fn := s.listeners[i]; fn != nil {
					fns = append(fns, fn)
				}
			}
			s.mu.Unlock()
			for _, fn := range fns {
				fn(e.method, e.params)
			}
		}
		if len(batch) > 0 {
			continue
		}
		select {
		case <-s.wake:
		case <-s.done:
			return
		}
	}
}
