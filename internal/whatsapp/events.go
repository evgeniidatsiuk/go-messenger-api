package whatsapp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/webhook"
)

// Event types, the same names as the Telegram API's.
const (
	EventMessageNew      = "message.new"
	EventMessageEdited   = "message.edited"
	EventMessageDeleted  = "message.deleted"
	EventMessageReaction = "message.reaction"
	// EventMessageStatus reports the outcome of a send, edit or delete that
	// was accepted before it was carried out (the e-chat API works that way).
	EventMessageStatus = "message.status"
)

// Contact is the other side of a chat, or the account itself.
type Contact struct {
	JID   string `json:"jid"`
	Phone string `json:"phone,omitempty"` // digits, no "+"; empty if WhatsApp hides it
	Name  string `json:"name,omitempty"`  // contact name or the push name they chose
}

// Message is a message in a direct chat.
type Message struct {
	ID       string     `json:"id"`
	Outgoing bool       `json:"outgoing"`
	Text     string     `json:"text"` // for media, the caption
	Date     time.Time  `json:"date"`
	Media    *Media     `json:"media,omitempty"`
	ReplyTo  string     `json:"reply_to,omitempty"` // ID of the quoted message
	EditedAt *time.Time `json:"edited_at,omitempty"`
}

// Reaction is a reaction set on a message ("" emoji: removed).
type Reaction struct {
	MessageID string `json:"message_id"`
	Emoji     string `json:"emoji"`
	Outgoing  bool   `json:"outgoing"` // you reacted
}

// Delivery is the outcome of an accepted request, by e-chat status code:
// 1 delivered, 2 the number is not on WhatsApp, 3 send error, 4 blocked or
// rate limited; retry later.
type Delivery struct {
	Action      string `json:"action"` // send, edit or delete
	Code        int    `json:"code"`
	Description string `json:"description,omitempty"`
}

// Event is the JSON body POSTed to a native webhook.
type Event struct {
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	SubscriptionID  string    `json:"subscription_id"`
	Peer            *Contact  `json:"peer,omitempty"`
	ClientMessageID string    `json:"client_message_id,omitempty"`
	Message         *Message  `json:"message,omitempty"`
	Reaction        *Reaction `json:"reaction,omitempty"`
	MessageIDs      []string  `json:"message_ids,omitempty"`
	Delivery        *Delivery `json:"delivery,omitempty"`
}

// Stamp implements webhook.Stamper.
func (e Event) Stamp(id, subscriptionID string) Event {
	e.ID, e.SubscriptionID = id, subscriptionID
	return e
}

// Webhooks are keyed by the peer's phone digits ("" reaches all-chats
// subscribers only).
type (
	Hub          = webhook.Hub[string, Event]
	Subscription = webhook.Subscription[string]
)

var (
	ErrSubscriptionNotFound = webhook.ErrSubscriptionNotFound
	ErrTooManySubscriptions = webhook.ErrTooManySubscriptions
	ErrInvalidWebhookURL    = webhook.ErrInvalidWebhookURL
)

func NewHub(log *slog.Logger) *Hub { return webhook.NewHub[string, Event](log) }

// Webhook formats.
const (
	FormatNative = "native"
	FormatEchat  = "echat"
)

func encodeNative(ev Event) ([]byte, bool) {
	b, err := json.Marshal(ev)
	return b, err == nil
}

// Subscribe registers a webhook for one peer (phone number or JID), or for
// every direct chat when peer is empty or "*".
func (s *Service) Subscribe(ctx context.Context, url, peer, format string) (Subscription, error) {
	encode := encodeNative
	switch format {
	case "", FormatNative:
		format = FormatNative
	case FormatEchat:
		encode = s.encodeEchat
	default:
		return Subscription{}, fmt.Errorf("%w: unknown format %q", ErrInvalidWebhookURL, format)
	}
	if webhook.IsAllPeers(peer) {
		return s.hub.Subscribe(url, "*", "", format, encode)
	}
	key, err := peerKeyOf(peer)
	if err != nil {
		return Subscription{}, err
	}
	return s.hub.Subscribe(url, peer, key, format, encode)
}

func (s *Service) Unsubscribe(id string) error   { return s.hub.Unsubscribe(id) }
func (s *Service) Subscriptions() []Subscription { return s.hub.List() }

// ---- incoming events ----

