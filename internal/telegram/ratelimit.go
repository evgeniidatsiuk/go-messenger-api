package telegram

// Pacing of Telegram calls, so the account is not flood-limited or flagged
// for spam. A personal account is limited far more than a bot: Telegram
// answers bursts with FLOOD_WAIT_X ("wait X seconds") and messaging many
// people quickly with PEER_FLOOD (a spam restriction that can last days).
//
// Every RPC passes this middleware. Calls are grouped by kind, each kind has
// a token bucket, and sends are also spaced per chat. A call waits its turn
// (a queue, in arrival order); one that would wait longer than MaxQueueWait
// is refused at once with ErrBusy, so callers can retry later instead of
// piling up. A FLOOD_WAIT pauses that kind of call for the time Telegram
// asks, then the call is retried if the wait is short.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ErrBusy means a call would have to queue for too long. Retry later.
var ErrBusy = errors.New("too many requests queued; try again later")

// Limits configures pacing. The defaults are deliberately conservative for a
// personal account; raise them only after watching for FLOOD_WAIT in logs.
type Limits struct {
	SendInterval    time.Duration // sends, edits, deletes, reactions: one per interval overall…
	SendBurst       int           // …after an initial burst of this many
	PeerInterval    time.Duration // and at most one per interval to the same chat
	ResolveInterval time.Duration // contacts.resolvePhone / resolveUsername
	ResolveBurst    int
	CallInterval    time.Duration // every other call except file transfer
	CallBurst       int
	MaxQueueWait    time.Duration // refuse a call that would wait longer
	MaxFloodWait    time.Duration // retry after a FLOOD_WAIT up to this long
}

// DefaultLimits are the limits used when Config.Limits is zero.
func DefaultLimits() Limits {
	return Limits{
		SendInterval: time.Second, SendBurst: 3, PeerInterval: time.Second,
		ResolveInterval: 6 * time.Second, ResolveBurst: 3,
		CallInterval: 100 * time.Millisecond, CallBurst: 20,
		MaxQueueWait: 30 * time.Second, MaxFloodWait: time.Minute,
	}
}

// bucket is a token bucket in its GCRA form: tat is the theoretical arrival
// time of the next call, and a call may go when it is at most
// (burst-1)·interval ahead of now. Pushing tat forward pauses the bucket.
type bucket struct {
	mu       sync.Mutex
	interval time.Duration
	burst    int
	tat      time.Time
}

func newBucket(interval time.Duration, burst int) *bucket {
	if burst < 1 {
		burst = 1
	}
	return &bucket{interval: interval, burst: burst}
}

// reserve books the next slot and returns how long to wait for it, or false
// without booking when that wait exceeds maxWait.
func (b *bucket) reserve(now time.Time, maxWait time.Duration) (time.Duration, bool) {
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

// pauseUntil keeps the bucket closed until t, burst included.
func (b *bucket) pauseUntil(t time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if closed := t.Add(time.Duration(b.burst-1) * b.interval); closed.After(b.tat) {
		b.tat = closed
	}
}

type callKind int

const (
	kindOther callKind = iota
	kindSend
	kindResolve
	kindFile // file transfer: not paced (many parts per file), but honours FLOOD_WAIT
)

func (k callKind) String() string {
	return [...]string{"call", "send", "resolve", "file"}[k]
}

// classify tells what kind of call a request is and, for sends, its chat.
func classify(in bin.Encoder) (callKind, int64) {
	peerOf := func(p tg.InputPeerClass) int64 {
		if u, ok := p.(*tg.InputPeerUser); ok {
			return u.UserID
		}
		return 0
	}
	switch r := in.(type) {
	case *tg.MessagesSendMessageRequest:
		return kindSend, peerOf(r.Peer)
	case *tg.MessagesSendMediaRequest:
		return kindSend, peerOf(r.Peer)
	case *tg.MessagesEditMessageRequest:
		return kindSend, peerOf(r.Peer)
	case *tg.MessagesSendReactionRequest:
		return kindSend, peerOf(r.Peer)
	case *tg.MessagesDeleteMessagesRequest:
		return kindSend, 0
	case *tg.ContactsResolvePhoneRequest, *tg.ContactsResolveUsernameRequest:
		return kindResolve, 0
	case *tg.UploadGetFileRequest, *tg.UploadSaveFilePartRequest, *tg.UploadSaveBigFilePartRequest:
		return kindFile, 0
	}
	return kindOther, 0
}

// pacer is the rate-limiting middleware.
type pacer struct {
	lim   Limits
	kinds map[callKind]*bucket
	peers *lru[int64, *bucket]
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
	warn  func(msg string, args ...any)
}

func newPacer(lim Limits, warn func(string, ...any)) *pacer {
	return &pacer{
		lim: lim,
		kinds: map[callKind]*bucket{
			kindSend:    newBucket(lim.SendInterval, lim.SendBurst),
			kindResolve: newBucket(lim.ResolveInterval, lim.ResolveBurst),
			kindOther:   newBucket(lim.CallInterval, lim.CallBurst),
			kindFile:    newBucket(0, 1), // only ever paused by FLOOD_WAIT
		},
		peers: newLRU[int64, *bucket](10_000),
		now:   time.Now,
		sleep: sleepCtx,
		warn:  warn,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (p *pacer) peerBucket(id int64) *bucket {
	var b *bucket
	p.peers.update(id, func(cur *bucket) *bucket {
		if cur == nil {
			cur = newBucket(p.lim.PeerInterval, 1)
		}
		b = cur
		return cur
	})
	return b
}

// wait queues the call behind its kind's bucket and, for a send, its chat's,
// for at most maxWait.
func (p *pacer) wait(ctx context.Context, kind callKind, peer int64, maxWait time.Duration) error {
	buckets := []*bucket{p.kinds[kind]}
	if kind == kindSend && peer != 0 {
		buckets = append(buckets, p.peerBucket(peer))
	}
	for _, b := range buckets {
		d, ok := b.reserve(p.now(), maxWait)
		if !ok {
			return ErrBusy
		}
		if err := p.sleep(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

// Handle implements telegram.Middleware.
func (p *pacer) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		kind, peer := classify(in)
		maxWait := p.lim.MaxQueueWait
		for attempt := 1; ; attempt++ {
			if err := p.wait(ctx, kind, peer, maxWait); err != nil {
				return err
			}
			err := next.Invoke(ctx, in, out)
			d, flood := tgerr.AsFloodWait(err)
			if !flood {
				return err
			}
			// Pause this kind of call for everyone, not just this caller.
			p.kinds[kind].pauseUntil(p.now().Add(d))
			p.warn("telegram FLOOD_WAIT", "kind", kind.String(), "wait", d, "attempt", attempt)
			if d > p.lim.MaxFloodWait || attempt == 3 {
				return err
			}
			maxWait = p.lim.MaxFloodWait + p.lim.MaxQueueWait // the retry may wait out the pause
		}
	}
}
