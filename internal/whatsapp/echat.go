package whatsapp

// e-chat compatibility: the WhatsApp part of the e-chat.tech API, so a
// client built for e-chat (easy_crm_backend) switches by changing its base
// URL from https://e-chat.tech/api/whatsapp/v1 to {this server}/echat/whatsapp/v1.
//
//   POST   /echat/whatsapp/v1/messages/send         header Api-Key: <WHATSAPP_API_TOKEN>
//   PUT    /echat/whatsapp/v1/messages/edit/:id
//   DELETE /echat/whatsapp/v1/messages/delete/:id
//
// e-chat's WhatsApp API is asynchronous: a request is answered SUCCESS once
// accepted, and its outcome arrives later as a webhook (outgoing_message_status,
// edited_message_status, deleted_message_status) with an e-chat status code.
// Sends are queued here the same way, which also lets pacing take its time
// without holding the client's request open.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/echat"
)

const (
	maxEchatJobs   = 200 // sends accepted but not carried out yet
	echatJobLimit  = 3 * time.Minute
	statusNotInUse = "The receiver number is not in use in WhatsApp"
)

type echatSendRequest struct {
	Number  echat.FlexString `json:"number"`
	Message struct {
		ID   echat.FlexString `json:"id"`
		Text string           `json:"text"`
		File string           `json:"file"`
	} `json:"message"`
	Contact struct {
		Number echat.FlexString `json:"number"`
	} `json:"contact"`
}

type echatChangeRequest struct {
	Number echat.FlexString `json:"number"`
	Text   string           `json:"text"`
}

type echatResponse struct {
	Status      string `json:"status"` // SUCCESS or ERROR
	MessageID   string `json:"message_id,omitempty"`
	Description string `json:"description,omitempty"`
}

func echatOK(c *gin.Context, id string) {
	c.JSON(http.StatusOK, echatResponse{Status: "SUCCESS", MessageID: id})
}

func echatError(c *gin.Context, description string) {
	c.JSON(http.StatusOK, echatResponse{Status: "ERROR", Description: description})
}

func (s *Service) registerEchatRoutes(r gin.IRouter, apiToken string) {
	g := r.Group("/echat/whatsapp/v1/messages", requireEchatKey(apiToken))
	g.POST("/send", s.echatSend)
	g.PUT("/edit/:id", s.echatEdit)
	g.DELETE("/delete/:id", s.echatDelete)
}

func requireEchatKey(token string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if token == "" {
			return
		}
		if subtle.ConstantTimeCompare([]byte(c.GetHeader("Api-Key")), []byte(token)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, echatResponse{Status: "ERROR", Description: echat.InvalidAPIKey})
		}
	}
}

// checkNumber verifies the request's "number" is this account.
func (s *Service) checkNumber(c *gin.Context, number echat.FlexString) bool {
	self := s.self()
	switch {
	case self == nil:
		echatError(c, echat.NeedActivation)
		return false
	case echat.Digits(string(number)) != self.Phone:
		echatError(c, echat.InvalidNumber)
		return false
	}
	return true
}

func (s *Service) echatSend(c *gin.Context) {
	var req echatSendRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		echatError(c, "Invalid request: "+err.Error())
		return
	}
	if !s.checkNumber(c, req.Number) {
		return
	}
	to := echat.Digits(string(req.Contact.Number))
	if _, _, err := parsePeer(to); err != nil {
		echatError(c, "Invalid receiver number")
		return
	}
	if req.Message.Text == "" && req.Message.File == "" {
		echatError(c, "Message text or file is required")
		return
	}
	clientID := string(req.Message.ID)
	if clientID == "" {
		clientID = uuid.NewString()
	}
	// The same ID again (a client retry) is not sent twice.
	if _, sent := s.clientMsgs.Get(clientID); sent {
		echatOK(c, clientID)
		return
	}
	if _, busy := s.pending.LoadOrStore(clientID, struct{}{}); busy {
		echatOK(c, clientID)
		return
	}
	select {
	case s.echatJobs <- struct{}{}:
	default:
		s.pending.Delete(clientID)
		echatError(c, echat.TooManyReqs)
		return
	}
	go s.runEchatSend(clientID, to, req.Message.Text, req.Message.File)
	echatOK(c, clientID)
}

// runEchatSend carries out an accepted send and reports its outcome.
func (s *Service) runEchatSend(clientID, to, text, file string) {
	defer func() { <-s.echatJobs }()
	defer s.pending.Delete(clientID)
	ctx, cancel := context.WithTimeout(s.runCtx, echatJobLimit)
	defer cancel()
	_, err := s.Send(ctx, "+"+to, text, SendOptions{FileURL: file, ClientID: clientID})
	if err != nil {
		s.log.Warn("whatsapp e-chat send failed", "client_id", clientID, "err", err)
	}
	s.reportDelivery(to, clientID, "send", err)
}

func (s *Service) echatEdit(c *gin.Context) {
	var req echatChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		echatError(c, "Invalid request: "+err.Error())
		return
	}
	if !s.checkNumber(c, req.Number) {
		return
	}
	clientID := c.Param("id")
	id, err := s.clientTarget(clientID)
	if err == nil {
		err = s.Edit(c.Request.Context(), "", id, req.Text)
	}
	if err != nil {
		echatError(c, echatDescription(err))
		return
	}
	info, _ := s.msgs.Get(id)
	s.reportDelivery(info.peerKey, clientID, "edit", nil)
	echatOK(c, clientID)
}

