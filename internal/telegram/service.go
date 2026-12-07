// Package telegram exposes a personal Telegram account (not a bot) over HTTP:
// QR-code login, direct messages and webhooks for new messages, using the
// MTProto client API. It is a pure proxy: nothing is stored besides the
// session file.
package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/remotefile"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/lru"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/telegram/updates/hook"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Config is what the service needs to talk to Telegram.
// AppID and AppHash come from https://my.telegram.org → API development tools.
type Config struct {
	AppID       int
	AppHash     string
	SessionPath string // file holding the auth key; keep it secret

	// PublicURL is this server's address as clients reach it, e.g.
	// https://msg.example.com. Media URLs in events are built from it; when
	// empty, events carry no media URL.
	PublicURL string
	// Limits paces Telegram calls; zero means DefaultLimits().
	Limits Limits

	// MediaSecret signs media URLs. Changing it invalidates links already
	// handed out. Empty: a random secret per process.
	MediaSecret string
}

// LoginState is where the QR login flow currently is.
type LoginState string

const (
	StateConnecting     LoginState = "connecting"      // client not connected yet
	StateLoggedOut      LoginState = "logged_out"      // no session; start a login
	StateWaitingScan    LoginState = "waiting_scan"    // QR is shown, waiting for the phone
	StatePasswordNeeded LoginState = "password_needed" // QR accepted, account has 2FA
	StateAuthorized     LoginState = "authorized"
	StateFailed         LoginState = "failed"
)

// loginTimeout bounds one QR login attempt.
const loginTimeout = 5 * time.Minute

var (
	ErrNotReady       = errors.New("telegram client is not connected yet")
	ErrNotAuthorized  = errors.New("not logged in to telegram")
	ErrNoPasswordWait = errors.New("no 2FA password is being waited for")
	ErrPeerNotFound   = errors.New("peer not found")
	ErrInvalidMessage = errors.New("invalid message")
)

// serviceUserID is Telegram's own account. Its chat carries login codes, so
// it is never listed, read, written to or forwarded to webhooks.
const serviceUserID = 777000

// Status is a snapshot of the login flow.
type Status struct {
	State     LoginState `json:"state"`
	QRURL     string     `json:"qr_url,omitempty"`
	QRExpires *time.Time `json:"qr_expires,omitempty"`
	Error     string     `json:"error,omitempty"`
	User      *User      `json:"user,omitempty"`
}

type passwordAttempt struct {
	password string
	result   chan error
}

// Service owns the MTProto client and the login state.
type Service struct {
	cfg      Config
	log      *slog.Logger
	client   *telegram.Client
	loggedIn qrlogin.LoggedIn

	ready chan struct{} // closed once the client is connected

	mu        sync.Mutex
	state     LoginState
	token     qrlogin.Token
	lastErr   string
	self      *User
	loginBusy bool
	passwords chan passwordAttempt

	peersMu sync.RWMutex
	peers   map[int64]knownPeer

	hub  *Hub
	gaps *updates.Manager
	msgs *msgCache // recent message ID → chat, for routing deletions

	// clientMsgs maps the ID an API client gave a message when sending it
	// (e-chat's message.id) to the Telegram message ID, for later edits and
	// deletes. pendingSends maps a send's random_id to that client ID until
	// Telegram reports the message ID.
	clientMsgs  *lru.Cache[string, int]
	mediaSecret []byte
	// resolved caches @username / +phone lookups, which Telegram limits most.
	resolved     *lru.Cache[string, int64]
	pendingSends sync.Map // int64 → string

	updMu   sync.Mutex
	runCtx  context.Context // set by Run; updates live under it
	stopUpd context.CancelFunc
	updDone chan struct{}
}

// knownPeer is what the API told us about a user; the access hash is needed
// to address them.
type knownPeer struct {
	hash int64
	user *User
}

