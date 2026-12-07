package telegram

import (
	"context"
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
)

// Webhook event types besides EventMessageNew.
const (
	EventMessageEdited   = "message.edited"   // text or media changed; carries the full message
	EventMessageDeleted  = "message.deleted"  // carries message_ids
	EventMessageReaction = "message.reaction" // carries reaction: the full reaction list after the change
)

// Reaction is one reaction on a message with how many people chose it.
type Reaction struct {
	// Emoji is the emoji itself, "custom:<document id>" for a custom emoji,
	// or "paid" for a paid (star) reaction.
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
	Mine  bool   `json:"mine,omitempty"` // chosen by this account
}

// ReactionChange is the payload of a message.reaction event.
type ReactionChange struct {
	MessageID int        `json:"message_id"`
	Reactions []Reaction `json:"reactions"` // empty when the last reaction was removed
}

func reactionEmoji(r tg.ReactionClass) string {
	switch r := r.(type) {
	case *tg.ReactionEmoji:
		return r.Emoticon
	case *tg.ReactionCustomEmoji:
		return "custom:" + strconv.FormatInt(r.DocumentID, 10)
	case *tg.ReactionPaid:
		return "paid"
	default:
		return ""
	}
}

// newReactions never returns nil, so an emptied list is sent as [].
func newReactions(r tg.MessageReactions) []Reaction {
	out := []Reaction{}
	for _, rc := range r.Results {
		if e := reactionEmoji(rc.Reaction); e != "" {
			out = append(out, Reaction{Emoji: e, Count: rc.Count, Mine: rc.ChosenOrder > 0})
		}
	}
	return out
}

// reactionsKey renders reactions for change detection.
func reactionsKey(rs []Reaction) string {
	var b strings.Builder
	for _, r := range rs {
		b.WriteString(r.Emoji + ":" + strconv.Itoa(r.Count) + ":" + strconv.FormatBool(r.Mine) + ";")
	}
	return b.String()
}

// privatePeer returns the user of a private chat, or false for groups,
// channels and the Telegram service chat.
func privatePeer(p tg.PeerClass) (int64, bool) {
	u, ok := p.(*tg.PeerUser)
	if !ok || u.UserID == serviceUserID {
		return 0, false
	}
	return u.UserID, true
}

func (s *Service) rememberUsers(e tg.Entities) {
	for _, u := range e.Users {
		s.rememberUser(u)
	}
}

// recentEdit is how old an edit date may be for an uncached message to count
// as a fresh edit rather than a reaction change on an old edited message.
const recentEdit = 2 * time.Minute

// contentHash fingerprints what an edit can change, without keeping content.
func contentHash(m Message) uint64 {
	h := fnv.New64a()
	h.Write([]byte(m.Text))
	if m.Media != nil {
		h.Write([]byte{0})
		h.Write([]byte(m.Media.Type + "\x00" + m.Media.FileName + "\x00" + strconv.FormatInt(m.Media.Size, 10)))
	}
	return h.Sum64()
}

// onEditMessage handles edits and, in private chats, reaction changes: both
// arrive as an edited message, and a reaction change may bump edit_date too.
// For a cached message the content hash and reactions say what changed; for
// an uncached one, a fresh, visible edit date means an edit (Telegram marks
// the edit date it sets for a reaction change as hidden), anything else a
// reaction.
func (s *Service) onEditMessage(_ context.Context, e tg.Entities, u *tg.UpdateEditMessage) error {
	m, ok := u.Message.(*tg.Message)
	if !ok {
		return nil
	}
	peerID, ok := privatePeer(m.PeerID)
	if !ok {
		return nil
	}
	s.rememberUsers(e)

	prev, known := s.msgs.Get(m.ID)
	msg := s.newMessage(m, peerID) // also updates the cache
	editDate, _ := m.GetEditDate()

	edited := contentHash(msg) != prev.content
	if !known {
		edited = editDate != 0 && !m.EditHide && time.Since(time.Unix(int64(editDate), 0)) < recentEdit
	}
	reacted := reactionsKey(msg.Reactions) != prev.reactions
	if !known {
		reacted = !edited
	}

	peer := s.knownUser(peerID)
	if edited {
		s.hub.Publish(peerID, Event{Type: EventMessageEdited, Peer: peer, Message: &msg, ClientMessageID: prev.clientID})
	}
	if reacted {
		s.hub.Publish(peerID, Event{Type: EventMessageReaction, Peer: peer, Message: &msg,
			Reaction: &ReactionChange{MessageID: m.ID, Reactions: nonNil(msg.Reactions)}})
	}
	return nil
}

// onMessageReactions handles the separate reaction update Telegram sends in
// some cases; the cache drops it when onEditMessage already reported it.
func (s *Service) onMessageReactions(_ context.Context, e tg.Entities, u *tg.UpdateMessageReactions) error {
	peerID, ok := privatePeer(u.Peer)
	if !ok {
		return nil
	}
	s.rememberUsers(e)
	rs := newReactions(u.Reactions)
	key := reactionsKey(rs)
	prev, known := s.msgs.Get(u.MsgID)
	if known && prev.reactions == key {
		return nil
	}
	prev.peerID, prev.reactions = peerID, key
	s.msgs.Put(u.MsgID, prev)
	s.hub.Publish(peerID, Event{Type: EventMessageReaction, Peer: s.knownUser(peerID),
		Reaction: &ReactionChange{MessageID: u.MsgID, Reactions: rs}})
	return nil
}

// onDeleteMessages routes deletions by the cache. Telegram gives only IDs;
// IDs not in the cache (older messages, or basic-group messages, which share
// the ID space) go to all-chats subscribers only, without a peer.
func (s *Service) onDeleteMessages(_ context.Context, _ tg.Entities, u *tg.UpdateDeleteMessages) error {
	byPeer := map[int64][]int{}
	for _, id := range u.Messages {
		info, ok := s.msgs.Get(id)
		if ok && info.deleted {
			continue // deleted through this API; already published by Delete
		}
		s.msgs.Remove(id)
		byPeer[info.peerID] = append(byPeer[info.peerID], id) // peerID 0 when unknown
	}
	for peerID, ids := range byPeer {
		ev := Event{Type: EventMessageDeleted, MessageIDs: ids}
		if peerID != 0 {
			ev.Peer = s.knownUser(peerID)
		}
		s.hub.Publish(peerID, ev) // peerID 0 reaches only all-chats subscribers
	}
	return nil
}

func nonNil(rs []Reaction) []Reaction {
	if rs == nil {
		return []Reaction{}
	}
	return rs
}
