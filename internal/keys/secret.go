package keys

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
)

// Small secrets, such as router_keys HMAC keys (design §11.8), are wrapped directly by the
// platform KEK into a self-describing blob, stored in a single bytea column:
//
//	magic "GDBK" ‖ len(kek_ref) u16 ‖ kek_ref ‖ kek_version u32 ‖ wrapped
//
// The associated data names the purpose and the row, so a blob copied to another row or
// another table fails to unwrap.

const secretMagic = "GDBK"

// RouterKeyAAD is the associated data for a router_keys secret.
func RouterKeyAAD(kid string) []byte { return []byte("gitdb-router-key-v1\x00" + kid) }

// WrapSecret wraps a small secret under kek.
func WrapSecret(ctx context.Context, kek KEK, secret, aad []byte) ([]byte, error) {
	wrapped, ver, err := kek.Wrap(ctx, secret, aad)
	if err != nil {
		return nil, err
	}
	ref := kek.Ref()
	if len(ref) > maxRefLen || ver < 0 || int64(ver) > int64(^uint32(0)) {
		return nil, errors.New("keys: KEK ref or version out of range")
	}
	var b bytes.Buffer
	b.WriteString(secretMagic)
	_ = binary.Write(&b, binary.BigEndian, uint16(len(ref))) // #nosec G115 -- bounded above
	b.WriteString(ref)
	_ = binary.Write(&b, binary.BigEndian, uint32(ver)) // #nosec G115 -- bounded above
	b.Write(wrapped)
	return b.Bytes(), nil
}

// UnwrapSecret reverses WrapSecret. It fails if the blob was wrapped by another KEK, or with
// different associated data.
func UnwrapSecret(ctx context.Context, kek KEK, blob, aad []byte) ([]byte, error) {
	if len(blob) < len(secretMagic)+2 || string(blob[:4]) != secretMagic {
		return nil, errors.New("keys: not a wrapped secret")
	}
	rest := blob[4:]
	n := int(binary.BigEndian.Uint16(rest))
	rest = rest[2:]
	if len(rest) < n+4 {
		return nil, errors.New("keys: wrapped secret is truncated")
	}
	ref, rest := string(rest[:n]), rest[n:]
	if ref != kek.Ref() {
		return nil, fmt.Errorf("keys: secret is wrapped by %q, not %q", ref, kek.Ref())
	}
	ver := int(binary.BigEndian.Uint32(rest))
	return kek.Unwrap(ctx, rest[4:], aad, ver)
}
