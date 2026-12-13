package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRoundTripAndErrors(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "t.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{Path: sock, AllowedUIDs: []uint32{uint32(os.Getuid())}, Handler: func(ctx context.Context, req Request) (any, error) {
		switch req.Type {
		case "echo":
			var p map[string]string
			_ = json.Unmarshal(req.Params, &p)
			return p, nil
		case "slow":
			time.Sleep(200 * time.Millisecond)
			return "late", nil
		default:
			return nil, errors.New("nope")
		}
	}}
	go srv.ListenAndServe(ctx)
	time.Sleep(50 * time.Millisecond)

	c := &Client{Path: sock, Timeout: 2 * time.Second}
	var out map[string]string
	if err := c.Call(ctx, "echo", map[string]string{"a": "b"}, &out); err != nil || out["a"] != "b" {
		t.Fatalf("echo: %v %v", err, out)
	}
	err := c.Call(ctx, "missing", nil, nil)
	var re *RemoteError
	if !errors.As(err, &re) || re.Msg != "nope" {
		t.Fatalf("expected remote error, got %v", err)
	}
	// concurrent calls multiplex on one connection
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			var s string
			done <- c.Call(ctx, "slow", nil, &s)
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestFrameCap(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "t.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{Path: sock, Handler: func(ctx context.Context, req Request) (any, error) { return "ok", nil }}
	go srv.ListenAndServe(ctx)
	time.Sleep(50 * time.Millisecond)
	c := &Client{Path: sock, Timeout: time.Second}
	big := strings.Repeat("x", MaxFrame)
	if err := c.Call(ctx, "x", map[string]string{"p": big}, nil); err == nil {
		t.Fatal("oversized frame should fail")
	}
}

// A message too large to send fails by itself. The connection carries other
// calls, and before this each of them died with it: a request over the limit
// closed the client's connection, and an answer over the limit closed the
// server's.
func TestAMessageTooLargeFailsAlone(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "t.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	srv := &Server{Path: sock, Handler: func(ctx context.Context, req Request) (any, error) {
		switch req.Type {
		case "slow":
			<-release
			return "slow done", nil
		case "big":
			return strings.Repeat("y", MaxFrame*4), nil
		case "huge":
			return strings.Repeat("z", MaxResponse), nil
		}
		return "ok", nil
	}}
	go srv.ListenAndServe(ctx)
	time.Sleep(50 * time.Millisecond)
	c := &Client{Path: sock, Timeout: 3 * time.Second}
	defer c.Close()
	slow := make(chan string, 1)
	go func() {
		var out string
		if err := c.Call(ctx, "slow", nil, &out); err != nil {
			out = "no answer: " + err.Error()
		}
		slow <- out
	}()
	time.Sleep(50 * time.Millisecond)

	// An answer may be larger than a request may.
	var big string
	if err := c.Call(ctx, "big", nil, &big); err != nil || len(big) != MaxFrame*4 {
		t.Fatalf("an answer of %d bytes: got %d, %v", MaxFrame*4, len(big), err)
	}
	// One past the limit is an error for the caller who asked.
	if err := c.Call(ctx, "huge", nil, nil); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("an answer over the limit: %v", err)
	}
	// And so is a request past its own.
	if err := c.Call(ctx, "x", map[string]string{"p": strings.Repeat("x", MaxFrame)}, nil); err == nil {
		t.Fatal("a request over the limit was sent")
	}
	// The call that was waiting all along is still waiting, and answered.
	select {
	case got := <-slow:
		t.Fatalf("the waiting call ended early: %s", got)
	default:
	}
	close(release)
	select {
	case got := <-slow:
		if got != "slow done" {
			t.Fatalf("the waiting call: %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the waiting call was never answered")
	}
}

func TestPeerUIDRejected(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "t.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{Path: sock, AllowedUIDs: []uint32{uint32(os.Getuid()) + 12345}, Handler: func(ctx context.Context, req Request) (any, error) { return "ok", nil }}
	go srv.ListenAndServe(ctx)
	time.Sleep(50 * time.Millisecond)
	c := &Client{Path: sock, Timeout: 500 * time.Millisecond}
	if err := c.Call(ctx, "x", nil, nil); err == nil {
		t.Fatal("call from a disallowed uid should fail")
	}
}

// One request type may be given longer than the rest, on the server and by
// the client that asks.
func TestARequestTypeWithItsOwnTimeLimit(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "t.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{Path: sock, Timeout: 100 * time.Millisecond,
		TimeoutFor: func(typ string) time.Duration {
			if typ == "long" {
				return 2 * time.Second
			}
			return 0
		},
		Handler: func(ctx context.Context, req Request) (any, error) {
			select {
			case <-time.After(400 * time.Millisecond):
				return "done", nil
			case <-ctx.Done():
				return nil, errors.New("cut short")
			}
		}}
	go srv.ListenAndServe(ctx)
	time.Sleep(50 * time.Millisecond)
	c := &Client{Path: sock, Timeout: 200 * time.Millisecond}
	defer c.Close()
	var out string
	if err := c.CallWithin(ctx, 2*time.Second, "long", nil, &out); err != nil || out != "done" {
		t.Fatalf("the long request, given its time by both sides: %v %q", err, out)
	}
	var re *RemoteError
	if err := c.CallWithin(ctx, 2*time.Second, "short", nil, &out); !errors.As(err, &re) || re.Msg != "cut short" {
		t.Fatalf("another type, on the server's usual limit: %v", err)
	}
	if err := c.Call(ctx, "long", nil, &out); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("the long request on the client's usual limit: %v", err)
	}
}

