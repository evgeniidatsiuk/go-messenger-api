package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/echat"
	"github.com/gin-gonic/gin"
	"github.com/gotd/td/tg"
)

func echatService(t *testing.T) *Service {
	t.Helper()
	s := newTestService(t)
	s.self = &User{ID: 1, Phone: "380501112233"}
	return s
}

// sent returns the webhook body, or nil when the event was skipped.
func sent(b []byte, ok bool) []byte {
	if !ok {
		return nil
	}
	return b
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if b == nil {
		t.Fatal("event was skipped")
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestEncodeEchatIncoming(t *testing.T) {
	t.Parallel()
	s := echatService(t)
	date := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	ev := Event{
		Type: EventMessageNew,
		Peer: &User{ID: 42, FirstName: "Ann", LastName: "Lee", Username: "ann", Phone: "380671234567"},
		Message: &Message{ID: 1234, FromID: 42, Text: "hi", Date: date, ReplyTo: 1200,
			Media: &Media{Type: "document", FileName: "a.pdf", Size: 2048}},
	}
	got := decode[echatIncoming](t, sent(s.encodeEchat(ev)))
	want := echatIncoming{
		Direction: "incoming", Number: "380501112233",
		Sender: echatSender{ID: "42", Name: "Ann Lee", Phone: "380671234567", Username: "@ann"},
		Message: echatMessage{ID: "42_1234", TelegramID: "1234", Datetime: "2026-12-07 10:00:00", Text: "hi",
			Type: "media", FileName: "a.pdf", FileSize: "2048", ReplyTo: "1200"},
	}
	if got != want {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}

	// Sent from the phone: same shape, direction outgoing; edits repeat it.
	ev.Message = &Message{ID: 1235, Outgoing: true, Text: "yo", Date: date}
	if got := decode[echatIncoming](t, sent(s.encodeEchat(ev))); got.Direction != "outgoing" || got.Message.Type != "text" {
		t.Fatalf("outgoing = %+v", got)
	}
	ev.Type = EventMessageEdited
	if got := decode[echatIncoming](t, sent(s.encodeEchat(ev))); got.Message.ID != "42_1235" {
		t.Fatalf("edit must repeat the id, got %+v", got)
	}
}

func TestEncodeEchatSentThroughAPI(t *testing.T) {
	t.Parallel()
	s := echatService(t)
	ev := Event{Type: EventMessageNew, Peer: &User{ID: 42}, ClientMessageID: "crm-uuid",
		Message: &Message{ID: 1236, Outgoing: true, Text: "from crm"}}
	got := decode[echatStatus](t, sent(s.encodeEchat(ev)))
	if got != (echatStatus{MessageID: "crm-uuid", TelegramID: "1236", Number: "380501112233", DeliveryStatus: "1"}) {
		t.Fatalf("status = %+v", got)
	}
	ev.Type = EventMessageEdited
	if _, ok := s.encodeEchat(ev); ok {
		t.Error("edits the client made itself must not echo back")
	}
	for _, typ := range []string{EventMessageReaction, EventMessageDeleted} {
		if _, ok := s.encodeEchat(Event{Type: typ, Peer: &User{ID: 42}, Message: &Message{ID: 1}}); ok {
			t.Errorf("%s has no e-chat counterpart and must be skipped", typ)
		}
	}
}

func TestFlexString(t *testing.T) {
	t.Parallel()
	var v struct{ A, B, C echat.FlexString }
	if err := json.Unmarshal([]byte(`{"A":"x1","B":12345,"C":null}`), &v); err != nil {
		t.Fatal(err)
	}
	if v.A != "x1" || v.B != "12345" || v.C != "" {
		t.Fatalf("got %+v", v)
	}
}

func TestEchatTarget(t *testing.T) {
	t.Parallel()
	s := echatService(t)
	s.clientMsgs.Put("crm-uuid", 77)
	s.msgs.Put(77, msgInfo{peerID: 42})
	tests := []struct {
		id   string
		peer string
		tgID int
		ok   bool
	}{
		{"crm-uuid", "42", 77, true},
		{"42_1234", "42", 1234, true}, // the id incoming webhooks carry
		{"unknown", "", 0, false},
	}
	for _, tt := range tests {
		peer, tgID, ok := s.echatTarget(tt.id)
		if peer != tt.peer || tgID != tt.tgID || ok != tt.ok {
			t.Errorf("echatTarget(%q) = %q, %d, %v", tt.id, peer, tgID, ok)
		}
	}
}

func TestEchatRequests(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	s := echatService(t)
	r := gin.New()
	s.registerEchatRoutes(r, "secret")

	call := func(key, body string) (int, echatResponse) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/echat/telegram/api/SendMessage.php", strings.NewReader(body))
		req.Header.Set("Api", key)
		r.ServeHTTP(w, req)
		var resp echatResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return w.Code, resp
	}
	body := `{"user":{"number":"+380 50 111 22 33"},"message":{"id":"m1","text":"hi"},"receiver":{"phone":"380671234567"}}`

	if code, resp := call("wrong", body); code != http.StatusUnauthorized || resp.Description != echatInvalidAPIKey {
		t.Errorf("wrong key: %d %+v", code, resp)
	}
	// Not connected to Telegram in tests: e-chat's "requires activation" (retryable).
	if _, resp := call("secret", body); resp.Status != "ERROR" || resp.Description != echatNeedActivation {
		t.Errorf("not connected: %+v", resp)
	}
	if _, resp := call("secret", `{bad json`); resp.Status != "ERROR" || !strings.HasPrefix(resp.Description, "Invalid request") {
		t.Errorf("bad json: %+v", resp)
	}
}

func TestLinkSendsBeforeDispatch(t *testing.T) {
	t.Parallel()
	s := echatService(t)
	s.pendingSends.Store(int64(99), "crm-uuid")
	s.linkSends(&tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateMessageID{ID: 555, RandomID: 99},
		&tg.UpdateNewMessage{Message: &tg.Message{ID: 555}},
	}})
	if id, ok := s.clientMsgs.Get("crm-uuid"); !ok || id != 555 {
		t.Fatalf("client ID not linked: %d %v", id, ok)
	}
	if info, _ := s.msgs.Get(555); info.clientID != "crm-uuid" {
		t.Fatalf("message not tagged with client ID: %+v", info)
	}
	if _, pending := s.pendingSends.Load(int64(99)); pending {
		t.Error("pending send not cleared")
	}
	// The new-message event then carries the client ID, so e-chat clients get
	// a delivery status rather than an echo.
	ch := subscribe(t, s, "*", 0)
	_ = s.onNewMessage(context.Background(), tg.Entities{}, &tg.UpdateNewMessage{Message: msgFrom(555, 42, "x", 0)})
	if evs := events(ch); len(evs) != 1 || evs[0].ClientMessageID != "crm-uuid" {
		t.Fatalf("events = %+v", evs)
	}
}
