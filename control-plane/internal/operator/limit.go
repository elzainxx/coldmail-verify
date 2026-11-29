package operator

// limit.go — the two token buckets of the subtree. The callers' routes have no rate limit of their own (their per-caller rate limiting is a later dial, api.go), so this is the
// module's first one and it is deliberately small: one bucket for authenticated requests, whose rate is the live dial operator_rate_per_minute (read at each request, so changing it
// takes effect at once), and one for requests that FAIL authentication, which is fixed. They are separate so that a flood of wrong keys can neither use up the real operator's
// allowance nor be answered faster than the bucket lets it be (the answer to an exhausted failure bucket is 429, which is itself cheap and says nothing about the key).

import (
	"sync"
	"time"
)

// bucket is a token bucket whose rate can change between calls. Capacity equals one minute of the rate (at least one token).
type bucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
	primed bool
}

// take consumes one token at the given per-minute rate. It reports whether one was available and, when not, how long until one is.
func (b *bucket) take(now time.Time, perMinute int) (ok bool, retryAfter time.Duration) {
	if perMinute < 1 {
		perMinute = 1
	}
	capacity := float64(perMinute)
	perSec := capacity / 60.0
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.primed {
		b.tokens, b.last, b.primed = capacity, now, true
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens += el * perSec
		b.last = now
	}
	if b.tokens > capacity {
		b.tokens = capacity
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	need := (1 - b.tokens) / perSec
	return false, time.Duration(need * float64(time.Second))
}

// failedAuthPerMinute is the fixed allowance of requests that fail authentication.
const failedAuthPerMinute = 30
