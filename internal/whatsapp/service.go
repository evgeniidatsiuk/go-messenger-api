// Package whatsapp exposes a personal WhatsApp account over HTTP, linked as a
// companion device by QR code (like WhatsApp Web): direct messages, files,
// edits, deletions, reactions and webhooks. It uses whatsmeow, an unofficial
// client of the multi-device protocol.
//
// It is a proxy like the Telegram package: messages are not stored. Unlike
// Telegram, WhatsApp keeps no history on its servers for a linked device to
// fetch, so there is no chat list or history endpoint; webhooks are the way
// to receive messages. The device keys live in a SQLite file, the
// counterpart of Telegram's session file.
package whatsapp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/keys"
	_ "modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/lru"
)

// Config is what the service needs.
type Config struct {
	// StorePath is the SQLite file holding the device keys. It grants full
	// access to the account: keep it secret and out of git.
	StorePath string
	// PublicURL is this server's address as clients reach it, e.g.
	// https://msg.example.com. Media URLs in events are built from it; when
	// empty, events carry no media URL.
	PublicURL string
	// MediaSecret encrypts media URLs. Changing it invalidates links already
	// handed out. Empty: a random secret per process.
	MediaSecret string
	// Limits paces sends and number lookups; zero means DefaultLimits().
	Limits Limits
	// DeviceName is shown on the phone under Linked devices.
	DeviceName string
}

// LoginState is where the QR login flow currently is.
type LoginState string

const (
	StateConnecting  LoginState = "connecting"   // linked, connecting to WhatsApp
	StateLoggedOut   LoginState = "logged_out"   // no linked device; start a login
	StateWaitingScan LoginState = "waiting_scan" // QR is shown, waiting for the phone
	StateAuthorized  LoginState = "authorized"
	StateFailed      LoginState = "failed"
)

const loginTimeout = 3 * time.Minute

var (
	ErrNotReady        = errors.New("whatsapp client is not started yet")
	ErrNotAuthorized   = errors.New("not logged in to whatsapp")
	ErrNotOnWhatsApp   = errors.New("this number is not on WhatsApp")
	ErrInvalidPeer     = errors.New("peer must be a phone number (+380…) or a WhatsApp JID")
	ErrInvalidMessage  = errors.New("invalid message")
	ErrMessageNotFound = errors.New("message not found")
)

// Status is a snapshot of the login flow.
type Status struct {
	State     LoginState `json:"state"`
	Connected bool       `json:"connected"`
	QRCode    string     `json:"qr_code,omitempty"` // raw QR payload; render it or use /login/qr.png
	QRExpires *time.Time `json:"qr_expires,omitempty"`
	Error     string     `json:"error,omitempty"`
	User      *Contact   `json:"user,omitempty"`
}