// New builds the service. Call Run to connect.
func New(cfg Config, log *slog.Logger) *Service {
	dispatcher := tg.NewUpdateDispatcher()
	gaps := updates.New(updates.Config{Handler: dispatcher})
	s := &Service{
		cfg:        cfg,
		log:        log,
		loggedIn:   qrlogin.OnLoginToken(dispatcher),
		ready:      make(chan struct{}),
		state:      StateConnecting,
		passwords:  make(chan passwordAttempt),
		peers:      make(map[int64]knownPeer),
		hub:        NewHub(log),
		gaps:       gaps,
		msgs:       newMsgCache(msgCacheSize),
		clientMsgs: lru.New[string, int](msgCacheSize),
		resolved:   lru.New[string, int64](msgCacheSize),
	}
	if cfg.Limits == (Limits{}) {
		cfg.Limits = DefaultLimits()
		s.cfg.Limits = cfg.Limits
	}
	pace := newPacer(cfg.Limits, log.Warn)
	s.mediaSecret = []byte(cfg.MediaSecret)
	if len(s.mediaSecret) == 0 {
		s.mediaSecret = make([]byte, 32)
		_, _ = rand.Read(s.mediaSecret)
	}
	dispatcher.OnNewMessage(s.onNewMessage)
	dispatcher.OnEditMessage(s.onEditMessage)
	dispatcher.OnDeleteMessages(s.onDeleteMessages)
	dispatcher.OnMessageReactions(s.onMessageReactions)
	s.client = telegram.NewClient(cfg.AppID, cfg.AppHash, telegram.Options{
		SessionStorage: &session.FileStorage{Path: cfg.SessionPath},
		// linkSends runs before the manager, which hands updates to the
		// dispatcher asynchronously, so a sent message's client ID is known
		// by the time its new-message event is published.
		UpdateHandler: telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
			s.linkSends(u)
			return gaps.Handle(ctx, u)
		}),
		// Feed updates returned by our own calls (sends, edits, reactions) to
		// the manager too, and apply the pts of our own deletions.
		Middlewares: []telegram.Middleware{
			pace,
			hook.UpdateHook(func(ctx context.Context, u tg.UpdatesClass) error {
				s.linkSends(u)
				return gaps.Handle(ctx, u)
			}),
			hook.AffectedHook(gaps),
		},
	})
	return s
}

// Run connects to Telegram and blocks until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	defer s.hub.Close()
	return s.client.Run(ctx, func(ctx context.Context) error {
		st, err := s.client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("auth status: %w", err)
		}
		s.mu.Lock()
		if st.Authorized {
			s.state, s.self = StateAuthorized, newUser(st.User)
			s.rememberUser(st.User)
		} else {
			s.state = StateLoggedOut
		}
		s.mu.Unlock()

		s.updMu.Lock()
		s.runCtx = ctx
		s.updMu.Unlock()
		if st.Authorized {
			s.startUpdates(st.User.ID)
		}
		close(s.ready)
		s.log.Info("telegram connected", "authorized", st.Authorized)

		<-ctx.Done()
		s.stopUpdates()
		return nil
	})
}

func (s *Service) isReady() bool {
	select {
	case <-s.ready:
		return true
	default:
		return false
	}
}

// Status returns the current login state.
func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{State: s.state, Error: s.lastErr, User: s.self}
	if s.state == StateWaitingScan && !s.token.Empty() {
		st.QRURL = s.token.URL()
		exp := s.token.Expires()
		st.QRExpires = &exp
	}
	return st
}

// QRToken returns the token to render as a QR code, if one is being shown.
func (s *Service) QRToken() (qrlogin.Token, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, s.state == StateWaitingScan && !s.token.Empty()
}

