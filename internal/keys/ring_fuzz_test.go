package keys

import (
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
)

// The session token parser (M4.X2): only a token the ring signed verifies, and what verifies
// carries the claims that were signed.
func FuzzRingVerify(f *testing.F) {
	clock := clockwork.NewFakeClock()
	r := NewRing(clock)
	r.Set([]RouterKey{{KID: "k1", Secret: []byte("secret one"), NotBefore: clock.Now().Add(-time.Hour), NotAfter: clock.Now().Add(time.Hour)}})
	want := Claims{Repo: 7, Principal: 3, Generation: 42, Expires: clock.Now().Add(10 * time.Minute)}
	good, err := r.Sign(want)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(good)
	f.Add(good[:len(good)-2])
	f.Add("e30.k1.")
	f.Add("..")
	f.Fuzz(func(t *testing.T, tok string) {
		c, err := r.Verify(tok)
		if err != nil {
			return
		}
		if c.Repo != want.Repo || c.Principal != want.Principal || c.Generation != want.Generation {
			t.Fatalf("%q verified with claims %+v", tok, c)
		}
	})
}
