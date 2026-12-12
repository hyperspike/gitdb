package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"hash/crc32"
	"math/big"
	"strings"
)

// TokenKind is a token's type, carried in its prefix.
type TokenKind string

// Token kinds (design §11.2).
const (
	Personal TokenKind = "pat"
	Service  TokenKind = "svc"
	Session  TokenKind = "ses"
)

const (
	alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	bodyLen  = 43 // 256 bits in base62
	crcLen   = 6  // 32 bits in base62
)

// ErrMalformedToken is a string that can't be a GitDB token: wrong prefix, length, alphabet or
// checksum. It is rejected without a database lookup.
var ErrMalformedToken = errors.New("auth: malformed token")

func prefix(k TokenKind) string { return "gdb_" + string(k) + "_" }

func encode(n *big.Int, width int) string {
	b := make([]byte, width)
	base := big.NewInt(62)
	n = new(big.Int).Set(n)
	mod := new(big.Int)
	for i := width - 1; i >= 0; i-- {
		n.DivMod(n, base, mod)
		b[i] = alphabet[mod.Int64()]
	}
	return string(b)
}

func checksum(s string) string {
	return encode(new(big.Int).SetUint64(uint64(crc32.ChecksumIEEE([]byte(s)))), crcLen)
}

// NewToken returns a new random token of kind k and its lookup key.
func NewToken(k TokenKind) (token string, lookup []byte, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, err
	}
	s := prefix(k) + encode(new(big.Int).SetBytes(raw[:]), bodyLen)
	s += checksum(s)
	return s, Lookup(s), nil
}

// ParseToken checks a token's shape and checksum and returns its kind.
func ParseToken(s string) (TokenKind, error) {
	for _, k := range []TokenKind{Personal, Service, Session} {
		p := prefix(k)
		if !strings.HasPrefix(s, p) {
			continue
		}
		if len(s) != len(p)+bodyLen+crcLen {
			return "", ErrMalformedToken
		}
		for i := len(p); i < len(s); i++ {
			if strings.IndexByte(alphabet, s[i]) < 0 {
				return "", ErrMalformedToken
			}
		}
		if checksum(s[:len(s)-crcLen]) != s[len(s)-crcLen:] {
			return "", ErrMalformedToken
		}
		return k, nil
	}
	return "", ErrMalformedToken
}

// Lookup is the credentials.lookup value of a token: SHA-256. Tokens are 256-bit random, so a
// slow hash adds nothing (design §11.2).
func Lookup(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}
