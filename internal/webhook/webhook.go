// Package webhook delivers events to subscribed URLs: one queue and goroutine
// per subscriber, HMAC-signed bodies, retries with backoff. It is shared by
// the messengers; each brings its own event type, peer key and encoders.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	maxSubscriptions = 100
	queueSize        = 256 // events buffered per subscriber before dropping
	deliveryAttempts = 4   // 1 try + 3 retries: after 1 s, 2 s, 4 s
	deliveryTimeout  = 10 * time.Second
)

var (
	ErrSubscriptionNotFound = errors.New("subscription not found")
	ErrTooManySubscriptions = errors.New("too many subscriptions")
	ErrInvalidWebhookURL    = errors.New("webhook url must be an absolute http(s) URL")
)

// Subscription is a webhook registered for one peer, or for all chats when
// PeerID is the zero value. It lives in memory only: a restart forgets it.
type Subscription[K comparable] struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Peer      string    `json:"peer,omitempty"` // as given by the subscriber
	PeerID    K         `json:"peer_id,omitempty"`
	Format    string    `json:"format"`           // "native" or "echat"
	Secret    string    `json:"secret,omitempty"` // returned only when created
	CreatedAt time.Time `json:"created_at"`
	Delivered uint64    `json:"delivered"`
	Failed    uint64    `json:"failed"`  // gave up after all retries
	Dropped   uint64    `json:"dropped"` // queue was full
}

// Encoder turns an event into a webhook body; false skips the event for this
// subscriber (its format has no such event).
type Encoder[E any] func(E) ([]byte, bool)

// Stamper is an event that records its delivery IDs: Stamp returns a copy
// carrying the event ID (the same for every subscriber, for deduplication)
// and the subscription it is delivered to.
type Stamper[E any] interface {
	Stamp(eventID, subscriptionID string) E
}

type queued[E any] struct {
	id string
	ev E
}

type subscriber[K comparable, E any] struct {
	sub    Subscription[K]
	encode Encoder[E]
	events chan queued[E]
	cancel context.CancelFunc
	done   chan struct{}

	delivered, failed, dropped atomic.Uint64
}

func (s *subscriber[K, E]) snapshot() Subscription[K] {
	out := s.sub
	out.Secret = ""
	out.Delivered, out.Failed, out.Dropped = s.delivered.Load(), s.failed.Load(), s.dropped.Load()
	return out
}

// Hub fans events out to webhook subscribers. Each subscriber has its own
// queue and goroutine, so a slow or dead endpoint only delays itself, and its
// events arrive in order.
type Hub[K comparable, E Stamper[E]] struct {
	log       *slog.Logger
	client    *http.Client
	RetryBase time.Duration // first retry delay, doubled each time; set before use
	ctx       context.Context
	cancel    context.CancelFunc

	mu   sync.RWMutex
	subs map[string]*subscriber[K, E]
}

