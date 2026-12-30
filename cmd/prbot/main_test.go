package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// TestMakePrivate: a data directory made with rights for everyone, and a
// database in it that everyone could read, are the bot's account's alone
// once it starts, and so are the files SQLite makes.
func TestMakePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such modes")
	}
	for _, existing := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "data")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil { // whatever the umask
			t.Fatal(err)
		}
		db := filepath.Join(dir, dbFile)
		if existing {
			if err := os.WriteFile(db, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if warning, err := makePrivate(dir); err != nil || warning != "" {
			t.Fatalf("makePrivate = %q, %v", warning, err)
		}
		st, err := store.Open(db)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Set("k", "v"); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{dir, db, db + "-wal", db + "-shm"} {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm()&0o077 != 0 {
				t.Errorf("existing=%v: %s is %v", existing, filepath.Base(p), fi.Mode())
			}
		}
		st.Close()
		if _, err := makePrivate(dir); err != nil { // the next start
			t.Error(err)
		}
	}
}

// startServer serves h on a limited listener and returns its address.
func startServer(t *testing.T, hs *http.Server, max int) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := newConnLimiter(ln, max)
	hs.ConnState = l.connState
	done := make(chan error, 1)
	go func() { done <- hs.Serve(l) }()
	t.Cleanup(func() {
		hs.Close()
		select {
		case err := <-done:
			if !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("Serve = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("the server didn't stop")
		}
	})
	return ln.Addr().String()
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	return c
}

func get(c net.Conn, path string) error {
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

// TestIdleConnectionsMakeRoom: connections held open after a request don't
// keep new visitors out; ones in use are left alone, and the limit holds.
func TestIdleConnectionsMakeRoom(t *testing.T) {
	entered, release := make(chan struct{}, 9), make(chan struct{})
	hs := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			entered <- struct{}{}
			<-release
		}
	})}
	addr := startServer(t, hs, 3)
	slow := make(chan error, 3)
	hold := func() {
		c := dial(t, addr)
		go func() { slow <- get(c, "/slow") }()
	}
	hold()
	<-entered
	for i := range 8 { // more than fit, none closed by the client
		if err := get(dial(t, addr), "/"); err != nil {
			t.Fatalf("visitor %d: %v", i+1, err)
		}
	}
	hold()
	<-entered
	hold()
	<-entered
	// All three are in use now: a fourth waits until one is done.
	last := dial(t, addr)
	served := make(chan error, 1)
	go func() { served <- get(last, "/") }()
	select {
	case err := <-served:
		t.Fatalf("served over the limit: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-served; err != nil {
		t.Errorf("once there was room: %v", err)
	}
	for range 3 {
		if err := <-slow; err != nil {
			t.Errorf("a request under way was cut off: %v", err)
		}
	}
}

type closer func() error

func (c closer) Close() error { return c() }

// TestShutDownWithSlowClient: a client that never finishes its request is
// cut off, and the clean stop is still recorded.
func TestShutDownWithSlowClient(t *testing.T) {
	entered, left := make(chan struct{}), make(chan struct{})
	hs := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		_, _ = io.ReadAll(r.Body)
		close(left)
	})}
	addr := startServer(t, hs, 5)
	fmt.Fprint(dial(t, addr), "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nabc")
	<-entered
	closed := false
	err := shutDown(hs, closer(func() error { closed = true; return nil }), 50*time.Millisecond, slog.New(slog.DiscardHandler))
	if err != nil || !closed {
		t.Errorf("shutDown = %v, web server closed: %v", err, closed)
	}
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Error("the slow request is still being read")
	}
}

// TestLongAnswerOutlivesReadTimeout: ReadTimeout is for reading a request; it
// doesn't end the work on one that has arrived, such as testing a model.
func TestLongAnswerOutlivesReadTimeout(t *testing.T) {
	hs := &http.Server{ReadTimeout: 50 * time.Millisecond, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			w.WriteHeader(http.StatusTeapot)
		case <-time.After(300 * time.Millisecond):
		}
	})}
	addr := startServer(t, hs, 5)
	c := dial(t, addr)
	fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\n\r\nabc")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("a long answer: %v, %v", resp, err)
	}
}

// TestSilentConnectionsMakeRoom: connections that never send a request, or
// only part of one, don't keep visitors out; a request under way isn't cut off.
func TestSilentConnectionsMakeRoom(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	hs := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(entered)
			<-release
		}
	})}
	addr := startServer(t, hs, 3)
	slow := make(chan error, 1)
	c := dial(t, addr)
	go func() { slow <- get(c, "/slow") }()
	<-entered
	dial(t, addr)
	fmt.Fprint(dial(t, addr), "GET / HTTP/1.1\r\nHost:")
	for i := range 2 {
		if err := get(dial(t, addr), "/"); err != nil {
			t.Errorf("visitor %d: %v", i+1, err)
		}
	}
	close(release)
	if err := <-slow; err != nil {
		t.Errorf("the request under way was cut off: %v", err)
	}
}
