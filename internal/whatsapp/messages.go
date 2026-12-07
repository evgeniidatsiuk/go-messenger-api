package whatsapp

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/remotefile"
)

const (
	maxTextLen = 65536 // WhatsApp's own limit
	sendWait   = 75 * time.Second
)

// File errors, shared with the Telegram API.
var (
	ErrFileFetch    = remotefile.ErrFetch
	ErrFileTooLarge = remotefile.ErrTooLarge
)

// ---- peers ----

func digitsOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

// parsePeer reads a peer: a phone number ("+380…", digits, spaces or dashes)
// or a JID ("380…@s.whatsapp.net", "…@lid"). A phone comes back as its
// digits with an empty JID: it must be looked up.
func parsePeer(peer string) (phone string, jid types.JID, err error) {
	peer = strings.TrimSpace(peer)
	if strings.Contains(peer, "@") {
		j, err := types.ParseJID(peer)
		if err != nil || (j.Server != types.DefaultUserServer && j.Server != types.HiddenUserServer) || j.User == "" {
			return "", types.EmptyJID, ErrInvalidPeer
		}
		return "", j.ToNonAD(), nil
	}
	d := digitsOnly(peer)
	if len(d) < 7 || len(d) > 15 || strings.Trim(peer, "+0123456789 -()") != "" {
		return "", types.EmptyJID, ErrInvalidPeer
	}
	return d, types.EmptyJID, nil
}

// peerKeyOf is the hub key for a peer as a subscriber names it.
func peerKeyOf(peer string) (string, error) {
	phone, jid, err := parsePeer(peer)
	switch {
	case err != nil:
		return "", err
	case phone != "":
		return phone, nil
	case jid.Server == types.DefaultUserServer:
		return jid.User, nil
	default:
		return jid.String(), nil
	}
}

// resolve turns a peer into a JID to send to. Phone numbers are checked
// against WhatsApp (paced and cached: these lookups are what spam detection
// watches most).
func (s *Service) resolve(ctx context.Context, net transport, peer string) (types.JID, string, error) {
	phone, jid, err := parsePeer(peer)
	if err != nil {
		return types.EmptyJID, "", err
	}
	if phone == "" {
		key := jid.String()
		if jid.Server == types.DefaultUserServer {
			key = jid.User
		}
		return jid, key, nil
	}
	if j, ok := s.resolved.Get(phone); ok {
		return j, phone, nil
	}
	if err := s.pace.lookup(ctx); err != nil {
		return types.EmptyJID, "", err
	}
	res, err := net.IsOnWhatsApp(ctx, []string{"+" + phone})
	if err != nil {
		return types.EmptyJID, "", fmt.Errorf("check number: %w", err)
	}
	if len(res) == 0 || !res[0].IsIn {
		return types.EmptyJID, "", ErrNotOnWhatsApp
	}
	j := res[0].JID.ToNonAD()
	s.resolved.Put(phone, j)
	return j, phone, nil
}

// ---- sending ----

// SendOptions are the optional parts of a send.
type SendOptions struct {
	FileURL  string // send this file, with the text as its caption
	ClientID string // the client's own ID for the message, for later edits
	ReplyTo  string // quote this message (shown without the quoted text)
}

// Send sends text and/or a file to peer and returns the message ID once
// WhatsApp's server has accepted it.
func (s *Service) Send(ctx context.Context, peer, text string, opt SendOptions) (string, error) {
	cli, net, err := s.authorized()
	if err != nil {
		return "", err
	}
	if utf8.RuneCountInString(text) > maxTextLen {
		return "", fmt.Errorf("%w: text is longer than %d characters", ErrInvalidMessage, maxTextLen)
	}
	if strings.TrimSpace(text) == "" && opt.FileURL == "" {
		return "", fmt.Errorf("%w: text or file is required", ErrInvalidMessage)
	}
	to, key, err := s.resolve(ctx, net, peer)
	if err != nil {
		return "", err
	}

	var msg *waE2E.Message
	if opt.FileURL != "" {
		f, err := remotefile.Fetch(ctx, opt.FileURL)
		if err != nil {
			return "", err
		}
		if msg, err = s.fileMessage(ctx, net, f, text); err != nil {
			return "", err
		}
	} else {
		msg = &waE2E.Message{Conversation: new(text)}
	}
	if opt.ReplyTo != "" {
		msg = withReply(cli, msg, to, opt.ReplyTo, s.wasFromMe(opt.ReplyTo))
	}

	if err := s.pace.send(ctx, key); err != nil {
		return "", err
	}
	id := cli.GenerateMessageID()
	// Remember the ID before sending, so nothing that arrives meanwhile
	// (our other devices echo it) is mistaken for a stranger's message.
	s.msgs.Put(id, msgInfo{chat: to, peerKey: key, fromMe: true, clientID: opt.ClientID})
	if opt.ClientID != "" {
		s.clientMsgs.Put(opt.ClientID, id)
	}
	resp, err := net.SendMessage(ctx, to, msg, whatsmeow.SendRequestExtra{ID: id, Timeout: sendWait})
	if err != nil {
		s.msgs.Remove(id)
		if opt.ClientID != "" {
			s.clientMsgs.Remove(opt.ClientID)
		}
		return "", fmt.Errorf("send: %w", err)
	}

	sent := newMessage(msg, id, true, resp.Timestamp)
	s.attachMediaURL(sent, msg)
	s.hub.Publish(key, Event{Type: EventMessageNew, Peer: s.peerContact(to, key), Message: sent, ClientMessageID: opt.ClientID})
	return id, nil
}

