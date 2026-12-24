package router

import (
	"container/list"
	"context"
	"strconv"
	"sync"
	"time"
)

// Anonymous challenges (M5.E2). git sends an anonymous request ahead of every authenticated
// session over HTTP and sends its credentials only once challenged, so a challenge alone is
// not a refusal. It is parked, keyed by the client's address and the path, for
// git_access_challenge_hold: a request with credentials for the same key in that time is
// git's retry and drops it; otherwise it is written as a refusal with reason anonymous, a
// probe. A retry that lands on another router can't drop it, so it counts as a probe there.

const (
	reasonAnonymous = "anonymous"
	// challengeKeys bounds the parked challenges; when full, the oldest is written at once.
	challengeKeys = 10000
	// defaultChallengeHold is git_access_challenge_hold's default.
	defaultChallengeHold = 30 * time.Second
)

type challengeKey struct{ ip, path string }

type parked struct {
	key  challengeKey
	rec  GitAccess
	n    int
	due  time.Time
	elem *list.Element
}

// challenges holds parked challenges in arrival order, which is due order: the hold is fixed.
type challenges struct {
	hold  time.Duration
	max   int
	write func(GitAccess)
	now   func() time.Time

	mu    sync.Mutex
	byKey map[challengeKey]*parked
	order *list.List // of *parked, oldest first
}

func newChallenges(hold time.Duration, maxKeys int, write func(GitAccess)) *challenges {
	if hold <= 0 {
		hold = defaultChallengeHold
	}
	return &challenges{hold: hold, max: maxKeys, write: write, now: time.Now, byKey: map[challengeKey]*parked{}, order: list.New()}
}

// park holds rec, a challenge for key. A challenge for a key already parked only counts.
func (c *challenges) park(key challengeKey, rec GitAccess) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.byKey[key]; p != nil {
		p.n++
		return
	}
	if len(c.byKey) >= c.max {
		c.emit(c.order.Front().Value.(*parked))
	}
	p := &parked{key: key, rec: rec, n: 1, due: c.now().Add(c.hold)}
	p.elem = c.order.PushBack(p)
	c.byKey[key] = p
}

// retried drops the challenge parked for key: a request with credentials followed it.
func (c *challenges) retried(key challengeKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.byKey[key]; p != nil {
		c.order.Remove(p.elem)
		delete(c.byKey, key)
	}
}

// expire writes the challenges whose hold has passed.
func (c *challenges) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for e := c.order.Front(); e != nil && !e.Value.(*parked).due.After(now); e = c.order.Front() {
		c.emit(e.Value.(*parked))
	}
}

// flush writes every parked challenge.
func (c *challenges) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for e := c.order.Front(); e != nil; e = c.order.Front() {
		c.emit(e.Value.(*parked))
	}
}

// emit writes p and forgets it. The caller holds mu.
func (c *challenges) emit(p *parked) {
	c.order.Remove(p.elem)
	delete(c.byKey, p.key)
	p.rec.Detail = "challenges: " + strconv.Itoa(p.n)
	c.write(p.rec)
}

// run expires parked challenges until ctx ends, then writes the rest.
func (c *challenges) run(ctx context.Context) {
	t := time.NewTicker(max(min(c.hold/10, time.Second), 10*time.Millisecond)) // real time, as the writer
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			c.flush()
			return
		case <-t.C:
			c.expire()
		}
	}
}
