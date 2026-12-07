package telegram

import (
	"encoding/json"
	"log/slog"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/webhook"
)

// EventMessageNew is sent for every new message in a private chat, incoming
// or outgoing (including messages sent from other devices).
const EventMessageNew = "message.new"

// Webhook delivery is shared with other messengers; these names keep the
// Telegram API's types readable.
type (
	Hub          = webhook.Hub[int64, Event]
	Subscription = webhook.Subscription[int64]
	Encoder      = webhook.Encoder[Event]
)

var (
	ErrSubscriptionNotFound = webhook.ErrSubscriptionNotFound
	ErrTooManySubscriptions = webhook.ErrTooManySubscriptions
	ErrInvalidWebhookURL    = webhook.ErrInvalidWebhookURL
)

func NewHub(log *slog.Logger) *Hub { return webhook.NewHub[int64, Event](log) }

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

// Stamp implements webhook.Stamper.
func (e Event) Stamp(id, subscriptionID string) Event {
	e.ID, e.SubscriptionID = id, subscriptionID
	return e
}

// FormatNative is this API's own event JSON.
const FormatNative = "native"

func encodeNative(ev Event) ([]byte, bool) {
	b, err := json.Marshal(ev)
	return b, err == nil
}
