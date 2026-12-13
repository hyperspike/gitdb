package app

import (
	"context"
	"io"
	"net"
	"sync"
	"time"
)

// lingerReadLimit bounds what a lingering connection may still send before it is cut: a client
// that read its answer sends little more than its own close (an SSH disconnect, a TLS
// close_notify, window adjustments).
const lingerReadLimit = 1 << 20

// lingerListener makes every connection it accepts close lingeringly, and lets the drain wait
// for those closes (design §10.3, requirement 1; found by the M4.D1 front-door test).
//
// When git has written its last byte, that byte may still sit in the kernel's send buffer: with
// a slow client, megabytes of a clone can be unsent when the router's servers consider the
// exchange done and close the connection. A plain close then loses them in two ways. If the
// client has sent anything the router hasn't read (an SSH window adjustment, say), the kernel
// answers with a reset and discards the unsent data. And once the drained router exits, its
// pod's network namespace goes, taking any orphaned socket and its data with it.
//
// So Close shuts down the write side (the FIN queues behind the unsent data), then reads and
// discards until the client closes its side, which it does once it has everything, and only
// then closes. wait blocks until every such close is done, so the router exits only when its
// clients have their data.
type lingerListener struct {
	net.Listener
	max time.Duration // the longest a close lingers

	mu     sync.Mutex
	open   map[*lingerConn]struct{} // accepted and not yet fully closed
	closed chan struct{}            // closed, and replaced, whenever a connection is
}

func newLingerListener(l net.Listener, limit time.Duration) *lingerListener {
	return &lingerListener{Listener: l, max: limit, open: map[*lingerConn]struct{}{}, closed: make(chan struct{})}
}

func (l *lingerListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return c, nil
	}
	lc := &lingerConn{TCPConn: tc, l: l}
	l.mu.Lock()
	l.open[lc] = struct{}{}
	l.mu.Unlock()
	return lc, nil
}

// wait returns once every connection accepted so far is fully closed. If ctx ends first, it
// cuts the connections left, waits for them, and returns ctx's error.
func (l *lingerListener) wait(ctx context.Context) error {
	var cut error
	for {
		l.mu.Lock()
		ch, left := l.closed, make([]*lingerConn, 0, len(l.open))
		for c := range l.open {
			left = append(left, c)
		}
		l.mu.Unlock()
		if len(left) == 0 {
			return cut
		}
		if cut == nil {
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				cut = ctx.Err()
			}
		}
		for _, c := range left {
			_ = c.TCPConn.Close() // the lingering read fails, which finishes the close
		}
		<-ch
	}
}

type lingerConn struct {
	*net.TCPConn
	l    *lingerListener
	once sync.Once
}

// Close returns at once; the lingering happens in the background, counted by the listener.
func (c *lingerConn) Close() error {
	c.once.Do(func() {
		if err := c.CloseWrite(); err != nil {
			c.done()
			return
		}
		go func() {
			defer c.done()
			_ = c.SetReadDeadline(time.Now().Add(c.l.max))
			_, _ = io.Copy(io.Discard, io.LimitReader(c.TCPConn, lingerReadLimit))
		}()
	})
	return nil
}

func (c *lingerConn) done() {
	_ = c.TCPConn.Close()
	c.l.mu.Lock()
	delete(c.l.open, c)
	close(c.l.closed)
	c.l.closed = make(chan struct{})
	c.l.mu.Unlock()
}
