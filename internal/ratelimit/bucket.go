// Package ratelimit paces calls to a messenger with token buckets.
package ratelimit

import (
	"sync"
	"time"
)

// Bucket is a token bucket in its GCRA form: tat is the theoretical arrival
// time of the next call, and a call may go when it is at most
// (burst-1)·interval ahead of now. Pushing tat forward pauses the bucket.
type Bucket struct {
	mu       sync.Mutex
	interval time.Duration
	burst    int
	tat      time.Time
}

func NewBucket(interval time.Duration, burst int) *Bucket {
	if burst < 1 {
		burst = 1
	}
	return &Bucket{interval: interval, burst: burst}
}

// Reserve books the next slot and returns how long to wait for it, or false
// without booking when that wait exceeds maxWait.
func (b *Bucket) Reserve(now time.Time, maxWait time.Duration) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tat := b.tat
	if tat.Before(now) {
		tat = now
	}
	delay := tat.Add(-time.Duration(b.burst-1) * b.interval).Sub(now)
	if delay < 0 {
		delay = 0
	}
	if delay > maxWait {
		return delay, false
	}
	b.tat = tat.Add(b.interval)
	return delay, true
}

// PauseUntil keeps the bucket closed until t, burst included.
func (b *Bucket) PauseUntil(t time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if closed := t.Add(time.Duration(b.burst-1) * b.interval); closed.After(b.tat) {
		b.tat = closed
	}
}
