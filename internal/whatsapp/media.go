package whatsapp

// Files, both ways, without storing them. Sends download a file from a URL
// and upload it, encrypted, to WhatsApp's media servers. Received media is
// fetched again on each request to its media URL.
//
// WhatsApp cannot look a message up by ID, so a media URL carries what is
// needed to download and decrypt the file (its server path and keys). That
// is sealed with AES-GCM under the media secret: the URL cannot be forged or
// read, and works without the API token, like Telegram's signed links.
// WhatsApp deletes media from its servers after a while (weeks), after which
// the link answers 410 Gone.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"

	"github.com/evgeniidatsiuk/go-messenger-api/internal/remotefile"
)

// Media describes what a message carries besides text.
type Media struct {
	// Type is one of: photo, video, animation, video_note, voice, audio,
	// sticker, document, location, contact, poll, other.
	Type     string  `json:"type"`
	FileName string  `json:"file_name,omitempty"`
	MimeType string  `json:"mime_type,omitempty"`
	Size     int64   `json:"size,omitempty"`     // bytes
	Duration float64 `json:"duration,omitempty"` // seconds, for audio and video
	// URL downloads the file (fetched from WhatsApp on request, no token
	// needed). Set when the server's public URL is configured.
	URL string `json:"url,omitempty"`
}

// fileMeta is the downloadable part of a media message.
type fileMeta interface {
	whatsmeow.DownloadableMessage
	GetMimetype() string
	GetFileLength() uint64
}

// mediaOf finds the media in m: its description and, for files, what is
// needed to download it.
func mediaOf(m *waE2E.Message) (*Media, fileMeta, whatsmeow.MediaType) {
	switch {
	case m.GetImageMessage() != nil:
		f := m.GetImageMessage()
		return &Media{Type: "photo"}, f, whatsmeow.MediaImage
	case m.GetVideoMessage() != nil:
		f := m.GetVideoMessage()
		t := "video"
		if f.GetGifPlayback() {
			t = "animation"
		}
		return &Media{Type: t, Duration: float64(f.GetSeconds())}, f, whatsmeow.MediaVideo
	case m.GetPtvMessage() != nil:
		f := m.GetPtvMessage()
		return &Media{Type: "video_note", Duration: float64(f.GetSeconds())}, f, whatsmeow.MediaVideo
	case m.GetAudioMessage() != nil:
		f := m.GetAudioMessage()
		t := "audio"
		if f.GetPTT() {
			t = "voice"
		}
		return &Media{Type: t, Duration: float64(f.GetSeconds())}, f, whatsmeow.MediaAudio
	case m.GetDocumentMessage() != nil:
		f := m.GetDocumentMessage()
		return &Media{Type: "document", FileName: f.GetFileName()}, f, whatsmeow.MediaDocument
	case m.GetStickerMessage() != nil:
		f := m.GetStickerMessage()
		return &Media{Type: "sticker"}, f, whatsmeow.MediaImage
	case m.GetLocationMessage() != nil, m.GetLiveLocationMessage() != nil:
		return &Media{Type: "location"}, nil, ""
	case m.GetContactMessage() != nil, m.GetContactsArrayMessage() != nil:
		return &Media{Type: "contact"}, nil, ""
	case m.GetPollCreationMessage() != nil, m.GetPollCreationMessageV2() != nil, m.GetPollCreationMessageV3() != nil:
		return &Media{Type: "poll"}, nil, ""
	}
	return nil, nil, ""
}

func newMedia(m *waE2E.Message) *Media {
	md, f, _ := mediaOf(m)
	if md != nil && f != nil {
		md.MimeType, md.Size = f.GetMimetype(), int64(f.GetFileLength())
	}
	return md
}

// attachMediaURL sets msg.Media.URL for a downloadable file.
func (s *Service) attachMediaURL(msg *Message, m *waE2E.Message) {
	if msg.Media == nil || s.cfg.PublicURL == "" {
		return
	}
	_, f, mt := mediaOf(m)
	if f == nil || f.GetDirectPath() == "" {
		return
	}
	name := msg.Media.FileName
	if name == "" {
		name = msg.Media.Type + "-" + msg.ID + extensionFor(f.GetMimetype())
	}
	ref := mediaRef{kind: mt, path: f.GetDirectPath(), key: f.GetMediaKey(), sha: f.GetFileSHA256(),
		encSHA: f.GetFileEncSHA256(), mime: f.GetMimetype()}
	msg.Media.URL = strings.TrimRight(s.cfg.PublicURL, "/") + "/whatsapp/media/" + s.sealMedia(ref) + "/" + url.PathEscape(name)
}

func extensionFor(mimeType string) string {
	base, _, _ := mime.ParseMediaType(mimeType)
	switch base { // the common ones, which mime.ExtensionsByType gets wrong or misses
	case "image/jpeg":
		return ".jpg"
	case "audio/ogg":
		return ".ogg"
	case "video/mp4":
		return ".mp4"
	case "image/webp":
		return ".webp"
	}
	if exts, _ := mime.ExtensionsByType(base); len(exts) > 0 {
		return exts[0]
	}
	return ""
}

// ---- sealed media references ----

type mediaRef struct {
	kind             whatsmeow.MediaType
	path             string
	key, sha, encSHA []byte
	mime             string
}

