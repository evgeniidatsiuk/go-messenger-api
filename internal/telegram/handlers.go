package telegram

import (
	"context"
	"crypto/subtle"
	"errors"
	"image/png"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tgerr"
	"rsc.io/qr"
)

// RegisterRoutes mounts the Telegram API on r. If apiToken is non-empty,
// every request must send "Authorization: Bearer <apiToken>".
func (s *Service) RegisterRoutes(r gin.IRouter, apiToken string) {
	g := r.Group("/telegram")

	// The login page is opened in a browser, so it takes the token as a query
	// parameter and passes it on to its own fetches.
	g.GET("/login", s.requireToken(apiToken), s.loginPage)

	api := g.Group("", s.requireToken(apiToken))
	api.GET("/login/status", s.getStatus)
	api.POST("/login/qr", s.startLogin)
	api.GET("/login/qr.png", s.qrImage)
	api.POST("/login/password", s.submitPassword)
	api.POST("/logout", s.logout)

	api.GET("/dialogs", s.listDialogs)
	api.GET("/dialogs/:peer/messages", s.listMessages)
	api.POST("/dialogs/:peer/messages", s.sendMessage)
	api.PATCH("/dialogs/:peer/messages/:id", s.editMessage)
	api.DELETE("/dialogs/:peer/messages/:id", s.deleteMessage)
	api.PUT("/dialogs/:peer/messages/:id/reaction", s.setReaction)
	api.DELETE("/dialogs/:peer/messages/:id/reaction", s.removeReaction)

	api.POST("/webhooks", s.createWebhook)
	api.GET("/webhooks", s.listWebhooks)
	api.DELETE("/webhooks/:id", s.deleteWebhook)

	// Signed links, opened without the API token (e.g. by a CRM's browser).
	g.GET("/media/:peer/:id", s.serveMedia)

	s.registerEchatRoutes(r, apiToken)
}

func (s *Service) requireToken(token string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if token == "" {
			return
		}
		got := c.Query("token")
		if h := c.GetHeader("Authorization"); len(h) > 7 && h[:7] == "Bearer " {
			got = h[7:]
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "invalid or missing API token"})
		}
	}
}

// writeError maps service errors to HTTP status codes in one place.
func writeError(c *gin.Context, err error) {
	status := http.StatusBadGateway // Telegram call failed
	switch {
	case errors.Is(err, ErrNotReady):
		status = http.StatusServiceUnavailable
	case errors.Is(err, ErrNotAuthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, ErrNoPasswordWait):
		status = http.StatusConflict
	case errors.Is(err, auth.ErrPasswordInvalid):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, ErrPeerNotFound), errors.Is(err, ErrSubscriptionNotFound), errors.Is(err, ErrMessageNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrInvalidMessage), errors.Is(err, ErrFileFetch), errors.Is(err, ErrFileTooLarge):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, ErrInvalidReaction):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, ErrNotAllowed):
		status = http.StatusForbidden
	case errors.Is(err, ErrInvalidWebhookURL):
		status = http.StatusBadRequest
	case errors.Is(err, ErrTooManySubscriptions):
		status = http.StatusConflict
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
	case errors.Is(err, ErrBusy):
		status = http.StatusTooManyRequests
		c.Header("Retry-After", "30")
	}
	if d, ok := tgerr.AsFloodWait(err); ok {
		status = http.StatusTooManyRequests
		c.Header("Retry-After", strconv.Itoa(int(d.Seconds())))
	}
	c.JSON(status, gin.H{"message": err.Error()})
}

func (s *Service) getStatus(c *gin.Context) { c.JSON(http.StatusOK, s.Status()) }

func (s *Service) startLogin(c *gin.Context) {
	st, err := s.StartLogin()
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, st)
}

func (s *Service) qrImage(c *gin.Context) {
	tok, ok := s.QRToken()
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"message": "no QR code is being shown; POST /telegram/login/qr first"})
		return
	}
	img, err := tok.Image(qr.M)
	if err != nil {
		writeError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Type", "image/png")
	_ = png.Encode(c.Writer, img)
}

func (s *Service) submitPassword(c *gin.Context) {
	var body struct {
		Password string `json:"password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	if err := s.SubmitPassword(ctx, body.Password); err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, s.Status())
}

func (s *Service) logout(c *gin.Context) {
	if err := s.Logout(c.Request.Context()); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func queryInt(c *gin.Context, name string, def, lo, hi int) (int, bool) {
	raw := c.Query(name)
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		c.JSON(http.StatusBadRequest, gin.H{"message": name + " must be an integer in [" +
			strconv.Itoa(lo) + ", " + strconv.Itoa(hi) + "]"})
		return 0, false
	}
	return n, true
}

func (s *Service) listDialogs(c *gin.Context) {
	limit, ok := queryInt(c, "limit", 50, 1, 100)
	if !ok {
		return
	}
	d, err := s.Dialogs(c.Request.Context(), limit)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, d)
}

func (s *Service) listMessages(c *gin.Context) {
	limit, ok := queryInt(c, "limit", 50, 1, 100)
	if !ok {
		return
	}
	before, ok := queryInt(c, "before_id", 0, 0, 1<<31-1)
	if !ok {
		return
	}
	msgs, err := s.History(c.Request.Context(), c.Param("peer"), limit, before)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, msgs)
}

func (s *Service) sendMessage(c *gin.Context) {
	var body struct {
		Text    string `json:"text" binding:"max=4096"`
		FileURL string `json:"file_url" binding:"omitempty,url,max=2048"`
		ReplyTo int    `json:"reply_to" binding:"min=0"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	if strings.TrimSpace(body.Text) == "" && body.FileURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"message": "text or file_url is required"})
		return
	}
	id, err := s.SendWith(c.Request.Context(), c.Param("peer"), body.Text, SendOptions{FileURL: body.FileURL, ReplyTo: body.ReplyTo})
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

