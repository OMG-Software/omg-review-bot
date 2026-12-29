package main

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// connLimiter is a listener with at most max connections open. When they're
// all in use, one is closed to make room: an idle one (kept open for a next
// request), or else the one that has gone longest without a whole request
// since it was opened. So a client that only holds connections open can't keep
// others out.
type connLimiter struct {
	net.Listener
	slots chan struct{} // one per open connection
	done  chan struct{} // closed with the listener
	once  sync.Once

	mu      sync.Mutex
	waiting bool // Accept is waiting for a slot
	idle    map[net.Conn]struct{}
	silent  map[net.Conn]time.Time // when each that hasn't sent a request yet was opened
}

const (
	// silentGrace is how long a new connection has to send its request before
	// it may be closed to make room.
	silentGrace = time.Second
	// roomEvery is how often room is looked for again while there's none.
	roomEvery = 100 * time.Millisecond
)

func newConnLimiter(l net.Listener, max int) *connLimiter {
	return &connLimiter{Listener: l, slots: make(chan struct{}, max), done: make(chan struct{}), idle: map[net.Conn]struct{}{}, silent: map[net.Conn]time.Time{}}
}

func (l *connLimiter) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	default:
		for full := true; full; {
			l.makeRoom()
			select {
			case l.slots <- struct{}{}:
				full = false
			case <-l.done:
				return nil, net.ErrClosed
			case <-time.After(roomEvery):
			}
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

// makeRoom closes an idle connection, or else the oldest that has sent no
// request, or has the next one to go idle closed.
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
	var oldest net.Conn
	for c, at := range l.silent {
		if oldest == nil || at.Before(l.silent[oldest]) {
			oldest = c
		}
	}
	if oldest != nil && time.Since(l.silent[oldest]) >= silentGrace {
		delete(l.silent, oldest)
		l.waiting = false
		_ = oldest.Close()
	}
}

// connState is the server's ConnState hook: it keeps track of which
// connections are idle, and which have sent no request yet (the server has a
// connection as new until the first one's header is read).
func (l *connLimiter) connState(c net.Conn, state http.ConnState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if state == http.StateNew {
		l.silent[c] = time.Now()
		return
	}
	delete(l.silent, c)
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