// StartLogin begins a QR login in the background. It is idempotent: if a
// login is running or the account is already authorized, it does nothing.
func (s *Service) StartLogin() (Status, error) {
	if !s.isReady() {
		return Status{}, ErrNotReady
	}
	s.mu.Lock()
	if s.loginBusy || s.state == StateAuthorized {
		s.mu.Unlock()
		return s.Status(), nil
	}
	s.loginBusy = true
	s.state, s.lastErr, s.token = StateWaitingScan, "", qrlogin.Token{}
	s.mu.Unlock()

	tokenShown := make(chan struct{})
	go s.login(tokenShown)

	// Wait briefly for the first token so the caller gets a QR right away.
	select {
	case <-tokenShown:
	case <-time.After(10 * time.Second):
	}
	return s.Status(), nil
}

func (s *Service) login(tokenShown chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), loginTimeout)
	defer cancel()

	var once sync.Once
	qr := qrlogin.NewQR(s.client.API(), s.cfg.AppID, s.cfg.AppHash,
		qrlogin.Options{Migrate: s.client.MigrateTo})

	authz, err := qr.Auth(ctx, s.loggedIn, func(_ context.Context, t qrlogin.Token) error {
		s.mu.Lock()
		s.token = t
		s.mu.Unlock()
		once.Do(func() { close(tokenShown) })
		return nil
	})
	if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
		authz, err = s.waitForPassword(ctx)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.loginBusy, s.token = false, qrlogin.Token{}
	if err != nil {
		s.state, s.lastErr = StateFailed, err.Error()
		s.log.Warn("telegram login failed", "err", err)
		return
	}
	u, ok := authz.User.(*tg.User)
	if !ok {
		s.state, s.lastErr = StateFailed, "unexpected user type in authorization"
		return
	}
	s.state, s.self = StateAuthorized, newUser(u)
	s.rememberUser(u)
	s.startUpdates(u.ID)
	s.log.Info("telegram login succeeded", "user_id", u.ID)
}

// waitForPassword loops until a correct 2FA password arrives or ctx ends.
func (s *Service) waitForPassword(ctx context.Context) (*tg.AuthAuthorization, error) {
	s.mu.Lock()
	s.state, s.token = StatePasswordNeeded, qrlogin.Token{}
	s.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for 2FA password: %w", ctx.Err())
		case a := <-s.passwords:
			authz, err := s.client.Auth().Password(ctx, a.password)
			a.result <- err
			if errors.Is(err, auth.ErrPasswordInvalid) {
				continue
			}
			return authz, err
		}
	}
}