func withReply(cli *whatsmeow.Client, msg *waE2E.Message, chat types.JID, replyTo string, fromMe bool) *waE2E.Message {
	ci := &waE2E.ContextInfo{StanzaID: new(replyTo)}
	if !fromMe {
		ci.Participant = new(chat.String())
	} else {
		ci.Participant = new(cli.Store.ID.ToNonAD().String())
	}
	switch {
	case msg.Conversation != nil:
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: msg.Conversation, ContextInfo: ci}}
	case msg.ImageMessage != nil:
		msg.ImageMessage.ContextInfo = ci
	case msg.VideoMessage != nil:
		msg.VideoMessage.ContextInfo = ci
	case msg.AudioMessage != nil:
		msg.AudioMessage.ContextInfo = ci
	case msg.DocumentMessage != nil:
		msg.DocumentMessage.ContextInfo = ci
	}
	return msg
}

func (s *Service) wasFromMe(id string) bool {
	info, _ := s.msgs.Get(id)
	return info.fromMe
}

func (s *Service) peerContact(jid types.JID, key string) *Contact {
	c := &Contact{JID: jid.String(), Name: s.contactName(jid)}
	if jid.Server == types.DefaultUserServer {
		c.Phone = jid.User
	} else if digitsOnly(key) == key {
		c.Phone = key
	}
	return c
}

// ---- edit, delete, react ----

// target finds the chat of a message to change: the peer given, or the one
// remembered for the message.
func (s *Service) target(ctx context.Context, net transport, peer, id string) (types.JID, string, msgInfo, error) {
	info, known := s.msgs.Get(id)
	if peer == "" {
		if !known {
			return types.EmptyJID, "", info, ErrMessageNotFound
		}
		return info.chat, info.peerKey, info, nil
	}
	to, key, err := s.resolve(ctx, net, peer)
	return to, key, info, err
}

// Edit replaces the text of one of your messages (WhatsApp allows it for
// 20 minutes after sending).
func (s *Service) Edit(ctx context.Context, peer, id, text string) error {
	cli, net, err := s.authorized()
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > maxTextLen {
		return fmt.Errorf("%w: text must be 1–%d characters", ErrInvalidMessage, maxTextLen)
	}
	to, key, info, err := s.target(ctx, net, peer, id)
	if err != nil {
		return err
	}
	if err := s.pace.send(ctx, key); err != nil {
		return err
	}
	content := &waE2E.Message{Conversation: new(text)}
	resp, err := net.SendMessage(ctx, to, cli.BuildEdit(to, id, content))
	if err != nil {
		return fmt.Errorf("edit: %w", err)
	}
	msg := newMessage(content, id, true, resp.Timestamp)
	msg.EditedAt = &msg.Date
	s.hub.Publish(key, Event{Type: EventMessageEdited, Peer: s.peerContact(to, key), Message: msg, ClientMessageID: info.clientID})
	return nil
}

// Delete deletes one of your messages for everyone. WhatsApp offers no
// server-side "delete for me" to a linked device.
func (s *Service) Delete(ctx context.Context, peer, id string) error {
	cli, net, err := s.authorized()
	if err != nil {
		return err
	}
	to, key, info, err := s.target(ctx, net, peer, id)
	if err != nil {
		return err
	}
	if err := s.pace.send(ctx, key); err != nil {
		return err
	}
	if _, err := net.SendMessage(ctx, to, cli.BuildRevoke(to, types.EmptyJID, id)); err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	s.msgs.Remove(id)
	s.hub.Publish(key, Event{Type: EventMessageDeleted, Peer: s.peerContact(to, key), MessageIDs: []string{id}, ClientMessageID: info.clientID})
	return nil
}

// React sets your reaction on a message; an empty emoji removes it.
func (s *Service) React(ctx context.Context, peer, id, emoji string) error {
	cli, net, err := s.authorized()
	if err != nil {
		return err
	}
	to, key, info, err := s.target(ctx, net, peer, id)
	if err != nil {
		return err
	}
	if err := s.pace.send(ctx, key); err != nil {
		return err
	}
	// The key names who wrote the message: you, or the other side. An
	// unknown message is assumed to be theirs, the usual case.
	sender := to
	if info.fromMe {
		sender = types.EmptyJID
	}
	if _, err := net.SendMessage(ctx, to, cli.BuildReaction(to, sender, id, emoji)); err != nil {
		return fmt.Errorf("react: %w", err)
	}
	s.hub.Publish(key, Event{Type: EventMessageReaction, Peer: s.peerContact(to, key),
		Reaction: &Reaction{MessageID: id, Emoji: emoji, Outgoing: true}})
	return nil
}

// clientTarget finds the WhatsApp message a client's ID refers to.
func (s *Service) clientTarget(clientID string) (string, error) {
	if id, ok := s.clientMsgs.Get(clientID); ok {
		return id, nil
	}
	if _, ok := s.msgs.Get(clientID); ok { // a WhatsApp ID given directly
		return clientID, nil
	}
	return "", ErrMessageNotFound
}
