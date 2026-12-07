package telegram

import (
	"context"
	"time"

	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
)

// Live updates: the gotd updates manager turns short updates into full ones
// and recovers gaps, then hands new messages to onNewMessage, which publishes
// them to the webhook hub. Nothing is stored: the update state is kept in
// memory and fetched again from Telegram on restart.

// startUpdates begins receiving updates for userID. It is a no-op when they
// are already running or the client is not connected.
func (s *Service) startUpdates(userID int64) {
	s.updMu.Lock()
	defer s.updMu.Unlock()
	if s.runCtx == nil || s.updDone != nil {
		return
	}
	ctx, cancel := context.WithCancel(s.runCtx)
	done := make(chan struct{})
	s.stopUpd, s.updDone = cancel, done

	go func() {
		defer func() {
			s.gaps.Reset() // forget this user's state so the next login can Run again
			s.updMu.Lock()
			if s.updDone == done {
				s.stopUpd, s.updDone = nil, nil
			}
			s.updMu.Unlock()
			close(done)
		}()
		err := s.gaps.Run(ctx, s.client.API(), userID, updates.AuthOptions{
			OnStart: func(context.Context) { s.log.Info("telegram updates started", "user_id", userID) },
		})
		if err != nil && ctx.Err() == nil {
			s.log.Warn("telegram updates stopped", "err", err)
		}
	}()
}

// stopUpdates stops receiving updates and waits for the manager to exit.
func (s *Service) stopUpdates() {
	s.updMu.Lock()
	cancel, done := s.stopUpd, s.updDone
	s.updMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (s *Service) onNewMessage(_ context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
	m, ok := u.Message.(*tg.Message)
	if !ok {
		return nil // MessageEmpty stands in for our own sends; Send publishes those
	}
	p, ok := m.PeerID.(*tg.PeerUser)
	if !ok || p.UserID == serviceUserID {
		return nil // groups, channels and login codes are not forwarded
	}
	for _, usr := range e.Users {
		s.rememberUser(usr)
	}
	s.hub.Publish(p.UserID, Event{Type: EventMessageNew, Peer: s.knownUser(p.UserID), Message: s.newMessage(m, p.UserID)})
	return nil
}

// publishSent publishes a message sent through Send when Telegram answered
// with UpdateShortSentMessage, which carries no peer or text, so the update
// handler cannot.
func (s *Service) publishSent(peerID int64, u *tg.UpdateShortSentMessage, text string) {
	msg := Message{ID: u.ID, Outgoing: true, Text: text, Date: time.Unix(int64(u.Date), 0).UTC()}
	s.mu.Lock()
	if s.self != nil {
		msg.FromID = s.self.ID
	}
	s.mu.Unlock()
	s.hub.Publish(peerID, Event{Type: EventMessageNew, Peer: s.knownUser(peerID), Message: msg})
}

// Subscribe registers a webhook for peer (ID, @username or +phone), or for
// every private chat when peer is empty or "*".
func (s *Service) Subscribe(ctx context.Context, url, peer string) (Subscription, error) {
	if isAllPeers(peer) {
		return s.hub.Subscribe(url, "*", 0)
	}
	if err := s.authorized(); err != nil {
		return Subscription{}, err
	}
	_, id, err := s.resolvePeer(ctx, peer)
	if err != nil {
		return Subscription{}, err
	}
	return s.hub.Subscribe(url, peer, id)
}

func (s *Service) Unsubscribe(id string) error   { return s.hub.Unsubscribe(id) }
func (s *Service) Subscriptions() []Subscription { return s.hub.List() }
