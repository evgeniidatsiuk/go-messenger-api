package telegram

// e-chat compatibility: the Telegram part of the e-chat.tech API, so a client
// built for e-chat (easy_crm_backend) switches by changing its base URL.
//
//   POST /echat/telegram/api/SendMessage.php    header Api: <TELEGRAM_API_TOKEN>
//   POST /echat/telegram/api/EditMessage.php
//   POST /echat/telegram/api/DeleteMessage.php
//
// Webhooks in e-chat's shape come from a subscription with format "echat".

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gotd/td/tgerr"
)

// FormatEchat is e-chat's webhook JSON.
const FormatEchat = "echat"

// flexString accepts a JSON string or number; e-chat clients send IDs as both.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	if string(b) == "null" {
		return nil
	}
	*f = flexString(b)
	return nil
}

type echatRequest struct {
	User struct {
		Number flexString `json:"number"`
	} `json:"user"`
	Message struct {
		ID       flexString `json:"id"`
		Text     string     `json:"text"`
		FilePath string     `json:"file_path"`
		ReplyTo  flexString `json:"reply_to"`
	} `json:"message"`
	Receiver struct {
		ID       flexString `json:"id"`
		Username string     `json:"username"`
		Phone    flexString `json:"phone"`
	} `json:"receiver"`
}

type echatResponse struct {
	Status      string `json:"status"` // SUCCESS or ERROR
	MessageID   string `json:"message_id,omitempty"`
	TelegramID  string `json:"telegram_id,omitempty"`
	Description string `json:"description,omitempty"`
}

// e-chat error descriptions. Clients match on these words to choose between
// retrying and falling back to another channel, so keep them verbatim.
const (
	echatUserNotFound   = "User does not exist"
	echatTooManyReqs    = "Too many requests. try again later"
	echatSendError      = "Send error. Try again"
	echatNeedActivation = "Number requires activation"
	echatInvalidNumber  = "Invalid user number"
	echatInvalidAPIKey  = "Invalid API key"
)

func echatError(c *gin.Context, description string) {
	c.JSON(http.StatusOK, echatResponse{Status: "ERROR", Description: description})
}

// echatDescription maps a service error to e-chat's wording.
func echatDescription(err error) string {
	var rpc *tgerr.Error
	switch {
	case errors.Is(err, ErrPeerNotFound):
		return echatUserNotFound
	case errors.Is(err, ErrNotAuthorized), errors.Is(err, ErrNotReady):
		return echatNeedActivation
	case errors.Is(err, ErrMessageNotFound):
		return "Message not found"
	case errors.Is(err, ErrNotAllowed), errors.Is(err, ErrInvalidMessage),
		errors.Is(err, ErrFileFetch), errors.Is(err, ErrFileTooLarge):
		return err.Error()
	case errors.Is(err, ErrBusy), errors.As(err, &rpc) && (rpc.Code == 420 || rpc.IsType("PEER_FLOOD")):
		return echatTooManyReqs
	default:
		return echatSendError
	}
}

func digitsOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

func (s *Service) selfPhone() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.self == nil {
		return ""
	}
	return digitsOnly(s.self.Phone)
}

func (s *Service) registerEchatRoutes(r gin.IRouter, apiToken string) {
	g := r.Group("/echat/telegram/api", requireEchatKey(apiToken))
	g.POST("/SendMessage.php", s.echatSend)
	g.POST("/EditMessage.php", s.echatEdit)
	g.POST("/DeleteMessage.php", s.echatDelete)
}

// requireEchatKey checks e-chat's "Api" header against the API token.
func requireEchatKey(token string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if token == "" {
			return
		}
		if subtle.ConstantTimeCompare([]byte(c.GetHeader("Api")), []byte(token)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, echatResponse{Status: "ERROR", Description: echatInvalidAPIKey})
		}
	}
}

// bindEchat parses the body and checks user.number is this account.
func (s *Service) bindEchat(c *gin.Context) (echatRequest, bool) {
	var req echatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		echatError(c, "Invalid request: "+err.Error())
		return req, false
	}
	if err := s.authorized(); err != nil {
		echatError(c, echatDescription(err))
		return req, false
	}
	if self := s.selfPhone(); self == "" || digitsOnly(string(req.User.Number)) != self {
		echatError(c, echatInvalidNumber)
		return req, false
	}
	return req, true
}

