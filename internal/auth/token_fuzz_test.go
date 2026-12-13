package auth

import (
	"strings"
	"testing"
)

// The gdb_ token parser (M4.X2): a token it accepts has its kind's prefix, the fixed length and
// a valid checksum, so a typo'd or truncated token never reaches the database lookup.
func FuzzParseToken(f *testing.F) {
	for _, k := range []TokenKind{Personal, Service, Session} {
		tok, _, err := NewToken(k)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(tok)
		f.Add(tok[:len(tok)-1])
		f.Add(tok + "x")
	}
	f.Add("gdb_")
	f.Add("")
	f.Fuzz(func(t *testing.T, s string) {
		k, err := ParseToken(s)
		if err != nil {
			return
		}
		p := prefix(k)
		if !strings.HasPrefix(s, p) || len(s) != len(p)+bodyLen+crcLen || checksum(s[:len(s)-crcLen]) != s[len(s)-crcLen:] {
			t.Fatalf("accepted %q as %s", s, k)
		}
		if LooksLikeJWT(s) {
			t.Fatalf("%q is both a token and a JWT", s)
		}
	})
}
