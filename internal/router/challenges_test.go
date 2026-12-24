package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// testChallenges is a challenge tracker with a clock moved by hand.
func testChallenges(maxKeys int) (*challenges, *[]GitAccess, *time.Time) {
	var out []GitAccess
	now := time.Unix(1_800_000_000, 0)
	c := newChallenges(30*time.Second, maxKeys, func(a GitAccess) { out = append(out, a) })
	c.now = func() time.Time { return now }
	return c, &out, &now
}

func TestChallengeRetryDropped(t *testing.T) {
	c, out, now := testChallenges(10)
	k := challengeKey{"192.0.2.1", "acme/api"}
	c.park(k, GitAccess{Reason: reasonAnonymous})
	*now = now.Add(time.Second)
	c.retried(k)
	*now = now.Add(time.Minute)
	c.expire()
	c.flush()
	if len(*out) != 0 {
		t.Fatalf("a retried challenge was written: %+v", *out)
	}
}

func TestChallengeProbeWritten(t *testing.T) {
	c, out, now := testChallenges(10)
	c.park(challengeKey{"192.0.2.1", "acme/api"}, GitAccess{Reason: reasonAnonymous, RepoPath: "acme/api"})
	*now = now.Add(29 * time.Second)
	c.expire()
	if len(*out) != 0 {
		t.Fatalf("written inside the hold: %+v", *out)
	}
	// A retry from another address, or for another path, is not this one's.
	c.retried(challengeKey{"192.0.2.2", "acme/api"})
	c.retried(challengeKey{"192.0.2.1", "acme/web"})
	*now = now.Add(time.Second)
	c.expire()
	if len(*out) != 1 || (*out)[0].Detail != "challenges: 1" || (*out)[0].RepoPath != "acme/api" {
		t.Fatalf("probe = %+v", *out)
	}
}

func TestChallengeRepeatsCoalesce(t *testing.T) {
	c, out, now := testChallenges(10)
	k := challengeKey{"192.0.2.1", "acme/api"}
	for range 3 {
		c.park(k, GitAccess{Reason: reasonAnonymous})
		*now = now.Add(5 * time.Second)
	}
	*now = now.Add(30 * time.Second)
	c.expire()
	if len(*out) != 1 || (*out)[0].Detail != "challenges: 3" {
		t.Fatalf("repeats = %+v", *out)
	}
}

func TestChallengeFullWritesOldest(t *testing.T) {
	c, out, _ := testChallenges(2)
	for _, p := range []string{"a/1", "a/2", "a/3"} {
		c.park(challengeKey{"192.0.2.1", p}, GitAccess{RepoPath: p})
	}
	if len(*out) != 1 || (*out)[0].RepoPath != "a/1" {
		t.Fatalf("full map wrote %+v", *out)
	}
	c.flush()
	if len(*out) != 3 || (*out)[1].RepoPath != "a/2" || (*out)[2].RepoPath != "a/3" {
		t.Fatalf("flush wrote %+v", *out)
	}
}

// The drain writes every parked challenge, through the writer, before the writer stops.
func TestChallengeDrainFlush(t *testing.T) {
	r, rec := testRouter(fakeStore{})
	req := httptest.NewRequest(http.MethodGet, "/acme/secret.git/info/refs?service=git-upload-pack", nil)
	req.RemoteAddr = "192.0.2.9:4000"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", w.Code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.RunGitAccess(ctx)
	got := rec.all()
	if len(got) != 1 {
		t.Fatalf("records %+v", got)
	}
	if a := got[0]; a.Kind != kindAuth || a.Outcome != outcomeRefused || a.Reason != reasonAnonymous || a.RepoPath != "acme/secret" ||
		a.Principal != 0 || a.ClientIP != "192.0.2.9" || a.Detail != "challenges: 1" || a.Service != svcUploadPack {
		t.Fatalf("record %+v", a)
	}
}
