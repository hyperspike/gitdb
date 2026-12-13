package auth_test

import (
	"context"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/oidctest"
)

// The JWT path (M4.X2): any string, and any mutation of a real token, either verifies with
// the issuer's audience or is refused; nothing panics, and nothing but the good token passes.
func FuzzVerifyJWT(f *testing.F) {
	idp := oidctest.New(f)
	a, clock := fedAuth(idp)
	idp.Now = clock.Now
	good := idp.Token(map[string]any{"aud": "gitdb", "sub": "repo:acme/api"})
	f.Add(good)
	parts := strings.Split(good, ".")
	f.Add(parts[0] + "." + parts[1] + ".")
	f.Add(parts[0] + ".e30." + parts[2])
	f.Add("eyJhbGciOiJub25lIn0.e30.")
	f.Add("a.b.c")
	ctx := context.Background()
	f.Fuzz(func(t *testing.T, raw string) {
		iss, claims, err := a.VerifyJWT(ctx, raw)
		if err != nil {
			return
		}
		if raw != good {
			t.Fatalf("a token other than the issued one verified: %q", raw)
		}
		if iss == nil || claims["aud"] == nil {
			t.Fatalf("verified without issuer or claims")
		}
	})
}

var _ = auth.ErrUnauthenticated
