// Package faultnet is an in-memory network that fails on command. It is for tests: with
// testing/synctest, hours of drops, silence and stalls take milliseconds.
package faultnet

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Net connects clients (Dial) to the server that listens now (Listen). The zero value is ready.
type Net struct {
	mu    sync.Mutex
	ln    *listener
	conns []*conn
	hold  bool
}

// Listen starts accepting connections, which are refused before that and after Close.
func (n *Net) Listen() net.Listener {
	l := &listener{accept: make(chan net.Conn), closed: make(chan struct{})}
	n.mu.Lock()
	n.ln = l
	n.mu.Unlock()
	return l
}

// Dial is an http.Transport's DialContext.
func (n *Net) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	n.mu.Lock()
	l := n.ln
	a, b := net.Pipe()
	c := &conn{Conn: b, client: a, lock: make(chan struct{}, 1), hold: n.hold}
	n.conns = append(n.conns, c)
	n.mu.Unlock()
	if l != nil {
		select {
		case l.accept <- c:
			return &clientConn{a, c}, nil
		case <-l.closed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
}

func (n *Net) all() []*conn {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.conns
}

// Drop closes every connection at both ends.
func (n *Net) Drop() {
	for _, c := range n.all() {
		_, _ = c.client.Close(), c.Conn.Close()
	}
}

// Silence loses everything sent from now on over the connections made so far, including their
// closing, so neither end learns of it. New connections work.
func (n *Net) Silence() {
	for _, c := range n.all() {
		c.dark.Store(true)
	}
}

// Hold keeps back what the server sends on all connections, new ones too, as a buffering proxy
// or a client that is suspended does.
func (n *Net) Hold() { n.setHold(true) }

// Release delivers what was held and stops holding.
func (n *Net) Release() { n.setHold(false) }

func (n *Net) setHold(on bool) {
	n.mu.Lock()
	n.hold = on
	n.mu.Unlock()
	for _, c := range n.all() {
		c.do(func() {
			c.hold = on
			if !on {
				c.flush()
			}
		})
	}
}

type listener struct {
	accept chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.accept:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *listener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *listener) Addr() net.Addr { return &net.TCPAddr{} }

// conn is the server's end.
type conn struct {
	net.Conn
	client net.Conn
	lock   chan struct{} // a mutex on which synctest's clock can advance
	dark   atomic.Bool
	hold   bool
	held   []byte
}

func (c *conn) do(f func()) {
	c.lock <- struct{}{}
	f()
	<-c.lock
}

func (c *conn) flush() {
	if !c.dark.Load() && len(c.held) > 0 {
		_, _ = c.Conn.Write(c.held)
	}
	c.held = nil
}

func (c *conn) Write(p []byte) (n int, err error) {
	c.do(func() {
		switch {
		case c.dark.Load():
			n = len(p)
		case c.hold:
			c.held = append(c.held, p...)
			n = len(p)
		default:
			n, err = c.Conn.Write(p)
		}
	})
	return n, err
}

func (c *conn) Close() (err error) {
	c.do(func() {
		if c.dark.Load() {
			err = c.SetDeadline(time.Unix(1, 0)) // closed here, but the client is not told
			return
		}
		c.flush()
		err = c.Conn.Close()
	})
	return err
}

type clientConn struct {
	net.Conn
	peer *conn
}

func (c *clientConn) Write(p []byte) (int, error) {
	if c.peer.dark.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}