// transport is the part of the WhatsApp client that talks to the network.
// *whatsmeow.Client implements it; tests replace it.
type transport interface {
	SendMessage(ctx context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	IsOnWhatsApp(ctx context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error)
	Upload(ctx context.Context, data []byte, mt whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	DownloadMediaWithPath(ctx context.Context, path string, encSHA, sha, key []byte, mt whatsmeow.MediaType, mmsType string, allowNoHash bool) ([]byte, error)
}

// msgInfo is what is remembered about a recent message: enough to edit,
// delete or react to it later, and to trace a client's ID. No content.
type msgInfo struct {
	chat     types.JID
	peerKey  string // hub key of the chat
	fromMe   bool
	clientID string
}

const cacheSize = 10_000

// Service owns the WhatsApp client and the login state.
type Service struct {
	cfg         Config
	log         *slog.Logger
	mediaSecret []byte
	pace        *pacer

	ready     chan struct{} // closed once the store is open
	container *sqlstore.Container

	mu        sync.Mutex
	cli       *whatsmeow.Client
	net       transport
	state     LoginState
	qrCode    string
	qrExpires time.Time
	lastErr   string
	loginBusy bool

	hub        *Hub
	msgs       *lru.Cache[string, msgInfo]   // message ID → info
	clientMsgs *lru.Cache[string, string]    // client's message ID → WhatsApp message ID
	resolved   *lru.Cache[string, types.JID] // phone digits → JID
	echatJobs  chan struct{}                 // bounds e-chat sends in flight
	pending    sync.Map                      // client message ID → struct{}, while sending

	runCtx context.Context
}

// warmUpSignal makes libsignal set up its global logger once, up front: it
// does so lazily and unsynchronised on the first signature, which races when
// two devices are created concurrently.
var warmUpSignal sync.Once

// New builds the service. Call Run to open the store and connect.
func New(cfg Config, log *slog.Logger) *Service {
	warmUpSignal.Do(func() { keys.NewKeyPair().CreateSignedPreKey(1) })
	if cfg.Limits == (Limits{}) {
		cfg.Limits = DefaultLimits()
	}
	if cfg.DeviceName == "" {
		cfg.DeviceName = "go-messenger-api"
	}
	s := &Service{
		cfg:        cfg,
		log:        log,
		pace:       newPacer(cfg.Limits),
		ready:      make(chan struct{}),
		state:      StateConnecting,
		hub:        NewHub(log),
		msgs:       lru.New[string, msgInfo](cacheSize),
		clientMsgs: lru.New[string, string](cacheSize),
		resolved:   lru.New[string, types.JID](cacheSize),
		echatJobs:  make(chan struct{}, maxEchatJobs),
		runCtx:     context.Background(),
	}
	s.mediaSecret = []byte(cfg.MediaSecret)
	if len(s.mediaSecret) == 0 {
		s.mediaSecret = make([]byte, 32)
		_, _ = rand.Read(s.mediaSecret)
	}
	return s
}

// Run opens the device store, connects if a device is linked, and blocks
// until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	defer s.hub.Close()
	store.SetOSInfo(s.cfg.DeviceName, [3]uint32{0, 1, 0})

	dsn := "file:" + s.cfg.StorePath + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	container, err := sqlstore.New(ctx, "sqlite", dsn, newWALog(s.log, "store"))
	if err != nil {
		return fmt.Errorf("open whatsapp store: %w", err)
	}
	defer container.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} { // device keys: owner only
		_ = os.Chmod(s.cfg.StorePath+suffix, 0o600)
	}

	dev, err := container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("load whatsapp device: %w", err)
	}
	s.mu.Lock()
	s.container, s.runCtx = container, ctx
	cli := s.newClientLocked(dev)
	linked := dev.ID != nil
	if !linked {
		s.state = StateLoggedOut
	}
	s.mu.Unlock()
	close(s.ready)

	if linked {
		if err := cli.ConnectContext(ctx); err != nil {
			s.log.Warn("whatsapp connect failed; retrying in the background", "err", err)
		}
	}
	s.log.Info("whatsapp started", "linked", linked)

	<-ctx.Done()
	s.client().Disconnect()
	return nil
}

// newClientLocked makes a client for dev and installs it. s.mu must be held.
func (s *Service) newClientLocked(dev *store.Device) *whatsmeow.Client {
	cli := whatsmeow.NewClient(dev, newWALog(s.log, "client"))
	cli.EnableAutoReconnect = true
	cli.InitialAutoReconnect = true
	cli.AddEventHandler(s.onEvent)
	s.cli, s.net = cli, cli
	return cli
}

func (s *Service) client() *whatsmeow.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cli
}

func (s *Service) isReady() bool {
	select {
	case <-s.ready:
		return true
	default:
		return false
	}
}

// authorized returns the client and transport when the account is usable.
func (s *Service) authorized() (*whatsmeow.Client, transport, error) {
	if !s.isReady() {
		return nil, nil, ErrNotReady
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cli == nil || s.cli.Store.ID == nil || s.state == StateLoggedOut {
		return nil, nil, ErrNotAuthorized
	}
	return s.cli, s.net, nil
}

// self is the logged-in account, or nil.
func (s *Service) self() *Contact {
	cli := s.client()
	if cli == nil || cli.Store.ID == nil {
		return nil
	}
	return &Contact{JID: cli.Store.ID.ToNonAD().String(), Phone: cli.Store.ID.User, Name: cli.Store.PushName}
}

// Status returns the current login state.
func (s *Service) Status() Status {
	s.mu.Lock()
	st := Status{State: s.state, Error: s.lastErr}
	if s.cli != nil {
		st.Connected = s.cli.IsConnected()
	}
	if s.state == StateWaitingScan && s.qrCode != "" {
		st.QRCode = s.qrCode
		exp := s.qrExpires
		st.QRExpires = &exp
	}
	s.mu.Unlock()
	if st.State == StateAuthorized || st.State == StateConnecting {
		st.User = s.self()
	}
	return st
}

// QRCode returns the code to render, if one is being shown.
func (s *Service) QRCode() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.qrCode, s.state == StateWaitingScan && s.qrCode != ""
}

