package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

// Messengers an account can be.
const (
	Telegram = "telegram"
	WhatsApp = "whatsapp"
)

// Account is one linked messenger number, e.g. a store's Telegram.
type Account struct {
	// ID names the account in URLs and logs: lowercase letters, digits, dashes.
	ID        string `json:"id"`
	Messenger string `json:"messenger"` // telegram or whatsapp
	// APIToken authenticates this account's requests and selects the account:
	// the bearer token on /telegram and /whatsapp routes, the Api / Api-Key
	// header on e-chat routes. Each account needs its own.
	APIToken string `json:"api_token"`
	// EchatWebhookURL, if set, receives this account's events in e-chat's
	// format from startup (the CRM's /webhooks/telegram or /webhooks/whatsapp).
	EchatWebhookURL string `json:"echat_webhook_url,omitempty"`
	// SessionPath overrides where the session is kept (default under DataDir).
	SessionPath string `json:"session_path,omitempty"`
	// MediaSecret overrides the key of this account's media links (default:
	// the API token).
	MediaSecret string `json:"media_secret,omitempty"`
}

// Config is the whole gateway.
type Config struct {
	Accounts []Account `json:"accounts"`
	// DataDir holds sessions not given a path: <id>.session.json for
	// Telegram, <id>.whatsapp.db for WhatsApp.
	DataDir string `json:"data_dir,omitempty"`
	// PublicURL is this server's address as clients reach it; media links
	// are built from it. Empty: no media links.
	PublicURL string `json:"public_url,omitempty"`
	// AdminToken protects GET /accounts. Empty: the route is disabled.
	AdminToken string `json:"admin_token,omitempty"`

	TelegramAppID   int    `json:"telegram_app_id,omitempty"`
	TelegramAppHash string `json:"telegram_app_hash,omitempty"`
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// Validate checks the config and fills in defaults.
func (c *Config) Validate() error {
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	ids := map[string]bool{}
	tokens := map[string]string{}
	for i := range c.Accounts {
		a := &c.Accounts[i]
		switch {
		case !idPattern.MatchString(a.ID):
			return fmt.Errorf("account %q: id must be 1–40 lowercase letters, digits or dashes", a.ID)
		case ids[a.ID]:
			return fmt.Errorf("account %q: duplicate id", a.ID)
		case a.Messenger != Telegram && a.Messenger != WhatsApp:
			return fmt.Errorf("account %q: messenger must be %q or %q", a.ID, Telegram, WhatsApp)
		case len(a.APIToken) < 16:
			return fmt.Errorf("account %q: api_token must be at least 16 characters", a.ID)
		case tokens[a.APIToken] != "":
			return fmt.Errorf("account %q: api_token is also used by %q; each account needs its own", a.ID, tokens[a.APIToken])
		case a.Messenger == Telegram && (c.TelegramAppID == 0 || c.TelegramAppHash == ""):
			return fmt.Errorf("account %q: Telegram accounts need TELEGRAM_APP_ID and TELEGRAM_APP_HASH", a.ID)
		}
		ids[a.ID], tokens[a.APIToken] = true, a.ID
		if a.SessionPath == "" {
			name := a.ID + ".session.json"
			if a.Messenger == WhatsApp {
				name = a.ID + ".whatsapp.db"
			}
			a.SessionPath = filepath.Join(c.DataDir, name)
		}
		if a.MediaSecret == "" {
			a.MediaSecret = a.APIToken
		}
	}
	if len(c.Accounts) == 0 {
		return errors.New("no accounts configured")
	}
	return nil
}

// Load reads the accounts file at path, with Telegram app credentials,
// PUBLIC_URL and ADMIN_TOKEN taken from env when the file leaves them out.
func Load(path string, env func(string) string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
		return Config{}, fmt.Errorf("%s holds API tokens: make it readable by its owner only (chmod 600)", path)
	}
	c.fillFromEnv(env)
	return c, c.Validate()
}

// FromEnv is the single-account setup of earlier versions: one Telegram
// account from TELEGRAM_* and one WhatsApp account from WHATSAPP_*, with
// their existing session paths.
func FromEnv(env func(string) string) (Config, error) {
	var c Config
	c.fillFromEnv(env)
	if c.TelegramAppID != 0 && c.TelegramAppHash != "" {
		c.Accounts = append(c.Accounts, Account{
			ID: Telegram, Messenger: Telegram, APIToken: env("TELEGRAM_API_TOKEN"),
			EchatWebhookURL: env("TELEGRAM_ECHAT_WEBHOOK_URL"), MediaSecret: env("TELEGRAM_MEDIA_SECRET"),
			SessionPath: or(env("TELEGRAM_SESSION_PATH"), "telegram.session.json"),
		})
	}
	if on, _ := strconv.ParseBool(env("WHATSAPP_ENABLED")); on {
		c.Accounts = append(c.Accounts, Account{
			ID: WhatsApp, Messenger: WhatsApp, APIToken: env("WHATSAPP_API_TOKEN"),
			EchatWebhookURL: env("WHATSAPP_ECHAT_WEBHOOK_URL"), MediaSecret: env("WHATSAPP_MEDIA_SECRET"),
			SessionPath: or(env("WHATSAPP_STORE_PATH"), "whatsapp.db"),
		})
	}
	return c, c.Validate()
}

func (c *Config) fillFromEnv(env func(string) string) {
	if c.TelegramAppID == 0 {
		c.TelegramAppID, _ = strconv.Atoi(env("TELEGRAM_APP_ID"))
	}
	c.TelegramAppHash = or(c.TelegramAppHash, env("TELEGRAM_APP_HASH"))
	c.PublicURL = or(c.PublicURL, or(env("PUBLIC_URL"), or(env("TELEGRAM_PUBLIC_URL"), env("WHATSAPP_PUBLIC_URL"))))
	c.AdminToken = or(c.AdminToken, env("ADMIN_TOKEN"))
	c.DataDir = or(c.DataDir, env("DATA_DIR"))
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
