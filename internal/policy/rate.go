package policy

import (
	"fmt"
	"sync"
	"time"
)

const (
	DefaultRatePerMinute = 60
	burstFraction        = 3
)

// limiter is a token bucket per peer.
type limiter struct {
	tokens float64
	last   time.Time
}

type rateKeeper struct {
	mu        sync.Mutex
	buckets   map[string]*limiter
	perMinute float64
}

func newRateKeeper(perMinute int) *rateKeeper {
	if perMinute == 0 {
		perMinute = DefaultRatePerMinute
	}
	return &rateKeeper{buckets: map[string]*limiter{}, perMinute: float64(perMinute)}
}

// allow reports whether a peer may send now, and how long to wait if not.
func (r *rateKeeper) allow(name string, now time.Time) (bool, time.Duration) {
	if r.perMinute < 0 {
		return true, 0 // explicitly unlimited
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	burst := r.perMinute / burstFraction
	if burst < 1 {
		burst = 1
	}
	b, ok := r.buckets[name]
	if !ok {
		b = &limiter{tokens: burst, last: now}
		r.buckets[name] = b
	}
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens += elapsed.Minutes() * r.perMinute
	}
	b.last = now
	if b.tokens > burst {
		b.tokens = burst
	}
	if b.tokens < 1 {
		// Time until one whole token exists again.
		wait := time.Duration((1 - b.tokens) / r.perMinute * float64(time.Minute))
		return false, wait
	}
	b.tokens--
	return true, 0
}

func (r *rateKeeper) forget(name string) {
	r.mu.Lock()
	delete(r.buckets, name)
	r.mu.Unlock()
}

func rateReason(wait time.Duration) string {
	d := wait.Round(time.Second)
	if d < time.Second {
		d = time.Second
	}
	return fmt.Sprintf("you are sending faster than this node accepts; wait %s and try again", d)
}
