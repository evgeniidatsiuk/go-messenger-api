package telegram

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// fakeClock drives a pacer without real sleeping.
type fakeClock struct {
	mu    sync.Mutex
	t     time.Time
	slept []time.Duration
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *fakeClock) sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slept = append(c.slept, d)
	c.t = c.t.Add(d)
	return nil
}

func testPacer(lim Limits) (*pacer, *fakeClock) {
	c := &fakeClock{t: time.Unix(1_000_000, 0)}
	p := newPacer(lim, func(string, ...any) {})
	p.now, p.sleep = c.now, c.sleep
	return p, c
}

func TestBucketBurstThenPaced(t *testing.T) {
	t.Parallel()
	b := newBucket(time.Second, 3)
	now := time.Unix(0, 0)
	var got []time.Duration
	for range 5 {
		d, ok := b.reserve(now, time.Minute)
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
	if _, ok := b.reserve(now, 2*time.Second); ok {
		t.Error("a wait over maxWait must be refused")
	}
	if d, _ := b.reserve(now.Add(10*time.Second), time.Minute); d != 0 {
		t.Errorf("after idling the burst refills, delay = %v", d)
	}
}

func TestBucketPause(t *testing.T) {
	t.Parallel()
	b := newBucket(time.Second, 3)
	now := time.Unix(0, 0)
	b.pauseUntil(now.Add(5 * time.Second))
	if d, _ := b.reserve(now, time.Minute); d != 5*time.Second {
		t.Errorf("paused bucket: delay = %v, want 5s", d)
	}
}

func TestClassify(t *testing.T) {
	t.Parallel()
	user := &tg.InputPeerUser{UserID: 42}
	tests := []struct {
		in   bin.Encoder
		kind callKind
		peer int64
	}{
		{&tg.MessagesSendMessageRequest{Peer: user}, kindSend, 42},
		{&tg.MessagesSendMediaRequest{Peer: user}, kindSend, 42},
		{&tg.MessagesEditMessageRequest{Peer: user}, kindSend, 42},
		{&tg.MessagesSendReactionRequest{Peer: user}, kindSend, 42},
		{&tg.MessagesDeleteMessagesRequest{}, kindSend, 0},
		{&tg.ContactsResolvePhoneRequest{}, kindResolve, 0},
		{&tg.ContactsResolveUsernameRequest{}, kindResolve, 0},
		{&tg.UploadGetFileRequest{}, kindFile, 0},
		{&tg.MessagesGetHistoryRequest{}, kindOther, 0},
	}
	for _, tt := range tests {
		if k, p := classify(tt.in); k != tt.kind || p != tt.peer {
			t.Errorf("%T: %v %d, want %v %d", tt.in, k, p, tt.kind, tt.peer)
		}
	}
}

type invokerFunc func() error

func (f invokerFunc) Invoke(context.Context, bin.Encoder, bin.Decoder) error { return f() }

func TestPacerSpacesSendsPerChat(t *testing.T) {
	t.Parallel()
	p, c := testPacer(DefaultLimits())
	call := p.Handle(invokerFunc(func() error { return nil }))
	ctx := context.Background()
	send := func(peer int64) { _ = call(ctx, &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerUser{UserID: peer}}, nil) }

	send(1)
	send(2) // another chat, within the burst: no wait
	if total(c.slept) != 0 {
		t.Fatalf("slept %v, want none", c.slept)
	}
	send(1) // same chat again: spaced by PeerInterval
	if total(c.slept) != time.Second {
		t.Fatalf("slept %v, want 1s", c.slept)
	}
}

func TestPacerRefusesLongQueue(t *testing.T) {
	t.Parallel()
	lim := DefaultLimits()
	lim.MaxQueueWait = 2 * time.Second
	p, _ := testPacer(lim)
	// Many callers at the same instant: sleeping does not move the clock, so
	// every reservation queues behind the previous ones.
	p.sleep = func(context.Context, time.Duration) error { return nil }
	call := p.Handle(invokerFunc(func() error { return nil }))
	sent := 0
	var err error
	for i := range 20 {
		if err = call(context.Background(), &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerUser{UserID: int64(i)}}, nil); err != nil {
			break
		}
		sent++
	}
	// Burst of 3, then one per second up to 2s of queueing: 5 accepted.
	if !errors.Is(err, ErrBusy) || sent != 5 {
		t.Fatalf("sent %d then err = %v; want 5 then ErrBusy", sent, err)
	}
}

func TestPacerFloodWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	req := &tg.MessagesGetHistoryRequest{}

	// A short FLOOD_WAIT is waited out and the call retried.
	p, c := testPacer(DefaultLimits())
	calls := 0
	call := p.Handle(invokerFunc(func() error {
		calls++
		if calls == 1 {
			return tgerr.New(420, "FLOOD_WAIT_5")
		}
		return nil
	}))
	if err := call(ctx, req, nil); err != nil || calls != 2 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
	if total(c.slept) < 5*time.Second {
		t.Errorf("slept %v, want at least the 5s Telegram asked for", c.slept)
	}

	// A long one is returned at once, and pauses that kind of call.
	p, _ = testPacer(DefaultLimits())
	calls = 0
	call = p.Handle(invokerFunc(func() error { calls++; return tgerr.New(420, "FLOOD_WAIT_3600") }))
	if err := call(ctx, req, nil); err == nil || calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
	if err := call(ctx, req, nil); !errors.Is(err, ErrBusy) || calls != 1 {
		t.Errorf("while paused: err = %v, calls = %d; want ErrBusy without calling Telegram", err, calls)
	}
}

func total(ds []time.Duration) time.Duration {
	var t time.Duration
	for _, d := range ds {
		t += d
	}
	return t
}