var mediaKinds = []whatsmeow.MediaType{whatsmeow.MediaImage, whatsmeow.MediaVideo, whatsmeow.MediaAudio, whatsmeow.MediaDocument}

var errBadMediaRef = errors.New("invalid media reference")

func (r mediaRef) marshal() []byte {
	kind := byte(0)
	for i, k := range mediaKinds {
		if k == r.kind {
			kind = byte(i)
		}
	}
	b := []byte{kind}
	for _, f := range [][]byte{r.key, r.sha, r.encSHA, []byte(r.path), []byte(r.mime)} {
		b = binary.AppendUvarint(b, uint64(len(f)))
		b = append(b, f...)
	}
	return b
}

func unmarshalMediaRef(b []byte) (mediaRef, error) {
	if len(b) == 0 || int(b[0]) >= len(mediaKinds) {
		return mediaRef{}, errBadMediaRef
	}
	r := mediaRef{kind: mediaKinds[b[0]]}
	b = b[1:]
	fields := make([][]byte, 5)
	for i := range fields {
		n, w := binary.Uvarint(b)
		if w <= 0 || uint64(len(b)-w) < n {
			return mediaRef{}, errBadMediaRef
		}
		fields[i], b = b[w:w+int(n)], b[w+int(n):]
	}
	r.key, r.sha, r.encSHA, r.path, r.mime = fields[0], fields[1], fields[2], string(fields[3]), string(fields[4])
	if !strings.HasPrefix(r.path, "/") {
		return mediaRef{}, errBadMediaRef
	}
	return r, nil
}

func (s *Service) mediaAEAD() cipher.AEAD {
	k := sha256.Sum256(append([]byte("whatsapp-media:"), s.mediaSecret...))
	block, _ := aes.NewCipher(k[:]) // a 32-byte key cannot fail
	aead, _ := cipher.NewGCM(block)
	return aead
}

func (s *Service) sealMedia(r mediaRef) string {
	aead := s.mediaAEAD()
	nonce := make([]byte, aead.NonceSize())
	_, _ = rand.Read(nonce)
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, r.marshal(), nil))
}

func (s *Service) openMedia(token string) (mediaRef, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	aead := s.mediaAEAD()
	if err != nil || len(raw) < aead.NonceSize() {
		return mediaRef{}, errBadMediaRef
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], nil)
	if err != nil {
		return mediaRef{}, errBadMediaRef
	}
	return unmarshalMediaRef(plain)
}

// serveMedia answers GET /whatsapp/media/:token/:name.
func (s *Service) serveMedia(c *gin.Context) {
	ref, err := s.openMedia(c.Param("token"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"message": "not found"})
		return
	}
	_, net, err := s.authorized()
	if err != nil {
		writeError(c, err)
		return
	}
	data, err := net.DownloadMediaWithPath(c.Request.Context(), ref.path, ref.encSHA, ref.sha, ref.key, ref.kind, "", false)
	switch {
	case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404), errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410):
		c.JSON(http.StatusGone, gin.H{"message": "WhatsApp no longer has this file"})
		return
	case err != nil:
		writeError(c, fmt.Errorf("download: %w", err))
		return
	}
	ct := ref.mime
	if ct == "" {
		ct = http.DetectContentType(data)
	}
	name := c.Param("name")
	c.Header("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	c.Header("Content-Length", strconv.Itoa(len(data)))
	c.Header("Cache-Control", "private, max-age=3600")
	c.Data(http.StatusOK, ct, data)
}

// ---- outgoing files ----

// fileMessage uploads f and wraps it in the matching message type: images
// as photos, video, audio, anything else as a document with its file name.
func (s *Service) fileMessage(ctx context.Context, net transport, f remotefile.File, caption string) (*waE2E.Message, error) {
	kind := whatsmeow.MediaDocument
	switch {
	case f.Mime == "image/jpeg" || f.Mime == "image/png":
		kind = whatsmeow.MediaImage
	case f.Mime == "video/mp4":
		kind = whatsmeow.MediaVideo
	case strings.HasPrefix(f.Mime, "audio/") && caption == "": // audio has no caption
		kind = whatsmeow.MediaAudio
	}
	up, err := net.Upload(ctx, f.Data, kind)
	if err != nil {
		return nil, fmt.Errorf("upload file: %w", err)
	}
	size := uint64(len(f.Data))
	var capt *string
	if caption != "" {
		capt = new(caption)
	}
	switch kind {
	case whatsmeow.MediaImage:
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Caption: capt, Mimetype: new(f.Mime), URL: new(up.URL), DirectPath: new(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: new(size),
		}}, nil
	case whatsmeow.MediaVideo:
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Caption: capt, Mimetype: new(f.Mime), URL: new(up.URL), DirectPath: new(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: new(size),
		}}, nil
	case whatsmeow.MediaAudio:
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
			Mimetype: new(f.Mime), URL: new(up.URL), DirectPath: new(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: new(size),
		}}, nil
	}
	name := f.Name
	if path.Ext(name) == "" {
		name += extensionFor(f.Mime)
	}
	return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
		Caption: capt, FileName: new(name), Title: new(name), Mimetype: new(f.Mime), URL: new(up.URL),
		DirectPath: new(up.DirectPath), MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256,
		FileSHA256: up.FileSHA256, FileLength: new(size),
	}}, nil
}
