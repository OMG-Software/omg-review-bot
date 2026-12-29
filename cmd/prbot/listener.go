package main

import (
	"net"
	"net/http"
	"sync"
)

// connLimiter is a listener with at most max connections open. When they're
// all in use, idle ones (kept open for a next request) are closed to make
// room, so a client that only holds connections open can't keep others out.
type connLimiter struct {
	net.Listener
	slots chan struct{} // one per open connection
	done  chan struct{} // closed with the listener
	once  sync.Once

	mu      sync.Mutex
	waiting bool // Accept is waiting for a slot
	idle    map[net.Conn]struct{}
}

func newConnLimiter(l net.Listener, max int) *connLimiter {
	return &connLimiter{Listener: l, slots: make(chan struct{}, max), done: make(chan struct{}), idle: map[net.Conn]struct{}{}}
}

func (l *connLimiter) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	default:
		l.makeRoom()
		select {
		case l.slots <- struct{}{}:
		case <-l.done:
			return nil, net.ErrClosed
		}
		l.mu.Lock()
		l.waiting = false
		l.mu.Unlock()
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitedConn{Conn: c, free: func() { <-l.slots }}, nil
}

// makeRoom closes an idle connection, or has the next one to go idle closed.
func (l *connLimiter) makeRoom() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waiting = true
	for c := range l.idle {
		delete(l.idle, c)
		l.waiting = false
		_ = c.Close()
		return
	}
}

// connState is the server's ConnState hook: it keeps track of which
// connections are idle.
func (l *connLimiter) connState(c net.Conn, state http.ConnState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if state != http.StateIdle {
		delete(l.idle, c)
		return
	}
	if l.waiting {
		l.waiting = false
		_ = c.Close()
		return
	}
	l.idle[c] = struct{}{}
}

func (l *connLimiter) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitedConn struct {
	net.Conn
	once sync.Once
	free func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.free)
	return err
}
