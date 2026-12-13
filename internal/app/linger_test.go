package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// A connection closed while megabytes are still unsent, and with input the server never read,
// still delivers every byte: a plain close would reset it (found by the M4.D1 front-door test,
// where routers that finished draining reset slow clones). wait returns once the client closes.
func TestLingerDeliversUnsentData(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := newLingerListener(raw, time.Minute)
	defer func() { _ = l.Close() }()
	const n = 16 << 20
	payload := bytes.Repeat([]byte("gitdb"), n/5)
	served := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			served <- err
			return
		}
		_, err = c.Write(payload) // returns once the kernel holds it, long before the client reads it
		_ = c.Close()
		served <- err
	}()

	c, err := net.Dial("tcp", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Input the server never reads: with a plain close, the kernel answers it with a reset.
	if _, err := c.Write([]byte("window adjust")); err != nil {
		t.Fatal(err)
	}
	// Read slowly, so most of the payload is still queued when the server closes.
	var got bytes.Buffer
	buf := make([]byte, 256<<10)
	for {
		time.Sleep(2 * time.Millisecond)
		k, err := c.Read(buf)
		got.Write(buf[:k])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read after %d bytes: %v", got.Len(), err)
		}
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("got %d bytes, want %d", got.Len(), len(payload))
	}

	waited := make(chan error, 1)
	go func() { waited <- l.wait(context.Background()) }()
	select {
	case err := <-waited:
		t.Fatalf("wait returned %v before the client closed", err)
	case <-time.After(100 * time.Millisecond):
	}
	_ = c.Close()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("wait didn't return after the client closed")
	}
}

// A client that never closes is cut when wait's context ends.
func TestLingerWaitCutsAtDeadline(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := newLingerListener(raw, time.Minute)
	defer func() { _ = l.Close() }()
	go func() {
		if c, err := l.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	c, err := net.Dial("tcp", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read = %v, want EOF (the server's FIN)", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := l.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait = %v, want the deadline", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("wait took %v", d)
	}
}