// onMessage turns a message event into a webhook event. Only direct chats
// are forwarded: groups, status updates, channels and broadcasts are not.
func (s *Service) onMessage(e *events.Message) {
	chat := e.Info.Chat
	if e.Info.IsGroup || chat.Server == types.BroadcastServer || chat.Server == types.NewsletterServer {
		return
	}
	peer := s.contactOf(chat, e.Info)
	key := keyOf(peer)
	m := e.Message

	if pm := m.GetProtocolMessage(); pm != nil {
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			id := pm.GetKey().GetID()
			s.msgs.Remove(id)
			s.hub.Publish(key, Event{Type: EventMessageDeleted, Peer: peer, MessageIDs: []string{id}})
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			id := pm.GetKey().GetID()
			msg := newMessage(pm.GetEditedMessage(), id, pm.GetKey().GetFromMe(), e.Info.Timestamp)
			edited := e.Info.Timestamp
			msg.EditedAt = &edited
			s.attachMediaURL(msg, pm.GetEditedMessage())
			info, _ := s.msgs.Get(id)
			s.hub.Publish(key, Event{Type: EventMessageEdited, Peer: peer, Message: msg, ClientMessageID: info.clientID})
		}
		return // other protocol messages are device housekeeping
	}
	if r := m.GetReactionMessage(); r != nil {
		s.hub.Publish(key, Event{Type: EventMessageReaction, Peer: peer, Reaction: &Reaction{
			MessageID: r.GetKey().GetID(), Emoji: r.GetText(), Outgoing: e.Info.IsFromMe,
		}})
		return
	}

	msg := newMessage(m, e.Info.ID, e.Info.IsFromMe, e.Info.Timestamp)
	if msg.Text == "" && msg.Media == nil {
		return // nothing a client can show (key distribution, call logs, …)
	}
	s.attachMediaURL(msg, m)
	s.msgs.Put(msg.ID, msgInfo{chat: chat.ToNonAD(), peerKey: key, fromMe: msg.Outgoing})
	s.hub.Publish(key, Event{Type: EventMessageNew, Peer: peer, Message: msg})
}

// newMessage maps message content. Media keeps its type and metadata; the
// URL is added by attachMediaURL.
func newMessage(m *waE2E.Message, id string, fromMe bool, at time.Time) *Message {
	out := &Message{ID: id, Outgoing: fromMe, Date: at.UTC(), Text: textOf(m), Media: newMedia(m)}
	if ci := contextInfoOf(m); ci != nil {
		out.ReplyTo = ci.GetStanzaID()
	}
	return out
}

func textOf(m *waE2E.Message) string {
	switch {
	case m.GetConversation() != "":
		return m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		return m.GetExtendedTextMessage().GetText()
	case m.GetImageMessage() != nil:
		return m.GetImageMessage().GetCaption()
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage().GetCaption()
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage().GetCaption()
	}
	return ""
}

func contextInfoOf(m *waE2E.Message) *waE2E.ContextInfo {
	for _, ci := range []*waE2E.ContextInfo{
		m.GetExtendedTextMessage().GetContextInfo(),
		m.GetImageMessage().GetContextInfo(),
		m.GetVideoMessage().GetContextInfo(),
		m.GetAudioMessage().GetContextInfo(),
		m.GetDocumentMessage().GetContextInfo(),
		m.GetStickerMessage().GetContextInfo(),
	} {
		if ci != nil {
			return ci
		}
	}
	return nil
}

// contactOf describes the other side of a direct chat. WhatsApp may address
// people by LID (a private ID) instead of their number; the number is taken
// from the message's alternate address or the device store when known.
func (s *Service) contactOf(chat types.JID, info types.MessageInfo) *Contact {
	chat = chat.ToNonAD()
	alt := info.SenderAlt
	if info.IsFromMe {
		alt = info.RecipientAlt
	}
	pn := chat
	if chat.Server == types.HiddenUserServer {
		pn = alt.ToNonAD()
		if pn.Server != types.DefaultUserServer {
			pn = s.phoneForLID(chat)
		}
	}
	c := &Contact{JID: chat.String()}
	if pn.Server == types.DefaultUserServer {
		c.Phone = pn.User
	}
	if !info.IsFromMe {
		c.Name = info.PushName
	}
	if name := s.contactName(chat); name != "" {
		c.Name = name
	}
	return c
}

func (s *Service) phoneForLID(lid types.JID) types.JID {
	cli := s.client()
	if cli == nil || cli.Store.LIDs == nil { // a device not linked yet has no stores
		return types.EmptyJID
	}
	pn, err := cli.Store.LIDs.GetPNForLID(context.Background(), lid)
	if err != nil {
		return types.EmptyJID
	}
	return pn
}

func (s *Service) contactName(jid types.JID) string {
	cli := s.client()
	if cli == nil || cli.Store.Contacts == nil {
		return ""
	}
	ci, err := cli.Store.Contacts.GetContact(context.Background(), jid)
	if err != nil || !ci.Found {
		return ""
	}
	for _, n := range []string{ci.FullName, ci.FirstName, ci.BusinessName, ci.PushName} {
		if n != "" {
			return n
		}
	}
	return ""
}

// keyOf is the hub key of a chat: the phone digits when known, otherwise
// the JID.
func keyOf(c *Contact) string {
	if c.Phone != "" {
		return c.Phone
	}
	return c.JID
}

// ---- whatsmeow logging through slog ----

type waLogger struct {
	log *slog.Logger
}

func newWALog(log *slog.Logger, module string) waLog.Logger {
	return waLogger{log.With("component", "whatsmeow", "module", module)}
}

func (l waLogger) Warnf(msg string, args ...any)  { l.log.Warn(fmt.Sprintf(msg, args...)) }
func (l waLogger) Errorf(msg string, args ...any) { l.log.Error(fmt.Sprintf(msg, args...)) }
func (l waLogger) Infof(msg string, args ...any)  { l.log.Debug(fmt.Sprintf(msg, args...)) } // chatty
func (l waLogger) Debugf(msg string, args ...any) {}
func (l waLogger) Sub(module string) waLog.Logger { return waLogger{l.log.With("sub", module)} }
