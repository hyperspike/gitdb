package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
)

// FailureLimiter rate-limits authentication failures (design §11.4): one token bucket per
// key, where a key is a source address or a presented credential's prefix. Each failure takes
// a token; a key whose bucket is empty is refused before any lookup until it refills. Only
// failures count, so a busy CI system with a good token is never limited. Each router keeps
// its own buckets.
type FailureLimiter struct {
	burst  float64
	refill time.Duration // time to regain one token
	clock  clockwork.Clock

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

// NewFailureLimiter allows burst failures per key, then one more per refill. burst <= 0
// disables limiting (a nil *FailureLimiter does too).
func NewFailureLimiter(burst int, refill time.Duration, clock clockwork.Clock) *FailureLimiter {
	if burst <= 0 || refill <= 0 {
		return nil
	}
	if clock == nil {
		clock = clockwork.NewRealClock()
	}
	return &FailureLimiter{burst: float64(burst), refill: refill, clock: clock, buckets: map[string]*bucket{}}
}

// level returns key's bucket brought up to now; called with mu held.
func (l *FailureLimiter) level(key string, now time.Time) *bucket {
	b, ok := l.buckets[key]
	if !ok {
		return &bucket{tokens: l.burst, at: now}
	}
	b.tokens = min(l.burst, b.tokens+float64(now.Sub(b.at))/float64(l.refill))
	b.at = now
	return b
}

// Blocked reports whether any key has no failures left. Empty keys are ignored.
func (l *FailureLimiter) Blocked(keys ...string) bool {
	if l == nil {
		return false
	}
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		if k != "" && l.level(k, now).tokens < 1 {
			return true
		}
	}
	return false
}

// Failed records one failure against each key.
func (l *FailureLimiter) Failed(keys ...string) {
	if l == nil {
		return
	}
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) >= 100000 {
		// Drop full buckets; they're the same as absent ones.
		for k := range l.buckets {
			if l.level(k, now).tokens >= l.burst {
				delete(l.buckets, k)
			}
		}
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		b := l.level(k, now)
		b.tokens = max(0, b.tokens-1)
		l.buckets[k] = b
	}
}

// AddrKey is the limiter key for a client address ("host:port" or a bare host).
func AddrKey(addr string) string {
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			addr = addr[:i]
			break
		}
		if addr[i] == ']' {
			break
		}
	}
	if addr == "" {
		return ""
	}
	return "addr:" + addr
}

// SecretKey is the limiter key for a presented token: its first 16 bytes, which identify a
// guessing run without keeping the secret. Every JWT from one issuer starts with the same
// header, so a JWT is keyed by a hash of the whole token instead.
func SecretKey(secret string) string {
	if LooksLikeJWT(secret) {
		sum := sha256.Sum256([]byte(secret))
		return "jwt:" + hex.EncodeToString(sum[:8])
	}
	if len(secret) > 16 {
		secret = secret[:16]
	}
	return "secret:" + secret
}