// StartLogin links this server as a new device by QR code, in the
// background. It does nothing if a login is running or a device is linked.
func (s *Service) StartLogin() (Status, error) {
	if !s.isReady() {
		return Status{}, ErrNotReady
	}
	s.mu.Lock()
	if s.loginBusy || (s.cli.Store.ID != nil && s.state != StateLoggedOut) {
		s.mu.Unlock()
		return s.Status(), nil
	}
	if s.cli.Store.ID != nil { // logged out remotely: start from a fresh device
		s.cli.Disconnect()
		s.newClientLocked(s.container.NewDevice())
	}
	cli := s.cli
	s.loginBusy, s.state, s.lastErr, s.qrCode = true, StateConnecting, "", ""
	s.mu.Unlock()

	// The QR channel ends with the login timeout; the connection itself lives
	// as long as the service (whatsmeow ties it to the context it is given).
	ctx, cancel := context.WithTimeout(s.runCtx, loginTimeout)
	qr, err := cli.GetQRChannel(ctx)
	if err == nil {
		err = cli.ConnectContext(s.runCtx)
	}
	if err != nil {
		cancel()
		s.loginFailed(cli, err.Error())
		return s.Status(), nil
	}
	go func() {
		defer cancel()
		s.watchQR(cli, qr)
	}()
	return s.Status(), nil
}

func (s *Service) watchQR(cli *whatsmeow.Client, qr <-chan whatsmeow.QRChannelItem) {
	for item := range qr {
		switch {
		case item.Event == whatsmeow.QRChannelEventCode:
			s.mu.Lock()
			s.state, s.qrCode, s.qrExpires = StateWaitingScan, item.Code, time.Now().Add(item.Timeout)
			s.mu.Unlock()
		case item == whatsmeow.QRChannelSuccess:
			s.mu.Lock()
			s.state, s.qrCode, s.loginBusy = StateAuthorized, "", false
			s.mu.Unlock()
			s.log.Info("whatsapp device linked", "jid", cli.Store.ID)
			return
		case item == whatsmeow.QRChannelTimeout:
			s.loginFailed(cli, "QR code was not scanned in time")
			return
		case item.Event == whatsmeow.QRChannelEventPasskeyRequest, item.Event == whatsmeow.QRChannelEventPasskeyResponse:
			continue // passkey pairing is not supported; the QR keeps rotating
		case item.Event == whatsmeow.QRChannelEventError:
			s.loginFailed(cli, fmt.Sprint(item.Error))
			return
		default:
			s.loginFailed(cli, item.Event)
			return
		}
	}
	s.loginFailed(cli, "login cancelled")
}

func (s *Service) loginFailed(cli *whatsmeow.Client, reason string) {
	cli.Disconnect() // a new login needs a disconnected client
	s.mu.Lock()
	s.state, s.lastErr, s.qrCode, s.loginBusy = StateFailed, reason, "", false
	s.mu.Unlock()
	s.log.Warn("whatsapp login failed", "reason", reason)
}

// Logout unlinks this device from the account.
func (s *Service) Logout(ctx context.Context) error {
	cli, _, err := s.authorized()
	if err != nil {
		return err
	}
	if err := cli.Logout(ctx); err != nil {
		return fmt.Errorf("logout: %w", err)
	}
	s.mu.Lock()
	s.newClientLocked(s.container.NewDevice())
	s.state, s.lastErr = StateLoggedOut, ""
	s.mu.Unlock()
	return nil
}

// onEvent receives everything the client reports. It runs on the client's
// event goroutine, in order.
func (s *Service) onEvent(evt any) {
	switch e := evt.(type) {
	case *events.Connected:
		s.mu.Lock()
		if s.state == StateConnecting {
			s.state = StateAuthorized
		}
		s.mu.Unlock()
		s.log.Info("whatsapp connected")
	case *events.LoggedOut:
		s.mu.Lock()
		s.state, s.lastErr = StateLoggedOut, "unlinked: "+e.Reason.String()
		s.mu.Unlock()
		s.log.Warn("whatsapp device was unlinked", "reason", e.Reason.String())
	case *events.StreamReplaced:
		s.log.Error("whatsapp session opened elsewhere with the same keys; this instance was disconnected")
	case *events.TemporaryBan:
		s.mu.Lock()
		s.lastErr = e.String()
		s.mu.Unlock()
		s.log.Error("whatsapp account temporarily banned", "ban", e.String())
	case *events.ClientOutdated:
		s.log.Error("whatsapp rejected the client version; update whatsmeow")
	case *events.Message:
		s.onMessage(e)
	}
}
