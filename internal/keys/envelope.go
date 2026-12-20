package keys

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Envelope header (design §11.8):
//
//	magic "GDBE" ‖ format version (1 byte)
//	‖ len(kek_ref) u16 ‖ kek_ref ‖ kek_version u32
//	‖ len(wrapped_dek) u16 ‖ wrapped_dek ‖ nonce prefix (7 bytes)
//
// The header is part of every chunk's associated data, so changing any field breaks
// decryption. The wrapped DEK is in the header so that disaster recovery doesn't depend on
// PostgreSQL; the backups row keeps a copy for rotation.

const (
	magic         = "GDBE"
	formatV1      = 1
	noncePrefix   = 7
	dekSize       = 32
	maxRefLen     = 1024
	maxWrappedLen = 4096
)

// Header is a parsed envelope header.
type Header struct {
	KEKRef     string
	KEKVersion int
	WrappedDEK []byte
	prefix     [noncePrefix]byte
	raw        []byte // the encoded header, bound into every chunk
}

func (h *Header) encode() ([]byte, error) {
	if len(h.KEKRef) > maxRefLen || len(h.WrappedDEK) > maxWrappedLen {
		return nil, errors.New("keys: header field too long")
	}
	if h.KEKVersion < 0 || int64(h.KEKVersion) > int64(^uint32(0)) {
		return nil, errors.New("keys: KEK version out of range")
	}
	var b bytes.Buffer
	b.WriteString(magic)
	b.WriteByte(formatV1)
	_ = binary.Write(&b, binary.BigEndian, uint16(len(h.KEKRef))) // #nosec G115 -- bounded above
	b.WriteString(h.KEKRef)
	_ = binary.Write(&b, binary.BigEndian, uint32(h.KEKVersion))      // #nosec G115 -- bounded above
	_ = binary.Write(&b, binary.BigEndian, uint16(len(h.WrappedDEK))) // #nosec G115 -- bounded above
	b.Write(h.WrappedDEK)
	b.Write(h.prefix[:])
	return b.Bytes(), nil
}

// ReadHeader reads and parses an envelope header from r.
func ReadHeader(r io.Reader) (*Header, error) {
	var raw bytes.Buffer
	tr := io.TeeReader(r, &raw)
	fixed := make([]byte, len(magic)+1+2)
	if _, err := io.ReadFull(tr, fixed); err != nil {
		return nil, fmt.Errorf("keys: read header: %w", err)
	}
	if string(fixed[:4]) != magic {
		return nil, errors.New("keys: not a GitDB envelope")
	}
	if fixed[4] != formatV1 {
		return nil, fmt.Errorf("keys: unsupported envelope format %d", fixed[4])
	}
	h := &Header{}
	ref := make([]byte, binary.BigEndian.Uint16(fixed[5:]))
	if len(ref) > maxRefLen {
		return nil, errors.New("keys: header kek_ref too long")
	}
	var ver uint32
	var wlen uint16
	if _, err := io.ReadFull(tr, ref); err != nil {
		return nil, fmt.Errorf("keys: read header: %w", err)
	}
	if err := binary.Read(tr, binary.BigEndian, &ver); err != nil {
		return nil, fmt.Errorf("keys: read header: %w", err)
	}
	if err := binary.Read(tr, binary.BigEndian, &wlen); err != nil {
		return nil, fmt.Errorf("keys: read header: %w", err)
	}
	if wlen > maxWrappedLen {
		return nil, errors.New("keys: header wrapped_dek too long")
	}
	h.WrappedDEK = make([]byte, wlen)
	if _, err := io.ReadFull(tr, h.WrappedDEK); err != nil {
		return nil, fmt.Errorf("keys: read header: %w", err)
	}
	if _, err := io.ReadFull(tr, h.prefix[:]); err != nil {
		return nil, fmt.Errorf("keys: read header: %w", err)
	}
	h.KEKRef, h.KEKVersion, h.raw = string(ref), int(ver), raw.Bytes()
	return h, nil
}

// dekAAD binds a wrapped DEK to the caller's associated data (for a backup bundle,
// org_id ‖ repo_id ‖ generation ‖ kind), so a DEK unwrapped for another repo fails.
func dekAAD(aad []byte) []byte { return append([]byte("gitdb-dek-v1\x00"), aad...) }

// Encrypt writes an envelope header to dst and returns a writer that encrypts into dst under
// a fresh DEK wrapped by kek. Close must be called to write the final chunk. The returned
// Header carries the wrapped DEK and KEK version for the backups row.
func Encrypt(ctx context.Context, dst io.Writer, kek KEK, aad []byte) (io.WriteCloser, *Header, error) {
	dek := make([]byte, dekSize)
	if _, err := rand.Read(dek); err != nil {
		return nil, nil, err
	}
	wrapped, ver, err := kek.Wrap(ctx, dek, dekAAD(aad))
	if err != nil {
		return nil, nil, fmt.Errorf("keys: wrap DEK: %w", err)
	}
	h := &Header{KEKRef: kek.Ref(), KEKVersion: ver, WrappedDEK: wrapped}
	if _, err := rand.Read(h.prefix[:]); err != nil {
		return nil, nil, err
	}
	if h.raw, err = h.encode(); err != nil {
		return nil, nil, err
	}
	if _, err := dst.Write(h.raw); err != nil {
		return nil, nil, err
	}
	w, err := newStreamWriter(dst, dek, h, aad)
	return w, h, err
}

