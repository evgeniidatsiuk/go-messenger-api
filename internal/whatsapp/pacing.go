package whatsapp

// Pacing. WhatsApp does not answer bursts with "wait N seconds" as Telegram
// does: it bans. Accounts get restricted for messaging many people quickly,
// above all new numbers and people who never wrote first, and for checking
// many numbers. So sends and number lookups are queued behind token buckets,
// and a call that would wait longer than MaxQueueWait is refused at once
// with ErrBusy, so callers retry later instead of piling up.

import (
	"context"
	"errors"
	"time"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/lru"
	"github.com/evgeniidatsiuk/go-messenger-api/internal/ratelimit"
)

// ErrBusy means a call would have to queue for too long. Retry later.
var ErrBusy = errors.New("too many requests queued; try again later")

// Limits configures pacing. The defaults are conservative; raise them only
// for an account with a long, clean history.
type Limits struct {
	SendInterval   time.Duration // sends, edits, deletes, reactions: one per interval overall…
	SendBurst      int           // …after an initial burst of this many
	PeerInterval   time.Duration // and at most one per interval to the same chat
	LookupInterval time.Duration // "is this number on WhatsApp?" checks
	LookupBurst    int
	MaxQueueWait   time.Duration // refuse a call that would wait longer
}

// DefaultLimits are used when Config.Limits is zero.
func DefaultLimits() Limits {
	return Limits{
		SendInterval: 2 * time.Second, SendBurst: 3, PeerInterval: time.Second,
		LookupInterval: 5 * time.Second, LookupBurst: 3,
		MaxQueueWait: 30 * time.Second,
	}
}

type pacer struct {
	lim     Limits
	sends   *ratelimit.Bucket
	lookups *ratelimit.Bucket
	peers   *lru.Cache[string, *ratelimit.Bucket]
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
}

func newPacer(lim Limits) *pacer {
	return &pacer{
		lim:     lim,
		sends:   ratelimit.NewBucket(lim.SendInterval, lim.SendBurst),
		lookups: ratelimit.NewBucket(lim.LookupInterval, lim.LookupBurst),
		peers:   lru.New[string, *ratelimit.Bucket](10_000),
		now:     time.Now,
		sleep:   sleepCtx,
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

func (p *pacer) wait(ctx context.Context, buckets ...*ratelimit.Bucket) error {
	for _, b := range buckets {
		d, ok := b.Reserve(p.now(), p.lim.MaxQueueWait)
		if !ok {
			return ErrBusy
		}
		if err := p.sleep(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

// send waits for a slot to send to the chat keyed peer.
func (p *pacer) send(ctx context.Context, peer string) error {
	var b *ratelimit.Bucket
	p.peers.Update(peer, func(cur *ratelimit.Bucket) *ratelimit.Bucket {
		if cur == nil {
			cur = ratelimit.NewBucket(p.lim.PeerInterval, 1)
		}
		b = cur
		return cur
	})
	return p.wait(ctx, p.sends, b)
}

// lookup waits for a slot to check a number.
func (p *pacer) lookup(ctx context.Context) error { return p.wait(ctx, p.lookups) }