// An allowed peer may be the process the socket is there to contain. However
// many connections it opens, the server holds a fixed number: one more is
// closed at once, and a place comes free when a connection ends.
func TestConnectionsAreBounded(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "t.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{Path: sock, MaxConns: 4, Handler: func(ctx context.Context, req Request) (any, error) { return "ok", nil }}
	go srv.ListenAndServe(ctx)
	time.Sleep(50 * time.Millisecond)

	// closed reports whether the server has closed its end.
	closed := func(c net.Conn) bool {
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, err := c.Read(make([]byte, 1))
		return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
	}
	var held []net.Conn
	for i := 0; i < 4; i++ {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		held = append(held, c)
	}
	time.Sleep(50 * time.Millisecond)
	for i := 0; i < 20; i++ {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		if !closed(c) {
			t.Fatalf("connection %d past the limit was kept", i+1)
		}
		c.Close()
	}
	if n := srv.conns.Load(); n != 4 {
		t.Fatalf("%d connections held, want 4", n)
	}
	for i, c := range held {
		if closed(c) {
			t.Fatalf("connection %d, within the limit, was closed", i+1)
		}
	}
	// A place comes free, and the server answers through it.
	held[0].Close()
	time.Sleep(50 * time.Millisecond)
	cl := &Client{Path: sock, Timeout: time.Second}
	defer cl.Close()
	var out string
	if err := cl.Call(ctx, "x", nil, &out); err != nil || out != "ok" {
		t.Fatalf("a call once a place is free: %v %q", err, out)
	}
}

// A connection that says nothing, or begins a frame and never ends it, is
// closed. A Client is not caught by that: it leaves an idle connection
// before the server does.
func TestAnIdleConnectionIsClosed(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "t.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{Path: sock, Timeout: 100 * time.Millisecond, IdleTimeout: 400 * time.Millisecond, Handler: func(ctx context.Context, req Request) (any, error) { return "ok", nil }}
	go srv.ListenAndServe(ctx)
	time.Sleep(50 * time.Millisecond)

	for name, begin := range map[string][]byte{"silent": nil, "half a frame": {0, 0, 0, 40, '{'}} {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write(begin); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_ = c.SetReadDeadline(start.Add(3 * time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("%s: the connection was still open after 3 s (%v)", name, err)
		}
		if took := time.Since(start); took < 300*time.Millisecond {
			t.Fatalf("%s: closed after %v, before it had been idle", name, took)
		}
		c.Close()
	}
	waitConns := func(want int32) {
		t.Helper()
		for i := 0; i < 100 && srv.conns.Load() != want; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		if n := srv.conns.Load(); n != want {
			t.Fatalf("%d connections held, want %d", n, want)
		}
	}
	waitConns(0)

	cl := &Client{Path: sock, Timeout: time.Second, IdleAfter: 150 * time.Millisecond}
	defer cl.Close()
	call := func(when string) net.Conn {
		t.Helper()
		var out string
		if err := cl.Call(ctx, "x", nil, &out); err != nil || out != "ok" {
			t.Fatalf("a call %s: %v %q", when, err, out)
		}
		cl.mu.Lock()
		defer cl.mu.Unlock()
		return cl.conn
	}
	first := call("on a new connection")
	if call("straight after") != first {
		t.Fatal("a connection in use was replaced")
	}
	time.Sleep(250 * time.Millisecond) // past IdleAfter, short of IdleTimeout
	if call("after the connection had been idle") == first {
		t.Fatal("the client went on using a connection the server may be about to close")
	}
	waitConns(1)
}

// failingListener fails its first Accepts the way a process out of file
// descriptors does.
type failingListener struct {
	net.Listener
	left atomic.Int32
}

func (l *failingListener) Accept() (net.Conn, error) {
	if l.left.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Net: "unix", Err: errors.New("too many open files")}
	}
	return l.Listener.Accept()
}

// A failed accept does not end the server, and with it the process: it is
// waited out.
func TestAFailedAcceptIsWaitedOut(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "t.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	fl := &failingListener{Listener: ln}
	fl.left.Store(5)
	srv := &Server{Path: sock, MaxInFlight: 8, MaxConns: 8, Timeout: time.Second, IdleTimeout: time.Minute, Log: slog.Default(), Handler: func(ctx context.Context, req Request) (any, error) { return "ok", nil }}
	ended := make(chan error, 1)
	go func() { ended <- srv.serve(ctx, fl) }()

	cl := &Client{Path: sock, Timeout: 3 * time.Second}
	defer cl.Close()
	var out string
	if err := cl.Call(ctx, "x", nil, &out); err != nil || out != "ok" {
		t.Fatalf("a call after the accepts that failed: %v %q", err, out)
	}
	select {
	case err := <-ended:
		t.Fatalf("the server ended: %v", err)
	default:
	}
	cancel()
	ln.Close()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("on shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the server did not end when asked to")
	}
}

// shortTempDir is for unix sockets: their path is capped at 104 bytes on
// macOS (108 on Linux) and t.TempDir() on a Mac is longer than that.
func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "li")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}