// Decrypt reads the envelope header from src, unwraps the DEK with kek and returns a reader of
// the plaintext. The reader returns an error, never silently short data, if the ciphertext was
// tampered with, truncated, reordered or extended, or if aad differs from Encrypt's.
func Decrypt(ctx context.Context, src io.Reader, kek KEK, aad []byte) (io.Reader, *Header, error) {
	h, err := ReadHeader(src)
	if err != nil {
		return nil, nil, err
	}
	if h.KEKRef != kek.Ref() {
		return nil, nil, fmt.Errorf("keys: envelope is wrapped by %q, not %q", h.KEKRef, kek.Ref())
	}
	dek, err := kek.Unwrap(ctx, h.WrappedDEK, dekAAD(aad), h.KEKVersion)
	if err != nil {
		return nil, nil, fmt.Errorf("keys: unwrap DEK: %w", err)
	}
	r, err := newStreamReader(src, dek, h, aad)
	return r, h, err
}

// Seal makes a fresh DEK, wraps it with kek bound to aad, and returns the DEK and the encoded
// envelope header. It is Encrypt split in two: the reconciler, which holds the KEK, seals;
// the node, which holds the data, encrypts with EncryptWith and never sees the KEK.
func Seal(ctx context.Context, kek KEK, aad []byte) (dek, header []byte, h *Header, err error) {
	dek = make([]byte, dekSize)
	if _, err := rand.Read(dek); err != nil {
		return nil, nil, nil, err
	}
	wrapped, ver, err := kek.Wrap(ctx, dek, dekAAD(aad))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("keys: wrap DEK: %w", err)
	}
	h = &Header{KEKRef: kek.Ref(), KEKVersion: ver, WrappedDEK: wrapped}
	if _, err := rand.Read(h.prefix[:]); err != nil {
		return nil, nil, nil, err
	}
	if h.raw, err = h.encode(); err != nil {
		return nil, nil, nil, err
	}
	return dek, h.raw, h, nil
}

// EncryptWith writes header (from Seal) to dst and returns a writer that encrypts under dek.
// Close must be called to write the final chunk. Each header must encrypt one stream only:
// its nonce prefix is single-use.
func EncryptWith(dst io.Writer, dek, header, aad []byte) (io.WriteCloser, error) {
	if len(dek) != dekSize {
		return nil, errors.New("keys: DEK must be 32 bytes")
	}
	h, err := ReadHeader(bytes.NewReader(header))
	if err != nil {
		return nil, err
	}
	if _, err := dst.Write(h.raw); err != nil {
		return nil, err
	}
	return newStreamWriter(dst, dek, h, aad)
}

// BundleAAD is the associated data of a backup bundle (design §11.8): org ‖ repo ‖ generation
// ‖ kind, so a bundle restored into the wrong repo, or passed off as another generation or
// kind, fails to decrypt.
func BundleAAD(org, repo, generation int64, kind string) []byte {
	return fmt.Appendf(nil, "gitdb-bundle-v1\x00%d\x00%d\x00%d\x00%s", org, repo, generation, kind)
}

// Rewrap unwraps a bundle's DEK (wrapped under version for aad) and wraps it again under the
// KEK's current version, for rotation: the backups row gets the new wrapping, and the bundle's
// own header keeps the old one, which stays valid until the bundle expires (design §11.8).
func Rewrap(ctx context.Context, kek KEK, wrapped []byte, version int, aad []byte) ([]byte, int, error) {
	dek, err := kek.Unwrap(ctx, wrapped, dekAAD(aad), version)
	if err != nil {
		return nil, 0, fmt.Errorf("keys: rewrap: %w", err)
	}
	return kek.Wrap(ctx, dek, dekAAD(aad))
}

// RewrapTo unwraps a bundle's DEK with from (wrapped under version for aad) and wraps it under
// to's current version, for a repo moving between orgs (M5.M1). aad stays the bundle's own.
func RewrapTo(ctx context.Context, from, to KEK, wrapped []byte, version int, aad []byte) ([]byte, int, error) {
	dek, err := from.Unwrap(ctx, wrapped, dekAAD(aad), version)
	if err != nil {
		return nil, 0, fmt.Errorf("keys: rewrap: %w", err)
	}
	return to.Wrap(ctx, dek, dekAAD(aad))
}

// UnwrapDEK unwraps a bundle's DEK as stored in its backups row, for restore when the row's
// wrapping is newer than the bundle header's.
func UnwrapDEK(ctx context.Context, kek KEK, wrapped []byte, version int, aad []byte) ([]byte, error) {
	return kek.Unwrap(ctx, wrapped, dekAAD(aad), version)
}

// DecryptWithDEK decrypts an envelope with an already unwrapped DEK.
func DecryptWithDEK(src io.Reader, dek, aad []byte) (io.Reader, *Header, error) {
	h, err := ReadHeader(src)
	if err != nil {
		return nil, nil, err
	}
	r, err := newStreamReader(src, dek, h, aad)
	return r, h, err
}
