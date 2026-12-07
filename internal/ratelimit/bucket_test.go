package ratelimit

import (
	"testing"
	"time"
)

func TestBucketBurstThenPaced(t *testing.T) {
	t.Parallel()
	b := NewBucket(time.Second, 3)
	now := time.Unix(0, 0)
	var got []time.Duration
	for range 5 {
		d, ok := b.Reserve(now, time.Minute)
		if !ok {
			t.Fatal("refused")
		}
		got = append(got, d)
	}
	want := []time.Duration{0, 0, 0, time.Second, 2 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delays = %v, want %v", got, want)
		}
	}
	if _, ok := b.Reserve(now, 2*time.Second); ok {
		t.Error("a wait over maxWait must be refused")
	}
	if d, _ := b.Reserve(now.Add(10*time.Second), time.Minute); d != 0 {
		t.Errorf("after idling the burst refills, delay = %v", d)
	}
}

func TestBucketPause(t *testing.T) {
	t.Parallel()
	b := NewBucket(time.Second, 3)
	now := time.Unix(0, 0)
	b.PauseUntil(now.Add(5 * time.Second))
	if d, _ := b.Reserve(now, time.Minute); d != 5*time.Second {
		t.Errorf("paused bucket: delay = %v, want 5s", d)
	}
}
