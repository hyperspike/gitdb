package router

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// packEnd passes a packfile through from src and returns io.EOF at its end, which it finds by
// parsing the pack as it goes (M3.T1). Over SSH a client may keep its side of the channel open
// after the pack, waiting for the report: git closes it, but libgit2 doesn't, so reading to
// EOF would wait for ever. receive-pack finds the end the same way, through index-pack.
//
// Bytes are handed on only after the parser has seen them, and src is read again only when
// the parser needs more, so nothing past the pack's trailer is read or passed on. A src that
// ends early ends the stream early, as before; Prepare's index-pack rejects the short pack.
// hashLen is the object format's hash size (20 for SHA-1, 32 for SHA-256).
func packEnd(ctx context.Context, src io.Reader, hashLen int) io.Reader {
	p := &packEndReader{ctx: ctx, src: src, chunk: make([]byte, 64<<10), feed: make(chan []byte),
		want: make(chan struct{}), done: make(chan struct{})}
	go p.parse(hashLen)
	return p
}

type packEndReader struct {
	ctx   context.Context
	src   io.Reader
	chunk []byte
	buf   []byte // read from src and seen by the parser, not yet handed on
	out   int64  // bytes handed on before buf
	// The parser asks for input on want and gets it on feed (closed at src's end); done is
	// closed when it stops, with end (the pack's length) or perr set.
	feed chan []byte
	want chan struct{}
	done chan struct{}
	end  int64
	perr error

	wanting     bool // the parser is waiting on feed
	finished    bool // the pack's end has been found
	passthrough bool // the parser gave up: hand src on as it comes
	srcErr      error
}

func (p *packEndReader) Read(b []byte) (int, error) {
	for len(p.buf) == 0 {
		switch {
		case p.finished:
			return 0, io.EOF
		case p.srcErr != nil:
			return 0, p.srcErr
		case p.passthrough:
			return p.src.Read(b)
		}
		if !p.wanting {
			if err := p.wait(); err != nil {
				return 0, err
			}
			continue
		}
		n, err := p.src.Read(p.chunk)
		if n > 0 {
			p.wanting = false
			select {
			case p.feed <- p.chunk[:n]:
			case <-p.ctx.Done():
				return 0, p.ctx.Err()
			}
			p.buf = p.chunk[:n]
			// Wait until the parser has used all of it, or found the end in it.
			if err := p.wait(); err != nil {
				return 0, err
			}
		}
		if err != nil {
			p.srcErr = err
			if p.wanting {
				close(p.feed) // the parser sees io.ErrUnexpectedEOF
				p.wanting = false
			}
		}
	}
	n := copy(b, p.buf)
	p.buf = p.buf[n:]
	p.out += int64(n)
	return n, nil
}

// wait waits for the parser to ask for input or to stop.
func (p *packEndReader) wait() error {
	select {
	case <-p.want:
		p.wanting = true
	case <-p.done:
		if p.perr == nil {
			p.finished = true
			p.buf = p.buf[:min(int64(len(p.buf)), max(0, p.end-p.out))]
		} else {
			// Not a pack the parser understands: pass the rest through and let
			// index-pack say what is wrong with it.
			p.passthrough = true
		}
	case <-p.ctx.Done():
		return p.ctx.Err()
	}
	return nil
}

// feedReader is the parser's side: it asks for a chunk when it has used the last one.
type feedReader struct {
	p   *packEndReader
	cur []byte
	got int64
}

var errPackStopped = errors.New("pack: stopped")

func (f *feedReader) Read(b []byte) (int, error) {
	for len(f.cur) == 0 {
		select {
		case f.p.want <- struct{}{}:
		case <-f.p.ctx.Done():
			return 0, errPackStopped
		}
		select {
		case c, ok := <-f.p.feed:
			if !ok {
				return 0, io.ErrUnexpectedEOF
			}
			f.cur = c
			f.got += int64(len(c))
		case <-f.p.ctx.Done():
			return 0, errPackStopped
		}
	}
	n := copy(b, f.cur)
	f.cur = f.cur[n:]
	return n, nil
}

func (p *packEndReader) parse(hashLen int) {
	f := &feedReader{p: p}
	br := bufio.NewReaderSize(f, 64<<10)
	err := skipPack(br, hashLen)
	if err == nil {
		p.end = f.got - int64(len(f.cur)) - int64(br.Buffered())
	}
	p.perr = err
	close(p.done)
}

// skipPack reads one pack from r: the header, each object (its header, a delta's base, and
// its zlib stream to the end), and the trailing checksum, which it doesn't verify: the nodes
// do. r is a bufio.Reader so the zlib reader reads no further than each stream's end.
func skipPack(r *bufio.Reader, hashLen int) error {
	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	if !bytes.Equal(hdr[:4], []byte("PACK")) {
		return errors.New("pack: no PACK signature")
	}
	if v := binary.BigEndian.Uint32(hdr[4:8]); v != 2 && v != 3 {
		return fmt.Errorf("pack: version %d", v)
	}
	n := binary.BigEndian.Uint32(hdr[8:12])
	var zr io.ReadCloser
	scratch := make([]byte, 32<<10)
	for i := range n {
		c, err := r.ReadByte()
		if err != nil {
			return err
		}
		typ := (c >> 4) & 7
		size, shift := uint64(c&0x0f), uint(4)
		for c&0x80 != 0 {
			if c, err = r.ReadByte(); err != nil {
				return err
			}
			if shift > 60 {
				return fmt.Errorf("pack: object %d: size too large", i)
			}
			size |= uint64(c&0x7f) << shift
			shift += 7
		}
		switch typ {
		case 1, 2, 3, 4: // commit, tree, blob, tag
		case 6: // ofs-delta: a varint offset
			for {
				if c, err = r.ReadByte(); err != nil {
					return err
				}
				if c&0x80 == 0 {
					break
				}
			}
		case 7: // ref-delta: the base's id
			if _, err := r.Discard(hashLen); err != nil {
				return err
			}
		default:
			return fmt.Errorf("pack: object %d has type %d", i, typ)
		}
		if zr == nil {
			if zr, err = zlib.NewReader(r); err != nil {
				return err
			}
		} else if err := zr.(zlib.Resetter).Reset(r, nil); err != nil {
			return err
		}
		// An object inflates to the size its header gives (a delta to the delta's size), and
		// never further: no decompression bomb. Reading to EOF reads the Adler-32 too.
		n, err := io.CopyBuffer(io.Discard, io.LimitReader(zr, int64(min(size, 1<<62))+1), scratch)
		if err != nil {
			return fmt.Errorf("pack: object %d: %w", i, err)
		}
		if uint64(n) != size { // #nosec G115 -- n is non-negative
			return fmt.Errorf("pack: object %d inflates to %d bytes, not %d", i, n, size)
		}
	}
	_, err := r.Discard(hashLen)
	return err
}

// hashLen is the object format's hash size in bytes.
func hashLen(objectFormat string) int {
	if objectFormat == "sha256" {
		return 32
	}
	return 20
}
