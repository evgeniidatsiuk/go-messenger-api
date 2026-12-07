// Package gateway runs several messenger accounts in one server, e.g. the
// Telegram and WhatsApp numbers of each store of a CRM.
//
// Every account is a full telegram.Service or whatsapp.Service with its own
// session, webhooks and routes, mounted on a router of its own. Requests
// reach an account by its API token, the way e-chat tells accounts apart,
// so URLs stay the same whatever the number of accounts:
//
//	/telegram/…, /whatsapp/…          Authorization: Bearer <token> (or ?token=)
//	/echat/telegram/…                 Api: <token>
//	/echat/whatsapp/…                 Api-Key: <token>
//	/a/<account>/…                    by account ID, for links opened without
//	                                  a token (media); other routes there still
//	                                  check the token
package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/telegram"
	"github.com/evgeniidatsiuk/go-messenger-api/internal/whatsapp"
)

// account is one running messenger account.
type account struct {
	cfg     Account
	handler http.Handler // the service's own routes
	run     func(context.Context) error
	status  func() any
	echat   func(context.Context, string) error // subscribe an e-chat webhook URL
}

// Gateway owns the accounts.
type Gateway struct {
	cfg      Config
	log      *slog.Logger
	accounts []*account
	byID     map[string]*account
	byToken  map[[32]byte]*account // keyed by token hash: lookups leak no timing about tokens
}

// New builds every account. Call Run to connect them and Mount to serve them.
func New(cfg Config, log *slog.Logger) (*Gateway, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	g := &Gateway{cfg: cfg, log: log, byID: map[string]*account{}, byToken: map[[32]byte]*account{}}
	for _, ac := range cfg.Accounts {
		if err := os.MkdirAll(filepath.Dir(ac.SessionPath), 0o700); err != nil {
			return nil, fmt.Errorf("account %s: %w", ac.ID, err)
		}
		a := g.newAccount(ac, log.With("account", ac.ID))
		g.accounts = append(g.accounts, a)
		g.byID[ac.ID] = a
		g.byToken[sha256.Sum256([]byte(ac.APIToken))] = a
	}
	return g, nil
}

func (g *Gateway) newAccount(ac Account, log *slog.Logger) *account {
	// Media links are opened without a token, so they carry the account.
	publicURL := ""
	if g.cfg.PublicURL != "" {
		publicURL = strings.TrimRight(g.cfg.PublicURL, "/") + "/a/" + ac.ID
	}
	routes := gin.New()
	a := &account{cfg: ac, handler: routes}
	switch ac.Messenger {
	case Telegram:
		svc := telegram.New(telegram.Config{
			AppID: g.cfg.TelegramAppID, AppHash: g.cfg.TelegramAppHash, SessionPath: ac.SessionPath,
			PublicURL: publicURL, MediaSecret: ac.MediaSecret,
		}, log)
		svc.RegisterRoutes(routes, ac.APIToken)
		a.run, a.status = svc.Run, func() any { return svc.Status() }
		a.echat = func(ctx context.Context, url string) error {
			_, err := svc.Subscribe(ctx, url, "*", telegram.FormatEchat)
			return err
		}
	case WhatsApp:
		svc := whatsapp.New(whatsapp.Config{StorePath: ac.SessionPath, PublicURL: publicURL, MediaSecret: ac.MediaSecret}, log)
		svc.RegisterRoutes(routes, ac.APIToken)
		a.run, a.status = svc.Run, func() any { return svc.Status() }
		a.echat = func(ctx context.Context, url string) error {
			_, err := svc.Subscribe(ctx, url, "*", whatsapp.FormatEchat)
			return err
		}
	}
	return a
}

// Run connects every account and blocks until ctx ends and all have stopped.
// An account that fails is logged; the others keep running.
func (g *Gateway) Run(ctx context.Context) error {
	for _, a := range g.accounts {
		if a.cfg.EchatWebhookURL != "" {
			if err := a.echat(ctx, a.cfg.EchatWebhookURL); err != nil {
				return fmt.Errorf("account %s: e-chat webhook: %w", a.cfg.ID, err)
			}
		}
	}
	var wg sync.WaitGroup
	for _, a := range g.accounts {
		wg.Go(func() {
			g.log.Info("account starting", "account", a.cfg.ID, "messenger", a.cfg.Messenger)
			if err := a.run(ctx); err != nil && ctx.Err() == nil {
				g.log.Error("account stopped", "account", a.cfg.ID, "err", err)
			}
		})
	}
	wg.Wait()
	return nil
}

// Mount routes requests to the accounts.
func (g *Gateway) Mount(r gin.IRouter) {
	for _, m := range []string{Telegram, WhatsApp} {
		r.Any("/"+m+"/*rest", g.dispatch(m, bearerToken, unauthorized))
	}
	r.Any("/echat/telegram/*rest", g.dispatch(Telegram, header("Api"), echatUnauthorized))
	r.Any("/echat/whatsapp/*rest", g.dispatch(WhatsApp, header("Api-Key"), echatUnauthorized))
	r.Any("/a/:account/*rest", g.byAccountID)
	r.GET("/accounts", g.listAccounts)
	r.GET("/health", g.health)
}

// Version is the build, set with -ldflags "-X …/internal/gateway.Version=…".
var Version = "dev"

// health answers 200 while the server runs, for deploy checks and uptime
// monitors. Account states, which need re-linking by a person, are in
// GET /accounts.
func (g *Gateway) health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok", "version": Version, "accounts": len(g.accounts)})
}

func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return h[len("Bearer "):]
	}
	return r.URL.Query().Get("token")
}

func header(name string) func(*http.Request) string {
	return func(r *http.Request) string { return r.Header.Get(name) }
}

func unauthorized(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "invalid or missing API token"})
}

func echatUnauthorized(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"status": "ERROR", "description": "Invalid API key"})
}

// dispatch hands a request to the account its token belongs to.
func (g *Gateway) dispatch(messenger string, token func(*http.Request) string, deny gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		a := g.byToken[sha256.Sum256([]byte(token(c.Request)))]
		if a == nil || a.cfg.Messenger != messenger {
			deny(c)
			return
		}
		c.Set("account", a.cfg.ID) // for the access log
		a.handler.ServeHTTP(c.Writer, c.Request)
		c.Abort()
	}
}

// byAccountID serves /a/<account>/… by stripping the prefix.
func (g *Gateway) byAccountID(c *gin.Context) {
	a := g.byID[c.Param("account")]
	if a == nil {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"message": "not found"})
		return
	}
	r := c.Request.Clone(c.Request.Context())
	r.URL.Path, r.URL.RawPath = c.Param("rest"), ""
	a.handler.ServeHTTP(c.Writer, r)
	c.Abort()
}

// AccountStatus is an account as GET /accounts lists it.
type AccountStatus struct {
	ID        string `json:"id"`
	Messenger string `json:"messenger"`
	Status    any    `json:"status"`
}

// Accounts returns every account's login state.
func (g *Gateway) Accounts() []AccountStatus {
	out := make([]AccountStatus, 0, len(g.accounts))
	for _, a := range g.accounts {
		out = append(out, AccountStatus{ID: a.cfg.ID, Messenger: a.cfg.Messenger, Status: a.status()})
	}
	return out
}

func (g *Gateway) listAccounts(c *gin.Context) {
	if g.cfg.AdminToken == "" || subtle.ConstantTimeCompare([]byte(bearerToken(c.Request)), []byte(g.cfg.AdminToken)) != 1 {
		unauthorized(c)
		return
	}
	c.JSON(http.StatusOK, g.Accounts())
}