// NewHub returns a hub for events of type E addressed by peer keys of type K.
func NewHub[K comparable, E Stamper[E]](log *slog.Logger) *Hub[K, E] {
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub[K, E]{
		log: log,
		client: &http.Client{
			Timeout: deliveryTimeout,
			// A redirect could point the signed body somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		RetryBase: time.Second,
		ctx:       ctx,
		cancel:    cancel,
		subs:      make(map[string]*subscriber[K, E]),
	}
}

// Subscribe registers a webhook for peerID (the zero value: every chat)
// whose bodies encode produces. format names the encoding in listings.
func (h *Hub[K, E]) Subscribe(rawURL, peer string, peerID K, format string, encode Encoder[E]) (Subscription[K], error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Subscription[K]{}, ErrInvalidWebhookURL
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return Subscription[K]{}, fmt.Errorf("generate secret: %w", err)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return Subscription[K]{}, h.ctx.Err()
	}
	if len(h.subs) >= maxSubscriptions {
		return Subscription[K]{}, ErrTooManySubscriptions
	}
	ctx, cancel := context.WithCancel(h.ctx)
	s := &subscriber[K, E]{
		sub: Subscription[K]{
			ID: uuid.NewString(), URL: u.String(), Peer: peer, PeerID: peerID, Format: format,
			Secret: hex.EncodeToString(secret), CreatedAt: time.Now().UTC(),
		},
		encode: encode,
		events: make(chan queued[E], queueSize),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	h.subs[s.sub.ID] = s
	go h.run(ctx, s)
	return s.sub, nil
}

// Unsubscribe removes a webhook and waits for its in-flight delivery to stop.
func (h *Hub[K, E]) Unsubscribe(id string) error {
	h.mu.Lock()
	s, ok := h.subs[id]
	delete(h.subs, id)
	h.mu.Unlock()
	if !ok {
		return ErrSubscriptionNotFound
	}
	s.cancel()
	<-s.done
	return nil
}

// List returns the subscriptions, oldest first, without their secrets.
func (h *Hub[K, E]) List() []Subscription[K] {
	h.mu.RLock()
	out := make([]Subscription[K], 0, len(h.subs))
	for _, s := range h.subs {
		out = append(out, s.snapshot())
	}
	h.mu.RUnlock()
	slices.SortFunc(out, func(a, b Subscription[K]) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// Publish queues ev for every subscriber of peerID; the zero peerID reaches
// only all-chats subscribers. It never blocks: when a subscriber's queue is
// full the event is dropped for that subscriber.
func (h *Hub[K, E]) Publish(peerID K, ev E) {
	id := uuid.NewString()
	var all K
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, s := range h.subs {
		if s.sub.PeerID != all && s.sub.PeerID != peerID {
			continue
		}
		select {
		case s.events <- queued[E]{id, ev.Stamp(id, s.sub.ID)}:
		default:
			s.dropped.Add(1)
			h.log.Warn("webhook queue full, event dropped", "subscription", s.sub.ID, "event", id)
		}
	}
}

// Close stops all deliveries and waits for them.
func (h *Hub[K, E]) Close() {
	h.cancel()
	h.mu.Lock()
	subs := h.subs
	h.subs = make(map[string]*subscriber[K, E])
	h.mu.Unlock()
	for _, s := range subs {
		<-s.done
	}
}

func (h *Hub[K, E]) run(ctx context.Context, s *subscriber[K, E]) {
	defer close(s.done)
	for {
		select {
		case <-ctx.Done():
			return
		case q := <-s.events:
			body, ok := s.encode(q.ev)
			if !ok {
				continue // not an event this subscriber's format carries
			}
			if err := h.deliver(ctx, s, q.id, body); err != nil {
				if ctx.Err() != nil {
					return
				}
				s.failed.Add(1)
				h.log.Warn("webhook delivery failed", "subscription", s.sub.ID, "event", q.id, "err", err)
				continue
			}
			s.delivered.Add(1)
		}
	}
}

// permanentError is a response that retrying will not fix (4xx).
type permanentError struct{ status int }

func (e permanentError) Error() string { return "endpoint answered " + strconv.Itoa(e.status) }

func (h *Hub[K, E]) deliver(ctx context.Context, s *subscriber[K, E], eventID string, body []byte) error {
	backoff := h.RetryBase
	for attempt := 1; ; attempt++ {
		err := h.post(ctx, s, eventID, body)
		var perm permanentError
		if err == nil || errors.As(err, &perm) || attempt == deliveryAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

func (h *Hub[K, E]) post(ctx context.Context, s *subscriber[K, E], eventID string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.sub.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "go-messenger-api-webhooks")
	req.Header.Set("X-Webhook-Id", eventID)
	req.Header.Set("X-Webhook-Timestamp", ts)
	req.Header.Set("X-Webhook-Signature", "sha256="+Sign(s.sub.Secret, ts, body))

	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // lets the connection be reused

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("endpoint answered %d", resp.StatusCode)
	case resp.StatusCode >= 300 && resp.StatusCode < 500:
		return permanentError{resp.StatusCode}
	default:
		return fmt.Errorf("endpoint answered %d", resp.StatusCode)
	}
}

// Sign returns the hex HMAC-SHA256 of "timestamp.body" under secret.
// Receivers recompute it to verify the X-Webhook-Signature header, and reject
// stale timestamps to stop replays.
func Sign(secret, timestamp string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(timestamp))
	m.Write([]byte("."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// IsAllPeers reports whether peer asks for every chat ("" or "*").
func IsAllPeers(peer string) bool {
	p := strings.TrimSpace(peer)
	return p == "" || p == "*"
}
