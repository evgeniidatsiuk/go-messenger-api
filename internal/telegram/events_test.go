package telegram

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func newTestService(t *testing.T) *Service {
	t.Helper()
	s := New(Config{AppID: 1, AppHash: "x", SessionPath: t.TempDir() + "/s.json"}, slog.New(slog.DiscardHandler))
	s.hub.RetryBase = time.Millisecond
	t.Cleanup(s.hub.Close)
	return s
}

// subscribe returns a channel of the events delivered to a new subscription.
func subscribe(t *testing.T, s *Service, peer string, peerID int64) <-chan Event {
	t.Helper()
	ch := make(chan Event, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var ev Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Error(err)
		}
		ch <- ev
	}))
	t.Cleanup(srv.Close)
	if _, err := s.hub.Subscribe(srv.URL, peer, peerID, FormatNative, encodeNative); err != nil {
		t.Fatal(err)
	}
	return ch
}

// events collects what arrives on ch within a short window.
func events(ch <-chan Event) []Event {
	var out []Event
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		case <-time.After(100 * time.Millisecond):
			return out
		}
	}
}

func types(evs []Event) []string {
	out := []string{}
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

func msgFrom(id int, peer int64, text string, editDate int, reactions ...tg.ReactionCount) *tg.Message {
	m := &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: peer}, Message: text, Date: int(time.Now().Unix())}
	if editDate != 0 {
		m.SetEditDate(editDate)
	}
	if reactions != nil {
		m.SetReactions(tg.MessageReactions{Results: reactions})
	}
	return m
}

func thumbsUp(count int, mine bool) tg.ReactionCount {
	rc := tg.ReactionCount{Reaction: &tg.ReactionEmoji{Emoticon: "👍"}, Count: count}
	if mine {
		rc.ChosenOrder = 1
	}
	return rc
}

func TestEditAndReactionEvents(t *testing.T) {
	t.Parallel()
	ctx, now := context.Background(), int(time.Now().Unix())
	s := newTestService(t)
	ch := subscribe(t, s, "42", 42)

	_ = s.onNewMessage(ctx, tg.Entities{}, &tg.UpdateNewMessage{Message: msgFrom(10, 42, "hi", 0)})
	_ = s.onEditMessage(ctx, tg.Entities{}, &tg.UpdateEditMessage{Message: msgFrom(10, 42, "hi!", now)})
	// Telegram bumps edit_date on reaction changes too; that is not an edit.
	_ = s.onEditMessage(ctx, tg.Entities{}, &tg.UpdateEditMessage{Message: msgFrom(10, 42, "hi!", now+5, thumbsUp(1, true))})
	// The same reaction reported again by the separate update must not repeat.
	_ = s.onMessageReactions(ctx, tg.Entities{}, &tg.UpdateMessageReactions{
		Peer: &tg.PeerUser{UserID: 42}, MsgID: 10, Reactions: tg.MessageReactions{Results: []tg.ReactionCount{thumbsUp(1, true)}}})
	// Removing the reaction.
	_ = s.onEditMessage(ctx, tg.Entities{}, &tg.UpdateEditMessage{Message: msgFrom(10, 42, "hi!", now+10)})

	evs := events(ch)
	want := []string{EventMessageNew, EventMessageEdited, EventMessageReaction, EventMessageReaction}
	if got := types(evs); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if evs[1].Message.Text != "hi!" || evs[1].Message.EditedAt == nil {
		t.Errorf("edited event = %+v", evs[1].Message)
	}
	if r := evs[2].Reaction; r.MessageID != 10 || len(r.Reactions) != 1 || r.Reactions[0] != (Reaction{Emoji: "👍", Count: 1, Mine: true}) {
		t.Errorf("reaction event = %+v", r)
	}
	if r := evs[3].Reaction; r == nil || len(r.Reactions) != 0 {
		t.Errorf("removal must carry an empty list, got %+v", r)
	}
}

