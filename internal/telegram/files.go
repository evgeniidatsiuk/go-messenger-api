package telegram

// Files, both ways, without storing them: sends download a file from a URL
// and upload it to Telegram; media URLs stream a message's file from Telegram
// on request. Media URLs are signed, so they work without the API token
// (a CRM shows them in a browser) but cannot be guessed.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
)

const (
	// MaxFileBytes bounds a file sent from a URL. It is held in memory while
	// uploading. Telegram itself allows up to 2 GB.
	MaxFileBytes  = 50 << 20
	fetchTimeout  = time.Minute
	captionMaxLen = 1024
)

var (
	ErrFileFetch    = errors.New("could not download the file")
	ErrFileTooLarge = fmt.Errorf("file is larger than %d MB", MaxFileBytes>>20)
)

type fetchedFile struct {
	name, mime string
	data       []byte
}

var fileClient = &http.Client{Timeout: fetchTimeout}

// fetchFile downloads rawURL, up to MaxFileBytes.
func fetchFile(ctx context.Context, rawURL string) (fetchedFile, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fetchedFile{}, fmt.Errorf("%w: not an http(s) URL", ErrFileFetch)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fetchedFile{}, fmt.Errorf("%w: %v", ErrFileFetch, err)
	}
	resp, err := fileClient.Do(req)
	if err != nil {
		return fetchedFile{}, fmt.Errorf("%w: %v", ErrFileFetch, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fetchedFile{}, fmt.Errorf("%w: server answered %d", ErrFileFetch, resp.StatusCode)
	}
	if resp.ContentLength > MaxFileBytes {
		return fetchedFile{}, ErrFileTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxFileBytes+1))
	if err != nil {
		return fetchedFile{}, fmt.Errorf("%w: %v", ErrFileFetch, err)
	}
	if len(data) > MaxFileBytes {
		return fetchedFile{}, ErrFileTooLarge
	}

	f := fetchedFile{data: data, name: path.Base(u.Path)}
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil && params["filename"] != "" {
		f.name = params["filename"]
	}
	if f.name == "" || f.name == "/" || f.name == "." {
		f.name = "file"
	}
	f.mime, _, _ = mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if f.mime == "" || f.mime == "application/octet-stream" {
		f.mime, _, _ = mime.ParseMediaType(http.DetectContentType(data))
	}
	return f, nil
}

// inputMedia uploads f and describes it for messages.sendMedia: common image
// types go as photos, everything else as a document with its file name.
func (s *Service) inputMedia(ctx context.Context, f fetchedFile) (tg.InputMediaClass, error) {
	file, err := uploader.NewUploader(s.client.API()).FromBytes(ctx, f.name, f.data)
	if err != nil {
		return nil, fmt.Errorf("upload file: %w", err)
	}
	switch f.mime {
	case "image/jpeg", "image/png", "image/webp":
		return &tg.InputMediaUploadedPhoto{File: file}, nil
	}
	return &tg.InputMediaUploadedDocument{
		File:       file,
		MimeType:   f.mime,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: f.name}},
	}, nil
}

// ---- media URLs ----

// mediaSig signs a media URL so it cannot be forged or guessed.
func (s *Service) mediaSig(peerID int64, msgID int) string {
	m := hmac.New(sha256.New, s.mediaSecret)
	fmt.Fprintf(m, "media:%d:%d", peerID, msgID)
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// mediaURL is where a message's file can be downloaded, or "" when the
// public URL is not configured.
func (s *Service) mediaURL(peerID int64, msgID int) string {
	if s.cfg.PublicURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/telegram/media/%d/%d?sig=%s",
		strings.TrimRight(s.cfg.PublicURL, "/"), peerID, msgID, s.mediaSig(peerID, msgID))
}

// downloadable reports whether a media type has a file behind it.
func downloadable(m *Media) bool {
	switch m.Type {
	case "photo", "video", "video_note", "animation", "voice", "audio", "sticker", "document":
		return true
	}
	return false
}

