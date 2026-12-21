package keys

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha1" // #nosec G505 -- OpenPGP v4 fingerprints are SHA-1 by definition (RFC 4880 §12.2)
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// OpenPGP signatures (M6.G1), for gpg.format=openpgp, git's default: the same ed25519 keys
// as SSHSIG, as OpenPGP v4 EdDSA keys (RFC 4880, with the Ed25519 curve of RFC 4880bis that
// GnuPG uses). A key's creation time is its SigningKey.Created, so its fingerprint is the
// same wherever it's computed. Ed25519 is deterministic, so a key's self-certification is
// the same bytes whoever makes it, given the same user ID.

const (
	pgpAlgoEdDSA  = 22
	pgpHashSHA512 = 10
)

// ed25519OID is the curve's OID, 1.3.6.1.4.1.11591.15.1.
var ed25519OID = []byte{0x2b, 0x06, 0x01, 0x04, 0x01, 0xda, 0x47, 0x0f, 0x01}

// pgpKeyBody is k's v4 public-key packet body.
func pgpKeyBody(k SigningKey) []byte {
	var b bytes.Buffer
	b.WriteByte(4)
	_ = binary.Write(&b, binary.BigEndian, uint32(k.Created.Unix())) // #nosec G115 -- times after 1970
	b.WriteByte(pgpAlgoEdDSA)
	b.WriteByte(byte(len(ed25519OID))) // #nosec G115 -- truncation to the low byte is the encoding
	b.Write(ed25519OID)
	b.Write(mpi(append([]byte{0x40}, k.Public...)))
	return b.Bytes()
}

// PGPFingerprint is k's OpenPGP v4 fingerprint, in upper-case hex.
func PGPFingerprint(k SigningKey) string {
	return strings.ToUpper(hex.EncodeToString(pgpFingerprint(k)))
}

func pgpFingerprint(k SigningKey) []byte {
	body := pgpKeyBody(k)
	h := sha1.New()                                              // #nosec G401 -- the v4 fingerprint's definition
	h.Write([]byte{0x99, byte(len(body) >> 8), byte(len(body))}) // #nosec G115 -- truncation to the low byte is the encoding
	h.Write(body)
	return h.Sum(nil)
}

// be16 is n's low 16 bits, big-endian: OpenPGP's two-octet lengths.
func be16(n int) []byte {
	return []byte{byte(n >> 8), byte(n)} // #nosec G115 -- truncation to the low byte is the encoding
}

// mpi encodes b as an OpenPGP multiprecision integer.
func mpi(b []byte) []byte {
	b = bytes.TrimLeft(b, "\x00")
	bits := len(b) * 8
	if len(b) > 0 {
		for m := byte(0x80); m > 0 && b[0]&m == 0; m >>= 1 {
			bits--
		}
	}
	return append([]byte{byte(bits >> 8), byte(bits)}, b...) // #nosec G115 -- truncation to the low byte is the encoding
}

// packet frames body as a new-format packet of tag.
func packet(tag byte, body []byte) []byte {
	out := []byte{0xc0 | tag}
	switch n := len(body); {
	case n < 192:
		out = append(out, byte(n))
	case n < 8384:
		n -= 192
		out = append(out, byte(n>>8)+192, byte(n)) // #nosec G115 -- truncation to the low byte is the encoding
	default:
		out = append(out, 0xff, byte(n>>24), byte(n>>16), byte(n>>8), byte(n)) // #nosec G115 -- truncation to the low byte is the encoding
	}
	return append(out, body...)
}

func subpacket(typ byte, data []byte) []byte {
	return append([]byte{byte(len(data) + 1), typ}, data...) // #nosec G115 -- truncation to the low byte is the encoding
}