// SubmitPassword hands the 2FA password to a waiting login and reports
// whether it was accepted.
func (s *Service) SubmitPassword(ctx context.Context, password string) error {
	a := passwordAttempt{password: password, result: make(chan error, 1)}
	select {
	case s.passwords <- a:
	default:
		return ErrNoPasswordWait
	}
	select {
	case err := <-a.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Logout terminates the session on Telegram's side.
func (s *Service) Logout(ctx context.Context) error {
	if err := s.authorized(); err != nil {
		return err
	}
	if _, err := s.client.API().AuthLogOut(ctx); err != nil {
		return fmt.Errorf("log out: %w", err)
	}
	s.stopUpdates()
	s.mu.Lock()
	s.state, s.self, s.lastErr = StateLoggedOut, nil, ""
	s.mu.Unlock()
	return nil
}

func (s *Service) authorized() error {
	if !s.isReady() {
		return ErrNotReady
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateAuthorized {
		return ErrNotAuthorized
	}
	return nil
}

// ---- direct messages ----

// User is a Telegram user as returned by the API.
type User struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
	Phone     string `json:"phone,omitempty"`
	Bot       bool   `json:"bot,omitempty"`
}

func newUser(u *tg.User) *User {
	if u == nil {
		return nil
	}
	return &User{ID: u.ID, FirstName: u.FirstName, LastName: u.LastName,
		Username: u.Username, Phone: u.Phone, Bot: u.Bot}
}

// Dialog is one private chat.
type Dialog struct {
	User        *User    `json:"user"`
	UnreadCount int      `json:"unread_count"`
	LastMessage *Message `json:"last_message,omitempty"`
}

// Message is a text message in a private chat.
type Message struct {
	ID       int       `json:"id"`
	FromID   int64     `json:"from_id"`
	Outgoing bool      `json:"outgoing"`
	Text     string    `json:"text"` // caption, for media
	Date     time.Time `json:"date"`
	Media    *Media    `json:"media,omitempty"`

	ReplyTo   int        `json:"reply_to,omitempty"` // ID of the message this one replies to
	EditedAt  *time.Time `json:"edited_at,omitempty"`
	Reactions []Reaction `json:"reactions,omitempty"`
}

func (s *Service) rememberUser(u *tg.User) {
	if u == nil {
		return
	}
	hash, ok := u.GetAccessHash()
	if !ok || u.Min {
		return // min users carry a hash that only works in their original context
	}
	s.peersMu.Lock()
	s.peers[u.ID] = knownPeer{hash: hash, user: newUser(u)}
	s.peersMu.Unlock()
}

// knownUser returns what is known about a user, at least the ID.
func (s *Service) knownUser(id int64) *User {
	s.peersMu.RLock()
	defer s.peersMu.RUnlock()
	if p, ok := s.peers[id]; ok && p.user != nil {
		return p.user
	}
	return &User{ID: id}
}

func (s *Service) newMessage(m *tg.Message, peerID int64) Message {
	out := Message{ID: m.ID, Outgoing: m.Out, Text: m.Message, Date: time.Unix(int64(m.Date), 0).UTC(), Media: newMedia(m.Media)}
	if out.Media != nil && downloadable(out.Media) {
		if f, ok := fileOf(m); ok && out.Media.Size == 0 {
			out.Media.Size = f.size // photos carry their size per resolution
		}
		out.Media.URL = s.mediaURL(peerID, m.ID)
	}
	editDate, edited := m.GetEditDate()
	if edited && !m.EditHide {
		t := time.Unix(int64(editDate), 0).UTC()
		out.EditedAt = &t
	}
	if r, ok := m.GetReactions(); ok {
		out.Reactions = newReactions(r)
	}
	if h, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok {
		out.ReplyTo = h.ReplyToMsgID
	}
	s.msgs.Update(m.ID, func(i msgInfo) msgInfo {
		i.peerID, i.content, i.reactions = peerID, contentHash(out), reactionsKey(out.Reactions)
		return i
	})
	s.mu.Lock()
	var selfID int64
	if s.self != nil {
		selfID = s.self.ID
	}
	s.mu.Unlock()
	if peerID == selfID {
		out.Outgoing = true // Saved Messages: Telegram does not set Out there
	}
	out.FromID = peerID
	if out.Outgoing {
		out.FromID = selfID
	}
	return out
}

// Dialogs lists the most recent private chats.
func (s *Service) Dialogs(ctx context.Context, limit int) ([]Dialog, error) {
	if err := s.authorized(); err != nil {
		return nil, err
	}
	res, err := s.client.API().MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      limit,
	})
	if err != nil {
		return nil, fmt.Errorf("get dialogs: %w", err)
	}
	mod, ok := res.AsModified()
	if !ok {
		return nil, nil
	}

	users := make(map[int64]*tg.User)
	for _, uc := range mod.GetUsers() {
		if u, ok := uc.(*tg.User); ok {
			users[u.ID] = u
			s.rememberUser(u)
		}
	}
	lastByUser := make(map[int64]*tg.Message)
	for _, mc := range mod.GetMessages() {
		if m, ok := mc.(*tg.Message); ok {
			if p, ok := m.PeerID.(*tg.PeerUser); ok {
				lastByUser[p.UserID] = m
			}
		}
	}

	out := []Dialog{}
	for _, dc := range mod.GetDialogs() {
		d, ok := dc.(*tg.Dialog)
		if !ok {
			continue
		}
		p, ok := d.Peer.(*tg.PeerUser)
		if !ok || p.UserID == serviceUserID {
			continue // groups and channels are not direct messages
		}
		dlg := Dialog{User: newUser(users[p.UserID]), UnreadCount: d.UnreadCount}
		if m := lastByUser[p.UserID]; m != nil {
			msg := s.newMessage(m, p.UserID)
			dlg.LastMessage = &msg
		}
		out = append(out, dlg)
	}
	return out, nil
}

