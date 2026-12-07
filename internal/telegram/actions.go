package telegram

import (
	"context"
	"errors"
	"fmt"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

var (
	ErrMessageNotFound = errors.New("message not found in this chat")
	ErrInvalidReaction = errors.New("reaction not available")
	ErrNotAllowed      = errors.New("not allowed")
)

// messageErr maps Telegram errors of message actions to service errors.
func messageErr(op string, err error) error {
	var rpc *tgerr.Error
	switch {
	case err == nil, tgerr.Is(err, "MESSAGE_NOT_MODIFIED"):
		return nil
	case tgerr.Is(err, "MESSAGE_ID_INVALID", "MESSAGE_IDS_EMPTY"):
		return fmt.Errorf("%w: %s", ErrMessageNotFound, op)
	case tgerr.Is(err, "REACTION_INVALID", "REACTION_EMPTY", "PREMIUM_ACCOUNT_REQUIRED"):
		return fmt.Errorf("%w: %v", ErrInvalidReaction, err)
	case errors.As(err, &rpc) && rpc.Code == 403,
		tgerr.Is(err, "MESSAGE_AUTHOR_REQUIRED", "MESSAGE_EDIT_TIME_EXPIRED"):
		return fmt.Errorf("%w: %s: %v", ErrNotAllowed, op, err)
	default:
		return fmt.Errorf("%s: %w", op, err)
	}
}

// Edit replaces the text of one of this account's messages. Editing to the
// same text succeeds. Subscribers get a message.edited event.
func (s *Service) Edit(ctx context.Context, peer string, id int, text string) error {
	if err := s.authorized(); err != nil {
		return err
	}
	input, _, err := s.resolvePeer(ctx, peer)
	if err != nil {
		return err
	}
	_, err = s.client.API().MessagesEditMessage(ctx, &tg.MessagesEditMessageRequest{Peer: input, ID: id, Message: text})
	return messageErr("edit message", err)
}

// React sets this account's reaction on a message; an empty emoji removes it.
// Subscribers get a message.reaction event.
func (s *Service) React(ctx context.Context, peer string, id int, emoji string) error {
	if err := s.authorized(); err != nil {
		return err
	}
	input, _, err := s.resolvePeer(ctx, peer)
	if err != nil {
		return err
	}
	req := &tg.MessagesSendReactionRequest{Peer: input, MsgID: id, Reaction: []tg.ReactionClass{}}
	if emoji != "" {
		req.Reaction = []tg.ReactionClass{&tg.ReactionEmoji{Emoticon: emoji}}
	}
	_, err = s.client.API().MessagesSendReaction(ctx, req)
	return messageErr("send reaction", err)
}

// Delete deletes a message, for both sides when forEveryone is set.
// Subscribers get a message.deleted event.
func (s *Service) Delete(ctx context.Context, peer string, id int, forEveryone bool) error {
	if err := s.authorized(); err != nil {
		return err
	}
	_, peerID, err := s.resolvePeer(ctx, peer)
	if err != nil {
		return err
	}
	// messages.deleteMessages takes bare IDs, so check the message really is
	// in this chat: a wrong peer must not delete a message somewhere else.
	if err := s.checkMessagePeer(ctx, id, peerID); err != nil {
		return err
	}
	if _, err := s.client.API().MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
		Revoke: forEveryone, ID: []int{id},
	}); err != nil {
		return messageErr("delete message", err)
	}
	// This session gets no update for its own deletion, so publish it here
	// and mark it, in case the update does arrive later.
	s.msgs.put(id, msgInfo{peerID: peerID, deleted: true})
	s.hub.Publish(peerID, Event{Type: EventMessageDeleted, Peer: s.knownUser(peerID), MessageIDs: []int{id}})
	return nil
}

func (s *Service) checkMessagePeer(ctx context.Context, id int, peerID int64) error {
	if info, ok := s.msgs.get(id); ok && !info.deleted {
		if info.peerID != peerID {
			return ErrMessageNotFound
		}
		return nil
	}
	res, err := s.client.API().MessagesGetMessages(ctx, []tg.InputMessageClass{&tg.InputMessageID{ID: id}})
	if err != nil {
		return messageErr("get message", err)
	}
	mod, ok := res.AsModified()
	if !ok {
		return ErrMessageNotFound
	}
	for _, mc := range mod.GetMessages() {
		if m, ok := mc.(*tg.Message); ok && m.ID == id {
			if p, ok := privatePeer(m.PeerID); ok && p == peerID {
				s.newMessage(m, peerID) // caches it
				return nil
			}
		}
	}
	return ErrMessageNotFound
}