// pgpSign builds a v4 signature packet of sigType over prefix (what precedes the
// signature's own fields in the hash), with created and extra hashed subpackets.
func pgpSign(ctx context.Context, s Signer, org int64, sigType byte, prefix func(SigningKey) []byte,
	created time.Time, extra []byte, key *SigningKey,
) ([]byte, SigningKey, error) {
	// The key is known only after signing, but the hash covers its fingerprint; so sign with
	// the key Sign picks after learning it: the current version, looked up first.
	k := SigningKey{}
	if key != nil {
		k = *key
	} else {
		var err error
		if k, err = currentKey(ctx, s, org); err != nil {
			return nil, SigningKey{}, err
		}
	}
	fp := pgpFingerprint(k)
	var hashed []byte
	ts := make([]byte, 4)
	binary.BigEndian.PutUint32(ts, uint32(created.Unix())) // #nosec G115 -- times after 1970
	hashed = append(hashed, subpacket(2, ts)...)
	hashed = append(hashed, subpacket(33, append([]byte{4}, fp...))...)
	hashed = append(hashed, extra...)
	head := append([]byte{4, sigType, pgpAlgoEdDSA, pgpHashSHA512}, be16(len(hashed))...)
	head = append(head, hashed...)
	h := sha512.New()
	h.Write(prefix(k))
	h.Write(head)
	trailer := []byte{4, 0xff, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(trailer[2:], uint32(len(head))) // #nosec G115 -- small
	h.Write(trailer)
	digest := h.Sum(nil)
	var sig []byte
	if key != nil {
		vs, ok := s.(VersionSigner)
		if !ok {
			return nil, SigningKey{}, fmt.Errorf("keys: this signer can't sign with a given key version")
		}
		var err error
		if sig, err = vs.SignVersion(ctx, k, digest); err != nil {
			return nil, SigningKey{}, err
		}
	} else {
		var signedBy SigningKey
		var err error
		if sig, signedBy, err = s.Sign(ctx, org, digest); err != nil {
			return nil, SigningKey{}, err
		}
		if signedBy.Name != k.Name || signedBy.Version != k.Version {
			// Rotated between the lookup and the signature: the hash names the wrong key.
			return nil, SigningKey{}, fmt.Errorf("%w: %s v%d rotated while signing, retry", ErrNoCommitKey, k.Name, k.Version)
		}
	}
	if !ed25519.Verify(k.Public, digest, sig) {
		return nil, SigningKey{}, fmt.Errorf("keys: openpgp signature doesn't verify with %s v%d", k.Name, k.Version)
	}
	body := append([]byte(nil), head...)
	unhashed := subpacket(16, fp[12:])
	body = append(body, be16(len(unhashed))...)
	body = append(body, unhashed...)
	body = append(body, digest[0], digest[1])
	body = append(body, mpi(sig[:32])...)
	body = append(body, mpi(sig[32:])...)
	return packet(2, body), k, nil
}

// currentKey is the key Sign would use for org now: org's newest version, or the instance
// key's.
func currentKey(ctx context.Context, s Signer, org int64) (SigningKey, error) {
	for _, o := range []int64{org, 0} {
		ks, err := s.Keys(ctx, o)
		if err != nil {
			return SigningKey{}, err
		}
		if len(ks) > 0 {
			return ks[len(ks)-1], nil
		}
		if o == 0 {
			break
		}
	}
	// No instance key yet: one signature makes it, as SSHSign's first does.
	if _, _, err := s.Sign(ctx, 0, []byte("gitdb: create the instance key")); err != nil {
		return SigningKey{}, err
	}
	ks, err := s.Keys(ctx, 0)
	if err != nil || len(ks) == 0 {
		return SigningKey{}, fmt.Errorf("%w: instance key after creating it (%v)", ErrNoCommitKey, err)
	}
	return ks[len(ks)-1], nil
}

// PGPSign signs msg as a detached binary-document OpenPGP signature with org's key (or the
// instance key's), armored as git's gpgsig expects, and names the key.
func PGPSign(ctx context.Context, s Signer, org int64, msg []byte, now time.Time) ([]byte, SigningKey, error) {
	pkt, k, err := pgpSign(ctx, s, org, 0x00, func(SigningKey) []byte { return msg }, now, nil, nil)
	if err != nil {
		return nil, SigningKey{}, err
	}
	return armor("PGP SIGNATURE", pkt), k, nil
}

// PGPPublicKey is k as an armored OpenPGP public key with user ID uid, self-certified, for
// gpg --import. Certifying needs k's private half: s must be a VersionSigner allowed to sign.
func PGPPublicKey(ctx context.Context, s Signer, k SigningKey, uid string) ([]byte, error) {
	body := pgpKeyBody(k)
	keyPkt := packet(6, body)
	uidPkt := packet(13, []byte(uid))
	prefix := func(SigningKey) []byte {
		var b bytes.Buffer
		b.Write(append([]byte{0x99}, be16(len(body))...))
		b.Write(body)
		b.WriteByte(0xb4)
		_ = binary.Write(&b, binary.BigEndian, uint32(len(uid))) // #nosec G115 -- small
		b.WriteString(uid)
		return b.Bytes()
	}
	extra := append(subpacket(27, []byte{0x03}), subpacket(21, []byte{pgpHashSHA512})...) // certify+sign; SHA-512
	sig, _, err := pgpSign(ctx, s, k.Org, 0x13, prefix, k.Created, extra, &k)
	if err != nil {
		return nil, err
	}
	return armor("PGP PUBLIC KEY BLOCK", append(append(keyPkt, uidPkt...), sig...)), nil
}

// armor is RFC 4880 §6 ASCII armor.
func armor(kind string, data []byte) []byte {
	var b bytes.Buffer
	b.WriteString("-----BEGIN " + kind + "-----\n\n")
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 64 {
		b.WriteString(enc[:64] + "\n")
		enc = enc[64:]
	}
	b.WriteString(enc + "\n")
	crc := crc24(data)
	b.WriteString("=" + base64.StdEncoding.EncodeToString([]byte{byte(crc >> 16), byte(crc >> 8), byte(crc)}) + "\n") // #nosec G115 -- truncation to the low byte is the encoding
	b.WriteString("-----END " + kind + "-----\n")
	return b.Bytes()
}

func crc24(data []byte) uint32 {
	crc := uint32(0xb704ce)
	for _, c := range data {
		crc ^= uint32(c) << 16
		for range 8 {
			crc <<= 1
			if crc&0x1000000 != 0 {
				crc ^= 0x1864cfb
			}
		}
	}
	return crc & 0xffffff
}