func (s *Service) echatSend(c *gin.Context) {
	req, ok := s.bindEchat(c)
	if !ok {
		return
	}
	msg := req.Message
	if (strings.TrimSpace(msg.Text) == "" && msg.FilePath == "") || len(msg.Text) > 4096 {
		echatError(c, "Message text must be 1 to 4096 characters")
		return
	}
	clientID := string(msg.ID)
	if clientID != "" {
		if tgID, ok := s.clientMsgs.get(clientID); ok {
			// A retry of a send that went through: do not send it twice.
			c.JSON(http.StatusOK, echatResponse{Status: "SUCCESS", MessageID: clientID, TelegramID: strconv.Itoa(tgID)})
			return
		}
	}

	// Try the receiver's ID, then username, then phone.
	var candidates []string
	if id := strings.TrimSpace(string(req.Receiver.ID)); id != "" {
		candidates = append(candidates, id)
	}
	if u := strings.TrimPrefix(strings.TrimSpace(req.Receiver.Username), "@"); u != "" {
		candidates = append(candidates, "@"+u)
	}
	if p := digitsOnly(string(req.Receiver.Phone)); p != "" {
		candidates = append(candidates, "+"+p)
	}
	if len(candidates) == 0 {
		echatError(c, echatUserNotFound)
		return
	}
	replyTo, _ := strconv.Atoi(string(msg.ReplyTo))

	var (
		tgID int
		err  error
	)
	for _, peer := range candidates {
		tgID, err = s.SendWith(c.Request.Context(), peer, msg.Text, SendOptions{ReplyTo: replyTo, ClientID: clientID, FileURL: msg.FilePath})
		if !errors.Is(err, ErrPeerNotFound) {
			break // sent, or failed for a reason another identifier will not fix
		}
	}
	if err != nil {
		s.log.Warn("e-chat send failed", "err", err)
		echatError(c, echatDescription(err))
		return
	}
	if clientID == "" {
		clientID = strconv.Itoa(tgID)
	}
	c.JSON(http.StatusOK, echatResponse{Status: "SUCCESS", MessageID: clientID, TelegramID: strconv.Itoa(tgID)})
}

// peerAndIDRe matches "<peer>_<message>", the ID incoming webhooks carry.
var peerAndIDRe = regexp.MustCompile(`^(\d+)_(\d+)$`)

// echatTarget finds the chat and Telegram message for an e-chat message ID:
// the client's own ID from a send, or "<peer>_<message>" from a webhook.
func (s *Service) echatTarget(id string) (peer string, tgID int, ok bool) {
	if tgID, ok := s.clientMsgs.get(id); ok {
		if info, ok := s.msgs.get(tgID); ok && info.peerID != 0 {
			return strconv.FormatInt(info.peerID, 10), tgID, true
		}
	}
	if m := peerAndIDRe.FindStringSubmatch(id); m != nil {
		n, _ := strconv.Atoi(m[2])
		return m[1], n, true
	}
	return "", 0, false
}

func (s *Service) echatEdit(c *gin.Context) {
	req, ok := s.bindEchat(c)
	if !ok {
		return
	}
	if strings.TrimSpace(req.Message.Text) == "" {
		echatError(c, "Message text is required")
		return
	}
	peer, tgID, ok := s.echatTarget(string(req.Message.ID))
	if !ok {
		echatError(c, "Message not found")
		return
	}
	if err := s.Edit(c.Request.Context(), peer, tgID, req.Message.Text); err != nil {
		echatError(c, echatDescription(err))
		return
	}
	c.JSON(http.StatusOK, echatResponse{Status: "SUCCESS", MessageID: string(req.Message.ID), TelegramID: strconv.Itoa(tgID)})
}

