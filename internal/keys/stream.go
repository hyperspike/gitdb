package keys

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"io"
)

// The stream is chunked AES-256-GCM in the STREAM construction (Hoang, Reyhanitabar, Rogaway,
// Vizár 2015): chunk i is sealed with nonce prefix ‖ i (u32) ‖ last (1 byte), and associated
// data header ‖ caller aad. Reordering changes the counter, truncation loses the chunk marked
// last, and trailing data after it is rejected. A fresh DEK per stream keeps nonces unique.
//
// FIPS note: these nonces are built by GitDB, not by the FIPS module, which Go's FIPS 140-3
// mode counts as a non-approved use of GCM. It works with GOFIPS140 and fips140=on; a build
// requiring fips140=only would need a module-generated-nonce variant (M4).

// ChunkSize is the plaintext size of every chunk but the last.
const ChunkSize = 64 << 10

const tagSize = 16

// ErrCorrupt means the ciphertext doesn't authenticate.
var ErrCorrupt = errors.New("keys: envelope is corrupt, truncated or reordered")

func streamAEAD(dek []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func chunkNonce(prefix [noncePrefix]byte, i uint32, last bool) []byte {
	n := make([]byte, 12)
	copy(n, prefix[:])
	binary.BigEndian.PutUint32(n[noncePrefix:], i)
	if last {
		n[11] = 1
	}
	return n
}

func chunkAAD(h *Header, aad []byte) []byte {
	out := make([]byte, 0, len(h.raw)+len(aad))
	return append(append(out, h.raw...), aad...)
}

type streamWriter struct {
	dst    io.Writer
	aead   cipher.AEAD
	prefix [noncePrefix]byte
	aad    []byte
	buf    []byte
	i      uint32
	closed bool
}

func newStreamWriter(dst io.Writer, dek []byte, h *Header, aad []byte) (*streamWriter, error) {
	a, err := streamAEAD(dek)
	if err != nil {
		return nil, err
	}
	return &streamWriter{dst: dst, aead: a, prefix: h.prefix, aad: chunkAAD(h, aad), buf: make([]byte, 0, ChunkSize)}, nil
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("keys: write after close")
	}
	n := 0
	for len(p) > 0 {
		// A full buffer is flushed only once more data arrives, so that Close can mark the
		// final chunk even when the plaintext is a multiple of ChunkSize.
		if len(w.buf) == ChunkSize {
			if err := w.seal(false); err != nil {
				return n, err
			}
		}
		c := copy(w.buf[len(w.buf):ChunkSize], p)
		w.buf = w.buf[:len(w.buf)+c]
		p, n = p[c:], n+c
	}
	return n, nil
}

func (w *streamWriter) seal(last bool) error {
	if w.i == ^uint32(0) {
		return errors.New("keys: stream too long")
	}
	ct := w.aead.Seal(nil, chunkNonce(w.prefix, w.i, last), w.buf, w.aad)
	w.i++
	w.buf = w.buf[:0]
	_, err := w.dst.Write(ct)
	return err
}

// Close seals the final chunk. It does not close the underlying writer.
func (w *streamWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	return w.seal(true)
}

type streamReader struct {
	src    *bufio.Reader
	aead   cipher.AEAD
	prefix [noncePrefix]byte
	aad    []byte
	ct     []byte
	pt     []byte // decrypted, not yet returned
	i      uint32
	done   bool
	err    error
}

func newStreamReader(src io.Reader, dek []byte, h *Header, aad []byte) (*streamReader, error) {
	a, err := streamAEAD(dek)
	if err != nil {
		return nil, err
	}
	return &streamReader{
		src: bufio.NewReaderSize(src, ChunkSize+tagSize+1), aead: a, prefix: h.prefix,
		aad: chunkAAD(h, aad), ct: make([]byte, ChunkSize+tagSize),
	}, nil
}

func (r *streamReader) Read(p []byte) (int, error) {
	for len(r.pt) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.done {
			return 0, io.EOF
		}
		r.err = r.next()
	}
	n := copy(p, r.pt)
	r.pt = r.pt[n:]
	return n, nil
}

// next decrypts one chunk. A chunk is the last one when the input ends right after it.
func (r *streamReader) next() error {
	n, err := io.ReadFull(r.src, r.ct)
	switch {
	case errors.Is(err, io.EOF):
		return ErrCorrupt // the final chunk is missing: truncated
	case errors.Is(err, io.ErrUnexpectedEOF):
		// A short read is necessarily the last chunk.
	case err != nil:
		return err
	}
	last := n < len(r.ct)
	if !last {
		if _, perr := r.src.Peek(1); errors.Is(perr, io.EOF) {
			last = true
		} else if perr != nil {
			return perr
		}
	}
	pt, oerr := r.aead.Open(r.ct[:0:0], chunkNonce(r.prefix, r.i, last), r.ct[:n], r.aad)
	if oerr != nil {
		return ErrCorrupt
	}
	r.i++
	r.pt, r.done = pt, last
	return nil
}
