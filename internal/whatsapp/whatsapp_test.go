package whatsapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/remotefile"
	"github.com/gin-gonic/gin"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const selfPhone = "380500000001"

// fakeNet stands in for WhatsApp's servers.
type fakeNet struct {
	mu      sync.Mutex
	sent    []*waE2E.Message
	to      []types.JID
	lookups int
	notOnWA map[string]bool // "+phone" → not registered
	sendErr error
}

func (f *fakeNet) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return whatsmeow.SendResponse{}, f.sendErr
	}
	f.sent, f.to = append(f.sent, msg), append(f.to, to)
	return whatsmeow.SendResponse{Timestamp: time.Unix(1_700_000_000, 0)}, nil
}

func (f *fakeNet) IsOnWhatsApp(_ context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	p := phones[0]
	return []types.IsOnWhatsAppResponse{{Query: p, IsIn: !f.notOnWA[p], JID: types.NewJID(strings.TrimPrefix(p, "+"), types.DefaultUserServer)}}, nil
}

func (f *fakeNet) Upload(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return whatsmeow.UploadResponse{URL: "https://mmg.example/x", DirectPath: "/v/t62/x", MediaKey: bytes.Repeat([]byte{1}, 32),
		FileSHA256: bytes.Repeat([]byte{2}, 32), FileEncSHA256: bytes.Repeat([]byte{3}, 32)}, nil
}

func (f *fakeNet) DownloadMediaWithPath(context.Context, string, []byte, []byte, []byte, whatsmeow.MediaType, string, bool) ([]byte, error) {
	return []byte("file bytes"), nil
}

func (f *fakeNet) sends() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// newTestService is a logged-in service whose client never connects.
func newTestService(t *testing.T) (*Service, *fakeNet) {
	t.Helper()
	ctx := context.Background()
	container, err := sqlstore.New(ctx, "sqlite", "file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared&_pragma=foreign_keys(1)", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = container.Close() })
	s := New(Config{
		PublicURL: "https://msg.example.com", MediaSecret: "test-secret",
		Limits: Limits{SendInterval: time.Millisecond, SendBurst: 100, PeerInterval: time.Millisecond,
			LookupInterval: time.Millisecond, LookupBurst: 100, MaxQueueWait: time.Second},
	}, slog.New(slog.DiscardHandler))
	s.hub.RetryBase = time.Millisecond
	t.Cleanup(s.hub.Close)
	dev := container.NewDevice()
	dev.ID = &types.JID{User: selfPhone, Device: 7, Server: types.DefaultUserServer}
	dev.PushName = "Shop"
	dev.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{0}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := container.PutDevice(ctx, dev); err != nil { // as a QR login does
		t.Fatal(err)
	}
	net := &fakeNet{notOnWA: map[string]bool{}}
	s.mu.Lock()
	s.container = container
	s.newClientLocked(dev)
	s.net, s.state = net, StateAuthorized
	s.mu.Unlock()
	close(s.ready)
	return s, net
}

// collect subscribes a webhook in format and returns the bodies it receives.
func collect(t *testing.T, s *Service, peer, format string) <-chan []byte {
	t.Helper()
	bodies := make(chan []byte, 32)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- b
	}))
	t.Cleanup(srv.Close)
	if _, err := s.Subscribe(context.Background(), srv.URL, peer, format); err != nil {
		t.Fatal(err)
	}
	return bodies
}

func next[T any](t *testing.T, ch <-chan []byte) T {
	t.Helper()
	var v T
	select {
	case b := <-ch:
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no webhook")
	}
	return v
}

func none(t *testing.T, ch <-chan []byte) {
	t.Helper()
	select {
	case b := <-ch:
		t.Fatalf("unexpected webhook %s", b)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestParsePeer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, phone, jid string
		err            bool
	}{
		{"+380 50 123-45-67", "380501234567", "", false},
		{"380501234567", "380501234567", "", false},
		{"380501234567@s.whatsapp.net", "", "380501234567@s.whatsapp.net", false},
		{"380501234567:12@s.whatsapp.net", "", "380501234567@s.whatsapp.net", false},
		{"123456789012345@lid", "", "123456789012345@lid", false},
		{"120363000000@g.us", "", "", true}, // groups are not supported
		{"@durov", "", "", true},
		{"12", "", "", true},
	}
	for _, tt := range tests {
		phone, jid, err := parsePeer(tt.in)
		if (err != nil) != tt.err || phone != tt.phone || (!jid.IsEmpty() && jid.String() != tt.jid) {
			t.Errorf("parsePeer(%q) = %q %v %v", tt.in, phone, jid, err)
		}
	}
}