// largestPhotoSize returns the type and byte size of a photo's biggest size.
func largestPhotoSize(p *tg.Photo) (string, int) {
	var typ string
	var max int
	for _, sc := range p.Sizes {
		switch s := sc.(type) {
		case *tg.PhotoSize:
			if s.Size > max {
				typ, max = s.Type, s.Size
			}
		case *tg.PhotoSizeProgressive:
			if n := len(s.Sizes); n > 0 && s.Sizes[n-1] > max {
				typ, max = s.Type, s.Sizes[n-1]
			}
		}
	}
	return typ, max
}

type mediaFile struct {
	loc  tg.InputFileLocationClass
	mime string
	name string
	size int64
}

// fileOf finds the downloadable file of a message.
func fileOf(m *tg.Message) (mediaFile, bool) {
	switch md := m.Media.(type) {
	case *tg.MessageMediaPhoto:
		p, ok := md.Photo.(*tg.Photo)
		if !ok {
			return mediaFile{}, false
		}
		typ, size := largestPhotoSize(p)
		if typ == "" {
			return mediaFile{}, false
		}
		return mediaFile{
			loc:  &tg.InputPhotoFileLocation{ID: p.ID, AccessHash: p.AccessHash, FileReference: p.FileReference, ThumbSize: typ},
			mime: "image/jpeg", name: fmt.Sprintf("photo_%d.jpg", m.ID), size: int64(size),
		}, true
	case *tg.MessageMediaDocument:
		d, ok := md.Document.(*tg.Document)
		if !ok {
			return mediaFile{}, false
		}
		f := mediaFile{
			loc:  &tg.InputDocumentFileLocation{ID: d.ID, AccessHash: d.AccessHash, FileReference: d.FileReference},
			mime: d.MimeType, name: fmt.Sprintf("file_%d", m.ID), size: d.Size,
		}
		for _, a := range d.Attributes {
			if fn, ok := a.(*tg.DocumentAttributeFilename); ok && fn.FileName != "" {
				f.name = fn.FileName
			}
		}
		return f, true
	}
	return mediaFile{}, false
}

// serveMedia streams a message's file from Telegram: GET /telegram/media/:peer/:id?sig=…
func (s *Service) serveMedia(c *gin.Context) {
	peerID, err1 := strconv.ParseInt(c.Param("peer"), 10, 64)
	msgID, err2 := strconv.Atoi(c.Param("id"))
	if err1 != nil || err2 != nil ||
		!hmac.Equal([]byte(c.Query("sig")), []byte(s.mediaSig(peerID, msgID))) {
		c.JSON(http.StatusNotFound, gin.H{"message": "not found"})
		return
	}
	if err := s.authorized(); err != nil {
		writeError(c, err)
		return
	}
	ctx := c.Request.Context()
	res, err := s.client.API().MessagesGetMessages(ctx, []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}})
	if err != nil {
		writeError(c, messageErr("get message", err))
		return
	}
	var file mediaFile
	found := false
	if mod, ok := res.AsModified(); ok {
		for _, mc := range mod.GetMessages() {
			if m, ok := mc.(*tg.Message); ok && m.ID == msgID {
				if p, ok := privatePeer(m.PeerID); ok && p == peerID {
					file, found = fileOf(m)
				}
			}
		}
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"message": "message or file not found"})
		return
	}

	c.Header("Content-Type", file.mime)
	c.Header("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": file.name}))
	c.Header("Cache-Control", "private, max-age=86400")
	if file.size > 0 {
		c.Header("Content-Length", strconv.FormatInt(file.size, 10))
	}
	c.Status(http.StatusOK)
	// Streamed straight through; nothing is written to disk.
	if _, err := downloader.NewDownloader().Download(s.client.API(), file.loc).Stream(ctx, c.Writer); err != nil {
		s.log.Warn("media download failed", "peer", peerID, "message", msgID, "err", err)
	}
}