// History returns messages of a private chat, newest first.
// beforeID pages backwards: pass the smallest ID from the previous page.
func (s *Service) History(ctx context.Context, peer string, limit, beforeID int) ([]Message, error) {
	if err := s.authorized(); err != nil {
		return nil, err
	}
	input, userID, err := s.resolvePeer(ctx, peer)
	if err != nil {
		return nil, err
	}
	res, err := s.client.API().MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer:     input,
		OffsetID: beforeID,
		Limit:    limit,
	})
	if err != nil {
		return nil, fmt.Errorf("get history: %w", err)
	}
	mod, ok := res.AsModified()
	if !ok {
		return nil, nil
	}
	out := []Message{}
	for _, mc := range mod.GetMessages() {
		if m, ok := mc.(*tg.Message); ok {
			out = append(out, s.newMessage(m, userID))
		}
	}
	return out, nil
}

// SendOptions are the optional parts of a send.
type SendOptions struct {
	ReplyTo  int    // Telegram message ID to reply to
	ClientID string // the caller's own ID for the message, echoed in events
	FileURL  string // a file to download and send, with the text as caption
}

// Send sends a text message and returns the new message ID when Telegram
// reports it (0 otherwise).
func (s *Service) Send(ctx context.Context, peer, text string) (int, error) {
	return s.SendWith(ctx, peer, text, SendOptions{})
}

// SendWith is Send with options.
func (s *Service) SendWith(ctx context.Context, peer, text string, opt SendOptions) (int, error) {
	if err := s.authorized(); err != nil {
		return 0, err
	}
	input, userID, err := s.resolvePeer(ctx, peer)
	if err != nil {
		return 0, err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return 0, err
	}
	randomID := int64(binary.LittleEndian.Uint64(rnd[:]))
	var replyTo tg.InputReplyToClass
	if opt.ReplyTo > 0 {
		replyTo = &tg.InputReplyToMessage{ReplyToMsgID: opt.ReplyTo}
	}

	// Fetch and upload a file before registering the send, so a slow
	// download holds nothing.
	var media tg.InputMediaClass
	if opt.FileURL != "" {
		if len([]rune(text)) > captionMaxLen {
			return 0, fmt.Errorf("%w: a caption is at most %d characters", ErrInvalidMessage, captionMaxLen)
		}
		f, err := remotefile.Fetch(ctx, opt.FileURL)
		if err != nil {
			return 0, err
		}
		if media, err = s.inputMedia(ctx, f); err != nil {
			return 0, err
		}
	}

	if opt.ClientID != "" {
		// linkSends links the client ID to the message as soon as Telegram
		// reports its ID, before the new-message event is published.
		s.pendingSends.Store(randomID, opt.ClientID)
		defer s.pendingSends.Delete(randomID) // no-op once linked
	}
	var upd tg.UpdatesClass
	if media != nil {
		req := &tg.MessagesSendMediaRequest{Peer: input, Media: media, Message: text, RandomID: randomID}
		if replyTo != nil {
			req.SetReplyTo(replyTo)
		}
		upd, err = s.client.API().MessagesSendMedia(ctx, req)
	} else {
		req := &tg.MessagesSendMessageRequest{Peer: input, Message: text, RandomID: randomID}
		if replyTo != nil {
			req.SetReplyTo(replyTo)
		}
		upd, err = s.client.API().MessagesSendMessage(ctx, req)
	}
	if err != nil {
		return 0, fmt.Errorf("send message: %w", err)
	}
	switch u := upd.(type) {
	case *tg.UpdateShortSentMessage:
		s.publishSent(userID, u, text, opt)
		return u.ID, nil
	case *tg.Updates:
		for _, x := range u.Updates {
			if id, ok := x.(*tg.UpdateMessageID); ok {
				return id.ID, nil
			}
		}
	}
	return 0, nil
}

