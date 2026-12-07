package telegram

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// EventMessageNew is sent for every new message in a private chat, incoming
// or outgoing (including messages sent from other devices).
const EventMessageNew = "message.new"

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

// Event is the JSON body POSTed to a webhook.
type Event struct {
	ID             string `json:"id"` // same for every subscriber of one message; use it to deduplicate retries
	Type           string `json:"type"`
	SubscriptionID string `json:"subscription_id"`
	Peer           *User  `json:"peer,omitempty"` // the other side of the chat; absent for deletions of unknown messages

	// ClientMessageID is the ID the API client gave the message when it sent
	// it through this API (e-chat's message.id), if any.
	ClientMessageID string `json:"client_message_id,omitempty"`

	Message    *Message        `json:"message,omitempty"`     // message.new, message.edited, message.reaction (when known)
	Reaction   *ReactionChange `json:"reaction,omitempty"`    // message.reaction
	MessageIDs []int           `json:"message_ids,omitempty"` // message.deleted
}

// Subscription is a webhook registered for one peer, or for all private
// chats when PeerID is 0. It lives in memory only: a restart forgets it.
type Subscription struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Peer      string    `json:"peer,omitempty"` // as given by the subscriber
	PeerID    int64     `json:"peer_id,omitempty"`
	Format    string    `json:"format"`           // "native" or "echat"
	Secret    string    `json:"secret,omitempty"` // returned only when created
	CreatedAt time.Time `json:"created_at"`
	Delivered uint64    `json:"delivered"`
	Failed    uint64    `json:"failed"`  // gave up after all retries
	Dropped   uint64    `json:"dropped"` // queue was full
}

// Encoder turns an event into a webhook body; false skips the event for this
// subscriber (its format has no such event).
type Encoder func(Event) ([]byte, bool)

// FormatNative is this API's own event JSON.
const FormatNative = "native"

func encodeNative(ev Event) ([]byte, bool) {
	b, err := json.Marshal(ev)
	return b, err == nil
}

type subscriber struct {
	sub    Subscription
	encode Encoder
	events chan Event
	cancel context.CancelFunc
	done   chan struct{}

	delivered, failed, dropped atomic.Uint64
}

func (s *subscriber) snapshot() Subscription {
	out := s.sub
	out.Secret = ""
	out.Delivered, out.Failed, out.Dropped = s.delivered.Load(), s.failed.Load(), s.dropped.Load()
	return out
}

// Hub fans events out to webhook subscribers. Each subscriber has its own
// queue and goroutine, so a slow or dead endpoint only delays itself, and its
// events arrive in order.
type Hub struct {
	log       *slog.Logger
	client    *http.Client
	retryBase time.Duration // first retry delay, doubled each time
	ctx       context.Context
	cancel    context.CancelFunc

	mu   sync.RWMutex
	subs map[string]*subscriber
}

func NewHub(log *slog.Logger) *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{
		log: log,
		client: &http.Client{
			Timeout: deliveryTimeout,
			// A redirect could point the signed body somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		retryBase: time.Second,
		ctx:       ctx,
		cancel:    cancel,
		subs:      make(map[string]*subscriber),
	}
}

// Subscribe registers a webhook with native events. peerID 0 means every
// private chat.
func (h *Hub) Subscribe(rawURL, peer string, peerID int64) (Subscription, error) {
	return h.SubscribeFormat(rawURL, peer, peerID, FormatNative, encodeNative)
}

// SubscribeFormat registers a webhook whose bodies encode produces.
func (h *Hub) SubscribeFormat(rawURL, peer string, peerID int64, format string, encode Encoder) (Subscription, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Subscription{}, ErrInvalidWebhookURL
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return Subscription{}, fmt.Errorf("generate secret: %w", err)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return Subscription{}, h.ctx.Err()
	}
	if len(h.subs) >= maxSubscriptions {
		return Subscription{}, ErrTooManySubscriptions
	}
	ctx, cancel := context.WithCancel(h.ctx)
	s := &subscriber{
		sub: Subscription{
			ID: uuid.NewString(), URL: u.String(), Peer: peer, PeerID: peerID, Format: format,
			Secret: hex.EncodeToString(secret), CreatedAt: time.Now().UTC(),
		},
		encode: encode,
		events: make(chan Event, queueSize),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	h.subs[s.sub.ID] = s
	go h.run(ctx, s)
	return s.sub, nil
}

// Unsubscribe removes a webhook and waits for its in-flight delivery to stop.
func (h *Hub) Unsubscribe(id string) error {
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
func (h *Hub) List() []Subscription {
	h.mu.RLock()
	out := make([]Subscription, 0, len(h.subs))
	for _, s := range h.subs {
		out = append(out, s.snapshot())
	}
	h.mu.RUnlock()
	slices.SortFunc(out, func(a, b Subscription) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// Publish queues ev for every subscriber of peerID. It never blocks: when a
// subscriber's queue is full the event is dropped for that subscriber.
func (h *Hub) Publish(peerID int64, ev Event) {
	ev.ID = uuid.NewString()
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, s := range h.subs {
		if s.sub.PeerID != 0 && s.sub.PeerID != peerID {
			continue
		}
		e := ev
		e.SubscriptionID = s.sub.ID
		select {
		case s.events <- e:
		default:
			s.dropped.Add(1)
			h.log.Warn("webhook queue full, event dropped", "subscription", s.sub.ID, "event", e.ID)
		}
	}
}

// Close stops all deliveries and waits for them.
func (h *Hub) Close() {
	h.cancel()
	h.mu.Lock()
	subs := h.subs
	h.subs = make(map[string]*subscriber)
	h.mu.Unlock()
	for _, s := range subs {
		<-s.done
	}
}

func (h *Hub) run(ctx context.Context, s *subscriber) {
	defer close(s.done)
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-s.events:
			body, ok := s.encode(ev)
			if !ok {
				continue // not an event this subscriber's format carries
			}
			if err := h.deliver(ctx, s, ev.ID, body); err != nil {
				if ctx.Err() != nil {
					return
				}
				s.failed.Add(1)
				h.log.Warn("webhook delivery failed", "subscription", s.sub.ID, "event", ev.ID, "err", err)
				continue
			}
			s.delivered.Add(1)
		}
	}
}

// permanentError is a response that retrying will not fix (4xx).
type permanentError struct{ status int }

func (e permanentError) Error() string { return "endpoint answered " + strconv.Itoa(e.status) }

func (h *Hub) deliver(ctx context.Context, s *subscriber, eventID string, body []byte) error {
	backoff := h.retryBase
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

func (h *Hub) post(ctx context.Context, s *subscriber, eventID string, body []byte) error {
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

// isAllPeers reports whether peer asks for every private chat.
func isAllPeers(peer string) bool {
	p := strings.TrimSpace(peer)
	return p == "" || p == "*"
}