// messageID parses the :id path parameter, answering 400 when it is invalid.
func messageID(c *gin.Context) (int, bool) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"message": "id must be a positive message ID"})
		return 0, false
	}
	return id, true
}

func (s *Service) editMessage(c *gin.Context) {
	id, ok := messageID(c)
	if !ok {
		return
	}
	var body struct {
		Text string `json:"text" binding:"required,max=4096"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	if err := s.Edit(c.Request.Context(), c.Param("peer"), id, body.Text); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) deleteMessage(c *gin.Context) {
	id, ok := messageID(c)
	if !ok {
		return
	}
	forEveryone, err := strconv.ParseBool(c.DefaultQuery("for_everyone", "false"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": "for_everyone must be true or false"})
		return
	}
	if err := s.Delete(c.Request.Context(), c.Param("peer"), id, forEveryone); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) setReaction(c *gin.Context) {
	id, ok := messageID(c)
	if !ok {
		return
	}
	var body struct {
		Emoji string `json:"emoji" binding:"required,max=32"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	if err := s.React(c.Request.Context(), c.Param("peer"), id, body.Emoji); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) removeReaction(c *gin.Context) {
	id, ok := messageID(c)
	if !ok {
		return
	}
	if err := s.React(c.Request.Context(), c.Param("peer"), id, ""); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) createWebhook(c *gin.Context) {
	var body struct {
		URL    string `json:"url" binding:"required,max=2048"`
		Peer   string `json:"peer" binding:"max=64"` // ID, @username, +phone; empty or "*" for all chats
		Format string `json:"format" binding:"omitempty,oneof=native echat"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	sub, err := s.Subscribe(c.Request.Context(), body.URL, body.Peer, body.Format)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusCreated, sub)
}

func (s *Service) listWebhooks(c *gin.Context) { c.JSON(http.StatusOK, s.Subscriptions()) }

func (s *Service) deleteWebhook(c *gin.Context) {
	if err := s.Unsubscribe(c.Param("id")); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) loginPage(c *gin.Context) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.String(http.StatusOK, loginHTML)
}

// loginHTML starts a QR login, keeps the code fresh, and asks for the 2FA
// password when Telegram requires it.
const loginHTML = `<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Telegram login</title>
<style>body{font-family:system-ui,sans-serif;max-width:640px;margin:24px auto;text-align:center}
img{width:min(90vw,80vh,560px);height:auto;image-rendering:pixelated;background:#fff;padding:16px}
#pw{display:none}</style></head>
<body>
<h2>Log in to Telegram</h2>
<p id="msg">Starting…</p>
<img id="qr" alt="">
<form id="pw"><input type="password" id="password" placeholder="2FA password" autofocus>
<button>Submit</button></form>
<p><small>On your phone: Telegram → Settings → Devices → Link Desktop Device</small></p>
<script>
const token = new URLSearchParams(location.search).get("token") || "";
const h = token ? {Authorization: "Bearer " + token} : {};
const $ = id => document.getElementById(id);
let lastURL = "";
async function call(method, path, body) {
  const r = await fetch("/telegram" + path, {method, headers: {...h, "Content-Type": "application/json"},
    body: body && JSON.stringify(body)});
  return {ok: r.ok, data: await r.json().catch(() => ({}))};
}
function render(s) {
  $("pw").style.display = s.state === "password_needed" ? "block" : "none";
  $("qr").style.display = s.state === "waiting_scan" ? "inline" : "none";
  if (s.state === "waiting_scan" && s.qr_url && s.qr_url !== lastURL) {
    lastURL = s.qr_url;
    $("qr").src = "/telegram/login/qr.png?token=" + encodeURIComponent(token) + "&t=" + Date.now();
  }
  $("msg").textContent = {
    connecting: "Connecting to Telegram…",
    waiting_scan: "Scan this code with the Telegram app on your phone.",
    password_needed: "Your account has two-step verification. Enter the password.",
    authorized: "Logged in as " + (s.user ? (s.user.first_name + (s.user.username ? " (@" + s.user.username + ")" : "")) : "?"),
    failed: "Login failed: " + (s.error || "unknown error") + ". Reload to try again.",
    logged_out: "Logged out.",
  }[s.state] || s.state;
}
async function tick() {
  const {data} = await call("GET", "/login/status");
  render(data);
  if (data.state !== "authorized" && data.state !== "failed") setTimeout(tick, 1500);
}
$("pw").onsubmit = async e => {
  e.preventDefault();
  const {ok, data} = await call("POST", "/login/password", {password: $("password").value});
  if (!ok) $("msg").textContent = data.message;
  $("password").value = "";
};
(async () => {
  const {ok, data} = await call("POST", "/login/qr");
  if (!ok) { $("msg").textContent = data.message; setTimeout(() => location.reload(), 2000); return; }
  render(data); tick();
})();
</script></body></html>`
