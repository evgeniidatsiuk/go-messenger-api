package gateway

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

const (
	tokenA = "token-of-store-a-0001"
	tokenB = "token-of-store-b-0002"
	tokenT = "token-of-telegram-0003"
	admin  = "admin-token-0000000"
)

func testGateway(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	g, err := New(Config{
		DataDir: t.TempDir(), PublicURL: "https://msg.example.com", AdminToken: admin,
		TelegramAppID: 1, TelegramAppHash: "hash",
		Accounts: []Account{
			{ID: "store-a", Messenger: WhatsApp, APIToken: tokenA},
			{ID: "store-b", Messenger: WhatsApp, APIToken: tokenB},
			{ID: "store-a-tg", Messenger: Telegram, APIToken: tokenT},
		},
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	g.Mount(r)
	return r
}

func do(r http.Handler, method, path string, headers ...string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestDispatchByToken(t *testing.T) {
	t.Parallel()
	r := testGateway(t)
	tests := []struct {
		name, method, path string
		headers            []string
		code               int
		body               string
	}{
		{"store A by bearer", "GET", "/whatsapp/login/status", []string{"Authorization", "Bearer " + tokenA}, 200, `"state"`},
		{"store B by query token", "GET", "/whatsapp/login/status?token=" + tokenB, nil, 200, `"state"`},
		{"unknown token", "GET", "/whatsapp/login/status", []string{"Authorization", "Bearer nope"}, 401, "invalid or missing API token"},
		{"no token", "GET", "/whatsapp/login/status", nil, 401, "invalid or missing API token"},
		{"Telegram token on WhatsApp", "GET", "/whatsapp/login/status", []string{"Authorization", "Bearer " + tokenT}, 401, ""},
		{"Telegram account", "GET", "/telegram/login/status", []string{"Authorization", "Bearer " + tokenT}, 200, `"state"`},
		// Reaching the account: it answers that it is not linked yet.
		{"e-chat WhatsApp key", "POST", "/echat/whatsapp/v1/messages/send", []string{"Api-Key", tokenB}, 200, "Number requires activation"},
		{"e-chat wrong key", "POST", "/echat/whatsapp/v1/messages/send", []string{"Api-Key", "nope"}, 401, "Invalid API key"},
		{"e-chat Telegram key", "POST", "/echat/telegram/api/SendMessage.php", []string{"Api", tokenT}, 200, `"status":"ERROR"`},
		// /a/<id>/… reaches the account, whose own routes still need the token.
		{"by id, no token", "GET", "/a/store-a/whatsapp/login/status", nil, 401, "invalid or missing API token"},
		{"by id, token", "GET", "/a/store-a/whatsapp/login/status?token=" + tokenA, nil, 200, `"state"`},
		{"by id, other store's token", "GET", "/a/store-a/whatsapp/login/status?token=" + tokenB, nil, 401, ""},
		{"by id, media link", "GET", "/a/store-a/whatsapp/media/forged/x.pdf", nil, 404, "not found"},
		{"unknown id", "GET", "/a/nope/whatsapp/login/status", nil, 404, "not found"},
		{"accounts without admin token", "GET", "/accounts", []string{"Authorization", "Bearer " + tokenA}, 401, ""},
		{"health", "GET", "/health", nil, 200, `"accounts":3`},
		{"accounts", "GET", "/accounts", []string{"Authorization", "Bearer " + admin}, 200, `"id":"store-b"`},
	}
	for _, tt := range tests {
		code, body := do(r, tt.method, tt.path, tt.headers...)
		if code != tt.code || !strings.Contains(body, tt.body) {
			t.Errorf("%s: %d %s, want %d containing %q", tt.name, code, body, tt.code, tt.body)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()
	ok := Account{ID: "a", Messenger: WhatsApp, APIToken: tokenA}
	tests := []struct {
		name string
		acc  []Account
		err  string
	}{
		{"none", nil, "no accounts"},
		{"bad id", []Account{{ID: "Store A", Messenger: WhatsApp, APIToken: tokenA}}, "id must be"},
		{"duplicate id", []Account{ok, {ID: "a", Messenger: WhatsApp, APIToken: tokenB}}, "duplicate id"},
		{"shared token", []Account{ok, {ID: "b", Messenger: WhatsApp, APIToken: tokenA}}, "each account needs its own"},
		{"short token", []Account{{ID: "a", Messenger: WhatsApp, APIToken: "short"}}, "at least 16"},
		{"messenger", []Account{{ID: "a", Messenger: "viber", APIToken: tokenA}}, "messenger must be"},
		{"telegram app", []Account{{ID: "a", Messenger: Telegram, APIToken: tokenA}}, "TELEGRAM_APP_ID"},
	}
	for _, tt := range tests {
		c := Config{Accounts: tt.acc}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%s: %v, want %q", tt.name, err, tt.err)
		}
	}
	c := Config{DataDir: "/var/lib/msg", Accounts: []Account{ok, {ID: "t", Messenger: Telegram, APIToken: tokenB}}, TelegramAppID: 1, TelegramAppHash: "h"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Accounts[0].SessionPath != "/var/lib/msg/a.whatsapp.db" || c.Accounts[1].SessionPath != "/var/lib/msg/t.session.json" || c.Accounts[0].MediaSecret != tokenA {
		t.Errorf("defaults: %+v", c.Accounts)
	}
}

func TestLoadAndFromEnv(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	// The single-account setup of earlier versions keeps its session paths.
	c, err := FromEnv(env(map[string]string{"TELEGRAM_APP_ID": "1", "TELEGRAM_APP_HASH": "h", "TELEGRAM_API_TOKEN": tokenT,
		"WHATSAPP_ENABLED": "true", "WHATSAPP_API_TOKEN": tokenA, "TELEGRAM_PUBLIC_URL": "https://x"}))
	if err != nil || len(c.Accounts) != 2 || c.Accounts[0].SessionPath != "telegram.session.json" ||
		c.Accounts[1].SessionPath != "whatsapp.db" || c.PublicURL != "https://x" {
		t.Fatalf("from env: %+v %v", c, err)
	}

	path := filepath.Join(t.TempDir(), "accounts.json")
	b, _ := json.Marshal(Config{Accounts: []Account{{ID: "shop", Messenger: WhatsApp, APIToken: tokenA}}})
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, env(nil)); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("readable by others: %v", err)
	}
	_ = os.Chmod(path, 0o600)
	if c, err := Load(path, env(map[string]string{"PUBLIC_URL": "https://y"})); err != nil || c.PublicURL != "https://y" || c.Accounts[0].ID != "shop" {
		t.Errorf("load: %+v %v", c, err)
	}
}
