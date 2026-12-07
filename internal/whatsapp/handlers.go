package whatsapp

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"go.mau.fi/whatsmeow"
	"rsc.io/qr"
)

// RegisterRoutes mounts the WhatsApp API on r. If apiToken is non-empty,
// every request must send "Authorization: Bearer <apiToken>".
func (s *Service) RegisterRoutes(r gin.IRouter, apiToken string) {
	g := r.Group("/whatsapp")
	g.GET("/login", requireToken(apiToken), s.loginPage)

	api := g.Group("", requireToken(apiToken))
	api.GET("/login/status", s.getStatus)
	api.POST("/login/qr", s.startLogin)
	api.GET("/login/qr.png", s.qrImage)
	api.POST("/logout", s.logout)

	api.POST("/chats/:peer/messages", s.sendMessage)
	api.PATCH("/chats/:peer/messages/:id", s.editMessage)
	api.DELETE("/chats/:peer/messages/:id", s.deleteMessage)
	api.PUT("/chats/:peer/messages/:id/reaction", s.setReaction)
	api.DELETE("/chats/:peer/messages/:id/reaction", s.removeReaction)

	api.POST("/webhooks", s.createWebhook)
	api.GET("/webhooks", s.listWebhooks)
	api.DELETE("/webhooks/:id", s.deleteWebhook)

	// Sealed links, opened without the API token (e.g. by a CRM's browser).
	g.GET("/media/:token/:name", s.serveMedia)

	s.registerEchatRoutes(r, apiToken)
}

func requireToken(token string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if token == "" {
			return
		}
		got := c.Query("token")
		if h := c.GetHeader("Authorization"); strings.HasPrefix(h, "Bearer ") {
			got = h[len("Bearer "):]
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "invalid or missing API token"})
		}
	}
}

// writeError maps service errors to HTTP status codes in one place.
func writeError(c *gin.Context, err error) {
	status := http.StatusBadGateway // the WhatsApp call failed
	switch {
	case errors.Is(err, ErrNotReady):
		status = http.StatusServiceUnavailable
	case errors.Is(err, ErrNotAuthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, ErrNotOnWhatsApp), errors.Is(err, ErrMessageNotFound), errors.Is(err, ErrSubscriptionNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrInvalidPeer), errors.Is(err, ErrInvalidWebhookURL):
		status = http.StatusBadRequest
	case errors.Is(err, ErrInvalidMessage), errors.Is(err, ErrFileFetch), errors.Is(err, ErrFileTooLarge):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, ErrTooManySubscriptions):
		status = http.StatusConflict
	case errors.Is(err, ErrBusy):
		status = http.StatusTooManyRequests
		c.Header("Retry-After", "30")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, whatsmeow.ErrMessageTimedOut):
		status = http.StatusGatewayTimeout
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
	code, ok := s.QRCode()
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"message": "no QR code is being shown; POST /whatsapp/login/qr first"})
		return
	}
	img, err := qr.Encode(code, qr.M)
	if err != nil {
		writeError(c, err)
		return
	}
	img.Scale = 8
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "image/png", img.PNG())
}

func (s *Service) logout(c *gin.Context) {
	if err := s.Logout(c.Request.Context()); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) sendMessage(c *gin.Context) {
	var body struct {
		Text     string `json:"text" binding:"max=65536"`
		FileURL  string `json:"file_url" binding:"omitempty,url,max=2048"`
		ReplyTo  string `json:"reply_to" binding:"max=128"`
		ClientID string `json:"client_id" binding:"max=128"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	id, err := s.Send(c.Request.Context(), c.Param("peer"), body.Text,
		SendOptions{FileURL: body.FileURL, ReplyTo: body.ReplyTo, ClientID: body.ClientID})
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

func (s *Service) editMessage(c *gin.Context) {
	var body struct {
		Text string `json:"text" binding:"required,max=65536"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	if err := s.Edit(c.Request.Context(), c.Param("peer"), c.Param("id"), body.Text); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) deleteMessage(c *gin.Context) {
	if err := s.Delete(c.Request.Context(), c.Param("peer"), c.Param("id")); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) setReaction(c *gin.Context) {
	var body struct {
		Emoji string `json:"emoji" binding:"required,max=32"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	if err := s.React(c.Request.Context(), c.Param("peer"), c.Param("id"), body.Emoji); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) removeReaction(c *gin.Context) {
	if err := s.React(c.Request.Context(), c.Param("peer"), c.Param("id"), ""); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Service) createWebhook(c *gin.Context) {
	var body struct {
		URL    string `json:"url" binding:"required,max=2048"`
		Peer   string `json:"peer" binding:"max=64"` // +phone or JID; empty or "*" for all chats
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

// loginHTML starts a QR login and keeps the code fresh (WhatsApp rotates it
// every 20–60 seconds).
const loginHTML = `<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>WhatsApp login</title>
<style>body{font-family:system-ui,sans-serif;max-width:640px;margin:24px auto;text-align:center}
img{width:min(90vw,70vh,480px);height:auto;image-rendering:pixelated;background:#fff;padding:16px}</style></head>
<body>
<h2>Link WhatsApp</h2>
<p id="msg">Starting…</p>
<img id="qr" alt="">
<p><small>On your phone: WhatsApp → Settings → Linked devices → Link a device</small></p>
<script>
const token = new URLSearchParams(location.search).get("token") || "";
const h = token ? {Authorization: "Bearer " + token} : {};
const $ = id => document.getElementById(id);
let lastCode = "";
async function call(method, path) {
  const r = await fetch("/whatsapp" + path, {method, headers: h});
  return {ok: r.ok, data: await r.json().catch(() => ({}))};
}
function render(s) {
  $("qr").style.display = s.state === "waiting_scan" ? "inline" : "none";
  if (s.state === "waiting_scan" && s.qr_code && s.qr_code !== lastCode) {
    lastCode = s.qr_code;
    $("qr").src = "/whatsapp/login/qr.png?token=" + encodeURIComponent(token) + "&t=" + Date.now();
  }
  $("msg").textContent = {
    connecting: "Connecting to WhatsApp…",
    waiting_scan: "Scan this code with WhatsApp on your phone.",
    authorized: "Linked to " + (s.user ? ("+" + s.user.phone + (s.user.name ? " (" + s.user.name + ")" : "")) : "?"),
    failed: "Login failed: " + (s.error || "unknown error") + ". Reload to try again.",
    logged_out: "Not linked.",
  }[s.state] || s.state;
}
async function tick() {
  const {data} = await call("GET", "/login/status");
  render(data);
  if (data.state !== "authorized" && data.state !== "failed") setTimeout(tick, 1500);
}
(async () => {
  const {ok, data} = await call("POST", "/login/qr");
  if (!ok) { $("msg").textContent = data.message; setTimeout(() => location.reload(), 2000); return; }
  render(data); tick();
})();
</script></body></html>`