// resolvePeer accepts a numeric user ID, a @username or a +phone number.
func (s *Service) resolvePeer(ctx context.Context, peer string) (tg.InputPeerClass, int64, error) {
	in, id, err := s.lookupPeer(ctx, peer)
	if err == nil && id == serviceUserID {
		return nil, 0, fmt.Errorf("%w: the Telegram service chat is not exposed", ErrPeerNotFound)
	}
	return in, id, err
}

func (s *Service) lookupPeer(ctx context.Context, peer string) (tg.InputPeerClass, int64, error) {
	peer = strings.TrimSpace(peer)
	if id, err := strconv.ParseInt(peer, 10, 64); err == nil {
		if p, ok := s.cachedPeer(id); ok {
			return p, id, nil
		}
		// Access hashes come from API responses; refresh them from dialogs.
		if _, err := s.Dialogs(ctx, 100); err != nil {
			return nil, 0, err
		}
		if p, ok := s.cachedPeer(id); ok {
			return p, id, nil
		}
		return nil, 0, fmt.Errorf("%w: user %d is not in recent dialogs; use @username or +phone", ErrPeerNotFound, id)
	}

	if strings.HasPrefix(peer, "+") {
		phone := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, peer)
		if in, id, ok := s.cachedResolve("+" + phone); ok {
			return in, id, nil
		}
		// Finds the user only if they are in your contacts or their privacy
		// settings let anyone find them by number. Telegram rate-limits this.
		res, err := s.client.API().ContactsResolvePhone(ctx, phone)
		if tgerr.Is(err, "PHONE_NOT_OCCUPIED", "PHONE_NUMBER_INVALID") {
			return nil, 0, fmt.Errorf("%w: %s", ErrPeerNotFound, peer)
		}
		if err != nil {
			return nil, 0, fmt.Errorf("resolve phone: %w", err)
		}
		return s.fromResolved(res, peer, "+"+phone)
	}

	username := strings.TrimPrefix(peer, "@")
	if in, id, ok := s.cachedResolve("@" + strings.ToLower(username)); ok {
		return in, id, nil
	}
	res, err := s.client.API().ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: username})
	if tgerr.Is(err, "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID") {
		return nil, 0, fmt.Errorf("%w: @%s", ErrPeerNotFound, username)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("resolve username: %w", err)
	}
	return s.fromResolved(res, "@"+username, "@"+strings.ToLower(username))
}

func (s *Service) cachedResolve(key string) (tg.InputPeerClass, int64, bool) {
	id, ok := s.resolved.Get(key)
	if !ok {
		return nil, 0, false
	}
	in, ok := s.cachedPeer(id)
	return in, id, ok
}

// fromResolved reads a lookup result and caches it under cacheKey.
func (s *Service) fromResolved(res *tg.ContactsResolvedPeer, label, cacheKey string) (tg.InputPeerClass, int64, error) {
	p, ok := res.Peer.(*tg.PeerUser)
	if !ok {
		return nil, 0, fmt.Errorf("%w: %s is not a user", ErrPeerNotFound, label)
	}
	for _, uc := range res.Users {
		if u, ok := uc.(*tg.User); ok {
			s.rememberUser(u)
		}
	}
	if ip, ok := s.cachedPeer(p.UserID); ok {
		s.resolved.Put(cacheKey, p.UserID)
		return ip, p.UserID, nil
	}
	return nil, 0, fmt.Errorf("%w: %s", ErrPeerNotFound, label)
}

func (s *Service) cachedPeer(id int64) (tg.InputPeerClass, bool) {
	s.peersMu.RLock()
	defer s.peersMu.RUnlock()
	p, ok := s.peers[id]
	if !ok {
		return nil, false
	}
	return &tg.InputPeerUser{UserID: id, AccessHash: p.hash}, true
}
