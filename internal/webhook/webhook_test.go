package webhook

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// testEvent is a minimal event: what the hub needs and nothing else.
type testEvent struct {
	ID             string `json:"id"`
	SubscriptionID string `json:"subscription_id"`
	Text           string `json:"text"`
}

func (e testEvent) Stamp(id, sub string) testEvent {
	e.ID, e.SubscriptionID = id, sub
	return e
}

func encodeJSON(e testEvent) ([]byte, bool) {
	b, err := json.Marshal(e)
	return b, err == nil
}

type testHub struct{ *Hub[int64, testEvent] }

func (h testHub) Subscribe(url, peer string, peerID int64) (Subscription[int64], error) {
	return h.Hub.Subscribe(url, peer, peerID, "json", encodeJSON)
}

func newTestHub(t *testing.T) testHub {
	t.Helper()
	h := NewHub[int64, testEvent](slog.New(slog.DiscardHandler))
	h.RetryBase = time.Millisecond
	t.Cleanup(h.Close)
	return testHub{h}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHubDeliversSignedEvent(t *testing.T) {
	t.Parallel()
	got := make(chan *http.Request, 1)
	bodies := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r
		bodies <- b
	}))
	defer srv.Close()

	h := newTestHub(t)
	sub, err := h.Subscribe(srv.URL, "+380000000000", 42)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Secret == "" {
		t.Fatal("secret not returned on create")
	}
	h.Publish(42, testEvent{Text: "hi"})

	r, body := <-got, <-bodies
	want := "sha256=" + Sign(sub.Secret, r.Header.Get("X-Webhook-Timestamp"), body)
	if s := r.Header.Get("X-Webhook-Signature"); s != want {
		t.Fatalf("signature = %q, want %q", s, want)
	}
	var ev testEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.SubscriptionID != sub.ID || ev.Text != "hi" || ev.ID != r.Header.Get("X-Webhook-Id") {
		t.Fatalf("unexpected event %+v", ev)
	}
	if l := h.List(); len(l) != 1 || l[0].Secret != "" {
		t.Fatalf("List must hide secrets: %+v", l)
	}
}

func TestHubFiltersByPeer(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()

	h := newTestHub(t)
	one, _ := h.Subscribe(srv.URL, "1", 1)
	all, _ := h.Subscribe(srv.URL, "*", 0)
	h.Publish(2, testEvent{})
	h.Publish(1, testEvent{})

	waitFor(t, func() bool { return hits.Load() == 3 })
	stats := map[string]uint64{}
	for _, s := range h.List() {
		stats[s.ID] = s.Delivered
	}
	if stats[one.ID] != 1 || stats[all.ID] != 2 {
		t.Fatalf("delivered: peer-1 sub %d (want 1), all sub %d (want 2)", stats[one.ID], stats[all.ID])
	}
}

func TestHubRetries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		status    func(attempt int32) int
		wantCalls int32
		delivered bool
	}{
		{"5xx then ok", func(n int32) int { return map[bool]int{true: 500, false: 200}[n < 3] }, 3, true},
		{"5xx forever", func(int32) int { return 503 }, deliveryAttempts, false},
		{"4xx is permanent", func(int32) int { return 400 }, 1, false},
		{"429 is retried", func(n int32) int { return map[bool]int{true: 429, false: 204}[n < 2] }, 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status(calls.Add(1)))
			}))
			defer srv.Close()

			h := newTestHub(t)
			if _, err := h.Subscribe(srv.URL, "*", 0); err != nil {
				t.Fatal(err)
			}
			h.Publish(1, testEvent{})
			waitFor(t, func() bool { s := h.List()[0]; return s.Delivered+s.Failed == 1 })

			s := h.List()[0]
			if calls.Load() != tt.wantCalls || (s.Delivered == 1) != tt.delivered {
				t.Fatalf("calls = %d (want %d), delivered = %d", calls.Load(), tt.wantCalls, s.Delivered)
			}
		})
	}
}

func TestHubSubscribeValidation(t *testing.T) {
	t.Parallel()
	h := newTestHub(t)
	for _, u := range []string{"", "ftp://x", "/relative", "http://"} {
		if _, err := h.Subscribe(u, "*", 0); err != ErrInvalidWebhookURL {
			t.Errorf("Subscribe(%q) err = %v, want ErrInvalidWebhookURL", u, err)
		}
	}
	if err := h.Unsubscribe("missing"); err != ErrSubscriptionNotFound {
		t.Errorf("Unsubscribe err = %v", err)
	}
}

func TestHubUnsubscribeStopsDelivery(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()

	h := newTestHub(t)
	sub, _ := h.Subscribe(srv.URL, "*", 0)
	if err := h.Unsubscribe(sub.ID); err != nil {
		t.Fatal(err)
	}
	h.Publish(1, testEvent{})
	time.Sleep(50 * time.Millisecond)
	if hits.Load() != 0 || len(h.List()) != 0 {
		t.Fatalf("hits = %d, subs = %d", hits.Load(), len(h.List()))
	}
}