func (s *Service) echatDelete(c *gin.Context) {
	var req echatChangeRequest
	// The number is in the body of a DELETE; tolerate a client that omits it.
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			echatError(c, "Invalid request: "+err.Error())
			return
		}
		if !s.checkNumber(c, req.Number) {
			return
		}
	}
	clientID := c.Param("id")
	id, err := s.clientTarget(clientID)
	var key string
	if err == nil {
		info, _ := s.msgs.Get(id)
		key = info.peerKey
		err = s.Delete(c.Request.Context(), "", id)
	}
	if err != nil {
		echatError(c, echatDescription(err))
		return
	}
	s.reportDelivery(key, clientID, "delete", nil)
	echatOK(c, clientID)
}

// reportDelivery publishes the outcome of an accepted request.
func (s *Service) reportDelivery(peerKey, clientID, action string, err error) {
	code, desc := deliveryOf(err)
	var peer *Contact
	if peerKey != "" {
		peer = &Contact{JID: peerKey + "@s.whatsapp.net", Phone: peerKey}
	}
	s.hub.Publish(peerKey, Event{Type: EventMessageStatus, Peer: peer, ClientMessageID: clientID,
		Delivery: &Delivery{Action: action, Code: code, Description: desc}})
}

// deliveryOf maps a result to e-chat's WhatsApp status codes.
func deliveryOf(err error) (int, string) {
	switch {
	case err == nil:
		return 1, ""
	case errors.Is(err, ErrNotOnWhatsApp):
		return 2, statusNotInUse
	case errors.Is(err, ErrBusy):
		return 4, echat.TooManyReqs
	case errors.Is(err, ErrNotAuthorized), errors.Is(err, ErrNotReady):
		return 4, echat.NeedActivation
	}
	return 3, echatDescription(err)
}

// echatDescription maps a service error to e-chat's wording.
func echatDescription(err error) string {
	switch {
	case errors.Is(err, ErrNotOnWhatsApp):
		return statusNotInUse
	case errors.Is(err, ErrMessageNotFound):
		return "Message not found"
	case errors.Is(err, ErrBusy):
		return echat.TooManyReqs
	case errors.Is(err, ErrNotAuthorized), errors.Is(err, ErrNotReady):
		return echat.NeedActivation
	case errors.Is(err, ErrInvalidMessage), errors.Is(err, ErrInvalidPeer),
		errors.Is(err, ErrFileFetch), errors.Is(err, ErrFileTooLarge):
		return err.Error()
	}
	return echat.SendError
}

// ---- webhooks in e-chat's shape ----

type echatIncoming struct {
	Event     string `json:"event"` // incoming_message or outgoing_message
	Messenger string `json:"messenger"`
	Direction string `json:"direction"`
	Number    string `json:"number"` // this account
	Message   struct {
		MessageID string `json:"message_id"`
		Timestamp string `json:"timestamp"` // unix seconds
		Type      string `json:"type"`
		Text      string `json:"text"`
		File      string `json:"file,omitempty"` // download URL
	} `json:"message"`
	Contact struct {
		Number string `json:"number"`
		Name   string `json:"name"`
	} `json:"contact"`
}

type echatStatus struct {
	Event       string `json:"event"` // outgoing_message_status, edited_message_status, deleted_message_status
	Messenger   string `json:"messenger"`
	MessageID   string `json:"message_id"`
	Status      string `json:"status"`
	Description string `json:"description"`
}

var echatStatusEvents = map[string]string{
	"send": "outgoing_message_status", "edit": "edited_message_status", "delete": "deleted_message_status",
}

// encodeEchat renders an event as e-chat would. Messages sent through the
// e-chat API are reported by their status, not echoed back; edits, deletions
// and reactions have no e-chat webhook.
func (s *Service) encodeEchat(ev Event) ([]byte, bool) {
	switch ev.Type {
	case EventMessageStatus:
		if ev.ClientMessageID == "" || ev.Delivery == nil {
			return nil, false
		}
		b, err := json.Marshal(echatStatus{
			Event: echatStatusEvents[ev.Delivery.Action], Messenger: "whatsapp", MessageID: ev.ClientMessageID,
			Status: strconv.Itoa(ev.Delivery.Code), Description: ev.Delivery.Description,
		})
		return b, err == nil
	case EventMessageNew:
		if ev.ClientMessageID != "" || ev.Message == nil || ev.Peer == nil || ev.Peer.Phone == "" {
			return nil, false // sent through e-chat, or the number is hidden (LID)
		}
		self := s.self()
		if self == nil {
			return nil, false
		}
		m := ev.Message
		var out echatIncoming
		out.Event, out.Direction = "incoming_message", "incoming"
		if m.Outgoing {
			out.Event, out.Direction = "outgoing_message", "outgoing"
		}
		out.Messenger, out.Number = "whatsapp", self.Phone
		out.Message.MessageID = m.ID
		out.Message.Timestamp = strconv.FormatInt(m.Date.Unix(), 10)
		out.Message.Text = m.Text
		out.Message.Type = echatType(m.Media)
		if m.Media != nil {
			out.Message.File = m.Media.URL
		}
		out.Contact.Number, out.Contact.Name = ev.Peer.Phone, ev.Peer.Name
		b, err := json.Marshal(out)
		return b, err == nil
	}
	return nil, false
}

// echatType names a message's kind as e-chat does.
func echatType(m *Media) string {
	if m == nil {
		return "text"
	}
	switch m.Type {
	case "photo":
		return "image"
	case "video", "animation", "video_note":
		return "video"
	case "voice", "audio":
		return "audio"
	}
	return m.Type // document, sticker, location, contact, poll
}