func (s *Service) echatDelete(c *gin.Context) {
	req, ok := s.bindEchat(c)
	if !ok {
		return
	}
	peer, tgID, ok := s.echatTarget(string(req.Message.ID))
	if !ok {
		echatError(c, "Message not found")
		return
	}
	if err := s.Delete(c.Request.Context(), peer, tgID, true); err != nil {
		echatError(c, echatDescription(err))
		return
	}
	c.JSON(http.StatusOK, echatResponse{Status: "SUCCESS", MessageID: string(req.Message.ID), TelegramID: strconv.Itoa(tgID)})
}

// ---- webhooks in e-chat's shape ----

type echatSender struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Phone    string `json:"phone"`
	Username string `json:"username"`
}

type echatMessage struct {
	ID         string `json:"id"`
	TelegramID string `json:"telegram_id"`
	Datetime   string `json:"datetime"`
	Text       string `json:"text"`
	Type       string `json:"type"` // text or media
	FileName   string `json:"file_name,omitempty"`
	FileSize   string `json:"file_size,omitempty"`
	Media      string `json:"media,omitempty"` // download URL
	ReplyTo    string `json:"reply_to,omitempty"`
}

// echatIncoming is e-chat's IncomingMessage webhook, also used for messages
// sent from other devices (direction "outgoing") and for edits, which repeat
// the message with the same id.
type echatIncoming struct {
	Direction string       `json:"direction"` // incoming or outgoing
	Number    string       `json:"number"`    // this account's phone
	Sender    echatSender  `json:"sender"`    // the other side of the chat
	Message   echatMessage `json:"message"`
}

// echatStatus is e-chat's OutgoingMessageStatus webhook.
type echatStatus struct {
	MessageID      string `json:"message_id"` // the client's ID from SendMessage
	TelegramID     string `json:"telegram_id"`
	Number         string `json:"number"`
	DeliveryStatus string `json:"delivery_status"` // "1" delivered
}

// encodeEchat renders an event as e-chat would. Messages the client sent
// through SendMessage become a delivery status instead of an echo (it already
// has them), and their edits are skipped (it made them). Reactions and
// deletions have no e-chat counterpart.
func (s *Service) encodeEchat(ev Event) ([]byte, bool) {
	if ev.Message == nil || ev.Peer == nil {
		return nil, false
	}
	m, number := ev.Message, s.selfPhone()
	if ev.ClientMessageID != "" {
		if ev.Type != EventMessageNew {
			return nil, false
		}
		b, err := json.Marshal(echatStatus{
			MessageID: ev.ClientMessageID, TelegramID: strconv.Itoa(m.ID),
			Number: number, DeliveryStatus: "1",
		})
		return b, err == nil
	}
	if ev.Type != EventMessageNew && ev.Type != EventMessageEdited {
		return nil, false
	}

	p := ev.Peer
	sender := echatSender{
		ID:    strconv.FormatInt(p.ID, 10),
		Name:  strings.TrimSpace(p.FirstName + " " + p.LastName),
		Phone: digitsOnly(p.Phone),
	}
	if p.Username != "" {
		sender.Username = "@" + p.Username
	}
	out := echatIncoming{
		Direction: "incoming",
		Number:    number,
		Sender:    sender,
		Message: echatMessage{
			// "<peer>_<message>" is the ID easy_crm stores for Telegram
			// messages, so a repeated id is recognised as an edit.
			ID:         sender.ID + "_" + strconv.Itoa(m.ID),
			TelegramID: strconv.Itoa(m.ID),
			Datetime:   m.Date.In(time.UTC).Format(time.DateTime),
			Text:       m.Text,
			Type:       "text",
		},
	}
	if m.Outgoing {
		out.Direction = "outgoing"
	}
	if m.Media != nil {
		out.Message.Type = "media"
		out.Message.FileName = m.Media.FileName
		if m.Media.Size > 0 {
			out.Message.FileSize = strconv.FormatInt(m.Media.Size, 10)
		}
		out.Message.Media = m.Media.URL
	}
	if m.ReplyTo > 0 {
		out.Message.ReplyTo = strconv.Itoa(m.ReplyTo)
	}
	b, err := json.Marshal(out)
	return b, err == nil
}