func TestEditOfUncachedMessage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestService(t)
	ch := subscribe(t, s, "*", 0)

	// Fresh edit date: an edit. Old edit date: a reaction on an old edited
	// message. Fresh but hidden edit date: how Telegram reports a reaction.
	_ = s.onEditMessage(ctx, tg.Entities{}, &tg.UpdateEditMessage{Message: msgFrom(1, 42, "x", int(time.Now().Unix()))})
	_ = s.onEditMessage(ctx, tg.Entities{}, &tg.UpdateEditMessage{Message: msgFrom(2, 42, "y", int(time.Now().Add(-time.Hour).Unix()), thumbsUp(1, false))})
	hidden := msgFrom(3, 42, "", int(time.Now().Unix()), thumbsUp(1, true))
	hidden.EditHide = true
	_ = s.onEditMessage(ctx, tg.Entities{}, &tg.UpdateEditMessage{Message: hidden})

	got := types(events(ch))
	if len(got) != 3 || got[0] != EventMessageEdited || got[1] != EventMessageReaction || got[2] != EventMessageReaction {
		t.Fatalf("events = %v", got)
	}
}

func TestDeleteRouting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestService(t)
	one := subscribe(t, s, "42", 42)
	all := subscribe(t, s, "*", 0)

	_ = s.onNewMessage(ctx, tg.Entities{}, &tg.UpdateNewMessage{Message: msgFrom(10, 42, "hi", 0)})
	_ = s.onDeleteMessages(ctx, tg.Entities{}, &tg.UpdateDeleteMessages{Messages: []int{10, 999}})

	gotOne, gotAll := events(one), events(all)
	if len(gotOne) != 2 || gotOne[1].Type != EventMessageDeleted || gotOne[1].Peer.ID != 42 || gotOne[1].MessageIDs[0] != 10 {
		t.Fatalf("peer subscriber got %+v", gotOne)
	}
	// The all-chats subscriber gets the new message, the known deletion with
	// its peer, and the unknown ID without one, in either order.
	var known, unknown bool
	for _, e := range gotAll[1:] {
		switch {
		case e.Peer != nil && e.Peer.ID == 42 && e.MessageIDs[0] == 10:
			known = true
		case e.Peer == nil && e.MessageIDs[0] == 999:
			unknown = true
		}
	}
	if len(gotAll) != 3 || !known || !unknown {
		t.Fatalf("all-chats subscriber got %+v", gotAll)
	}
}

func TestDeletedThroughAPIIsNotRepeated(t *testing.T) {
	t.Parallel()
	s := newTestService(t)
	ch := subscribe(t, s, "*", 0)
	s.msgs.Put(10, msgInfo{peerID: 42, deleted: true}) // as Delete leaves it
	_ = s.onDeleteMessages(context.Background(), tg.Entities{}, &tg.UpdateDeleteMessages{Messages: []int{10}})
	if got := events(ch); len(got) != 0 {
		t.Fatalf("got %+v, want nothing", got)
	}
}

func TestMsgCacheEvicts(t *testing.T) {
	t.Parallel()
	c := newMsgCache(2)
	c.Put(1, msgInfo{peerID: 1})
	c.Put(2, msgInfo{peerID: 2})
	c.Get(1) // 1 is now more recent than 2
	c.Put(3, msgInfo{peerID: 3})
	if _, ok := c.Get(2); ok {
		t.Error("least recently used entry was not evicted")
	}
	if _, ok := c.Get(1); !ok {
		t.Error("recently used entry was evicted")
	}
}

func TestSavedMessagesAreOutgoing(t *testing.T) {
	t.Parallel()
	s := newTestService(t)
	s.self = &User{ID: 7}
	if m := s.newMessage(msgFrom(1, 7, "note", 0), 7); !m.Outgoing || m.FromID != 7 {
		t.Errorf("saved message = %+v, want outgoing from 7", m)
	}
	if m := s.newMessage(msgFrom(2, 42, "hi", 0), 42); m.Outgoing || m.FromID != 42 {
		t.Errorf("incoming message = %+v, want incoming from 42", m)
	}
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
