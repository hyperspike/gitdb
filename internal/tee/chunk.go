package tee

import (
	"sync"
	"sync/atomic"

	"github.com/hyperspike/gitdb/internal/transport"
)

// Pool hands out fixed-size chunk buffers and charges each one to a Budget.
type Pool struct {
	size   int
	budget *Budget
	bufs   sync.Pool
	out    atomic.Int64 // chunks handed out and not yet returned
}

// NewPool returns a pool of size-byte chunks charged to budget.
func NewPool(size int, budget *Budget) *Pool {
	p := &Pool{size: size, budget: budget}
	p.bufs.New = func() any { b := make([]byte, size); return &b }
	return p
}

// Outstanding returns the number of chunks not yet returned to the pool.
func (p *Pool) Outstanding() int64 { return p.out.Load() }

// get returns a chunk with one reference, whose budget the caller has already acquired.
func (p *Pool) get() *Chunk {
	p.out.Add(1)
	c := &Chunk{pool: p, buf: p.bufs.Get().(*[]byte)}
	c.b = (*c.buf)[:p.size]
	c.refs.Store(1)
	return c
}

// Chunk is a pooled buffer shared by every replica of a push. Each holder takes a reference;
// when the last one is released the buffer goes back to the pool and its bytes back to the
// budget.
type Chunk struct {
	pool *Pool
	buf  *[]byte
	b    []byte
	refs atomic.Int32
}

var _ transport.Chunk = (*Chunk)(nil)

// Bytes returns the chunk's data.
func (c *Chunk) Bytes() []byte { return c.b }

// Retain takes a reference.
func (c *Chunk) Retain() {
	if c.refs.Add(1) <= 1 {
		panic("tee: retain of a released chunk")
	}
}

// Release drops a reference, returning the chunk when it was the last.
func (c *Chunk) Release() {
	switch n := c.refs.Add(-1); {
	case n == 0:
		p := c.pool
		p.bufs.Put(c.buf)
		c.buf, c.b = nil, nil
		p.out.Add(-1)
		p.budget.Release(int64(p.size))
	case n < 0:
		panic("tee: chunk released too many times")
	}
}