func TestMediaRefSealing(t *testing.T) {
	t.Parallel()
	s := New(Config{MediaSecret: "a"}, slog.New(slog.DiscardHandler))
	ref := mediaRef{kind: whatsmeow.MediaDocument, path: "/v/t62.7119-24/abc?ccb=11", key: []byte{1, 2},
		sha: []byte{3}, encSHA: []byte{4, 5, 6}, mime: "application/pdf"}
	tok := s.sealMedia(ref)
	got, err := s.openMedia(tok)
	if err != nil || got.path != ref.path || got.kind != ref.kind || got.mime != ref.mime || !bytes.Equal(got.encSHA, ref.encSHA) {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	other := New(Config{MediaSecret: "b"}, slog.New(slog.DiscardHandler))
	if _, err := other.openMedia(tok); err == nil {
		t.Error("another secret must not open the token")
	}
	if _, err := s.openMedia(tok[:len(tok)-2] + "AA"); err == nil {
		t.Error("a tampered token must not open")
	}
}

func TestIncomingEvents(t *testing.T) {
	t.Parallel()
	s, _ := newTestService(t)
	bodies := collect(t, s, "*", FormatNative)
	peer := types.NewJID("380671112233", types.DefaultUserServer)
	info := func(id string, fromMe bool) types.MessageInfo {
		return types.MessageInfo{ID: id, PushName: "Olena", Timestamp: time.Unix(1_700_000_100, 0),
			MessageSource: types.MessageSource{Chat: peer, Sender: peer, IsFromMe: fromMe}}
	}

	s.onEvent(&events.Message{Info: info("A1", false), Message: &waE2E.Message{Conversation: new("hello")}})
	ev := next[Event](t, bodies)
	if ev.Type != EventMessageNew || ev.Message.Text != "hello" || ev.Peer.Phone != "380671112233" || ev.Peer.Name != "Olena" || ev.Message.Outgoing {
		t.Fatalf("new: %+v %+v", ev, ev.Message)
	}

	doc := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: new("invoice.pdf"), Mimetype: new("application/pdf"),
		FileLength: new(uint64(2048)), DirectPath: new("/v/t62/doc"), MediaKey: []byte{1}, Caption: new("your invoice")}}
	s.onEvent(&events.Message{Info: info("A2", true), Message: doc})
	ev = next[Event](t, bodies)
	md := ev.Message.Media
	if md == nil || md.Type != "document" || md.Size != 2048 || ev.Message.Text != "your invoice" || !ev.Message.Outgoing ||
		!strings.HasPrefix(md.URL, "https://msg.example.com/whatsapp/media/") || !strings.HasSuffix(md.URL, "/invoice.pdf") {
		t.Fatalf("document: %+v %+v", ev.Message, md)
	}

	key := &waCommon.MessageKey{ID: new("A1")}
	s.onEvent(&events.Message{Info: info("E1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: key, EditedMessage: &waE2E.Message{Conversation: new("hello!")}}}})
	if ev = next[Event](t, bodies); ev.Type != EventMessageEdited || ev.Message.ID != "A1" || ev.Message.Text != "hello!" || ev.Message.EditedAt == nil {
		t.Fatalf("edit: %+v %+v", ev, ev.Message)
	}
	s.onEvent(&events.Message{Info: info("R1", false), Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key, Text: new("👍")}}})
	if ev = next[Event](t, bodies); ev.Type != EventMessageReaction || ev.Reaction.MessageID != "A1" || ev.Reaction.Emoji != "👍" {
		t.Fatalf("reaction: %+v", ev)
	}
	s.onEvent(&events.Message{Info: info("D1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: key}}})
	if ev = next[Event](t, bodies); ev.Type != EventMessageDeleted || len(ev.MessageIDs) != 1 || ev.MessageIDs[0] != "A1" {
		t.Fatalf("delete: %+v", ev)
	}

	// A LID-addressed chat takes the number from the alternate address.
	lid := types.NewJID("99887766554433", types.HiddenUserServer)
	li := info("L1", false)
	li.Chat, li.Sender, li.SenderAlt = lid, lid, peer
	s.onEvent(&events.Message{Info: li, Message: &waE2E.Message{Conversation: new("via lid")}})
	if ev = next[Event](t, bodies); ev.Peer.Phone != "380671112233" || ev.Peer.JID != lid.String() {
		t.Fatalf("lid peer: %+v", ev.Peer)
	}

	// Not forwarded: groups, status updates, device housekeeping.
	group := info("G1", false)
	group.Chat, group.IsGroup = types.NewJID("120363000000", types.GroupServer), true
	s.onEvent(&events.Message{Info: group, Message: &waE2E.Message{Conversation: new("group")}})
	status := info("S1", false)
	status.Chat = types.StatusBroadcastJID
	s.onEvent(&events.Message{Info: status, Message: &waE2E.Message{Conversation: new("status")}})
	s.onEvent(&events.Message{Info: info("P1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_HISTORY_SYNC_NOTIFICATION.Enum()}}})
	none(t, bodies)
}

func TestSendResolvesOnceAndPublishes(t *testing.T) {
	t.Parallel()
	s, net := newTestService(t)
	bodies := collect(t, s, "+380671112233", FormatNative)
	ctx := context.Background()

	id, err := s.Send(ctx, "+380671112233", "hi", SendOptions{ClientID: "crm-1"})
	if err != nil || id == "" {
		t.Fatalf("send: %q %v", id, err)
	}
	if _, err := s.Send(ctx, "380671112233", "again", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if net.lookups != 1 || net.sends() != 2 || net.to[0].String() != "380671112233@s.whatsapp.net" {
		t.Fatalf("lookups %d, sends %d, to %v", net.lookups, net.sends(), net.to)
	}
	if ev := next[Event](t, bodies); ev.Type != EventMessageNew || ev.ClientMessageID != "crm-1" || !ev.Message.Outgoing || ev.Message.ID != id {
		t.Fatalf("sent event: %+v", ev)
	}

	net.notOnWA["+380000000000"] = true
	if _, err := s.Send(ctx, "+380000000000", "hi", SendOptions{}); !errors.Is(err, ErrNotOnWhatsApp) {
		t.Fatalf("not on WhatsApp: %v", err)
	}
	if _, err := s.Send(ctx, "+380671112233", "  ", SendOptions{}); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("empty: %v", err)
	}

	// Edit and delete find the chat from the message ID alone.
	if err := s.Edit(ctx, "", id, "hi!"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "", id); err != nil {
		t.Fatal(err)
	}
	last := net.sent[len(net.sent)-1].GetProtocolMessage()
	if last.GetType() != waE2E.ProtocolMessage_REVOKE || last.GetKey().GetID() != id || !last.GetKey().GetFromMe() {
		t.Fatalf("revoke: %+v", last)
	}
	if err := s.Delete(ctx, "", id); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestFileMessageKinds(t *testing.T) {
	t.Parallel()
	s, net := newTestService(t)
	tests := []struct {
		mime, caption string
		check         func(*waE2E.Message) bool
	}{
		{"image/jpeg", "look", func(m *waE2E.Message) bool { return m.GetImageMessage().GetCaption() == "look" }},
		{"video/mp4", "", func(m *waE2E.Message) bool { return m.GetVideoMessage() != nil }},
		{"audio/ogg", "", func(m *waE2E.Message) bool { return m.GetAudioMessage() != nil }},
		{"audio/ogg", "with caption", func(m *waE2E.Message) bool { return m.GetDocumentMessage().GetCaption() == "with caption" }},
		{"application/pdf", "", func(m *waE2E.Message) bool { return m.GetDocumentMessage().GetFileName() == "report.pdf" }},
		{"text/csv", "", func(m *waE2E.Message) bool { return m.GetDocumentMessage().GetFileName() == "report.csv" }},
	}
	for _, tt := range tests {
		name := "report"
		if tt.mime == "application/pdf" {
			name = "report.pdf"
		}
		m, err := s.fileMessage(context.Background(), net, fileOf(name, tt.mime), tt.caption)
		if err != nil || !tt.check(m) {
			t.Errorf("%s %q: %v %v", tt.mime, tt.caption, m, err)
		}
	}
}

func TestEchatAPI(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	s, net := newTestService(t)
	bodies := collect(t, s, "*", FormatEchat)
	r := gin.New()
	s.registerEchatRoutes(r, "key")

	call := func(method, path, key string, body any) echatResponse {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Api-Key", key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var resp echatResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp
	}
	send := func(id, to string) echatResponse {
		return call("POST", "/echat/whatsapp/v1/messages/send", "key", map[string]any{
			"number": selfPhone, "message": map[string]any{"id": id, "text": "Ваше замовлення готове"},
			"contact": map[string]any{"number": to}})
	}

	if r := call("POST", "/echat/whatsapp/v1/messages/send", "wrong", map[string]any{}); r.Status != "ERROR" || r.Description != "Invalid API key" {
		t.Fatalf("bad key: %+v", r)
	}
	if r := call("POST", "/echat/whatsapp/v1/messages/send", "key", map[string]any{"number": "380000000000",
		"message": map[string]any{"id": "x", "text": "t"}, "contact": map[string]any{"number": "380671112233"}}); r.Description != "Invalid user number" {
		t.Fatalf("other number: %+v", r)
	}

	if r := send("crm-uuid-1", "380671112233"); r.Status != "SUCCESS" || r.MessageID != "crm-uuid-1" {
		t.Fatalf("send: %+v", r)
	}
	st := next[echatStatus](t, bodies)
	if st.Event != "outgoing_message_status" || st.MessageID != "crm-uuid-1" || st.Status != "1" || st.Messenger != "whatsapp" {
		t.Fatalf("status: %+v", st)
	}
	if r := send("crm-uuid-1", "380671112233"); r.Status != "SUCCESS" || net.sends() != 1 {
		t.Fatalf("retry must not resend: %+v, sends %d", r, net.sends())
	}

	net.notOnWA["+380000000009"] = true
	send("crm-uuid-2", "380000000009")
	if st := next[echatStatus](t, bodies); st.MessageID != "crm-uuid-2" || st.Status != "2" {
		t.Fatalf("not on WhatsApp: %+v", st)
	}

	if r := call("PUT", "/echat/whatsapp/v1/messages/edit/crm-uuid-1", "key", map[string]any{"number": selfPhone, "text": "edited"}); r.Status != "SUCCESS" {
		t.Fatalf("edit: %+v", r)
	}
	if st := next[echatStatus](t, bodies); st.Event != "edited_message_status" || st.MessageID != "crm-uuid-1" || st.Status != "1" {
		t.Fatalf("edit status: %+v", st)
	}
	if r := call("DELETE", "/echat/whatsapp/v1/messages/delete/crm-uuid-1", "key", map[string]any{"number": selfPhone}); r.Status != "SUCCESS" {
		t.Fatalf("delete: %+v", r)
	}
	if st := next[echatStatus](t, bodies); st.Event != "deleted_message_status" || st.Status != "1" {
		t.Fatalf("delete status: %+v", st)
	}
	if r := call("PUT", "/echat/whatsapp/v1/messages/edit/unknown", "key", map[string]any{"number": selfPhone, "text": "x"}); r.Description != "Message not found" {
		t.Fatalf("unknown: %+v", r)
	}

	// An incoming message in e-chat's shape.
	peer := types.NewJID("380671112233", types.DefaultUserServer)
	s.onEvent(&events.Message{
		Info: types.MessageInfo{ID: "3EB0ABC", PushName: "Olena", Timestamp: time.Unix(1_700_000_200, 0),
			MessageSource: types.MessageSource{Chat: peer, Sender: peer}},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: new("photo of the parcel"), Mimetype: new("image/jpeg"),
			DirectPath: new("/v/t62/img"), MediaKey: []byte{1}}},
	})
	in := next[echatIncoming](t, bodies)
	if in.Event != "incoming_message" || in.Direction != "incoming" || in.Number != selfPhone || in.Message.MessageID != "3EB0ABC" ||
		in.Message.Type != "image" || in.Message.Text != "photo of the parcel" || in.Message.Timestamp != "1700000200" ||
		!strings.HasSuffix(in.Message.File, ".jpg") || in.Contact.Number != "380671112233" || in.Contact.Name != "Olena" {
		t.Fatalf("incoming: %+v", in)
	}
}

func TestPacerRefusesLongQueue(t *testing.T) {
	t.Parallel()
	p := newPacer(Limits{SendInterval: time.Second, SendBurst: 2, PeerInterval: time.Millisecond, MaxQueueWait: 2 * time.Second})
	p.sleep = func(context.Context, time.Duration) error { return nil } // the clock stands still
	sent := 0
	var err error
	for i := range 10 {
		if err = p.send(context.Background(), string(rune('a'+i))); err != nil {
			break
		}
		sent++
	}
	if !errors.Is(err, ErrBusy) || sent != 4 { // burst of 2, then 2 s of queue at 1/s
		t.Fatalf("sent %d then %v", sent, err)
	}
}

func fileOf(name, mime string) remotefile.File {
	return remotefile.File{Name: name, Mime: mime, Data: []byte("data")}
}
