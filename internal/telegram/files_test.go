package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gotd/td/tg"
)

func TestFetchFile(t *testing.T) {
	t.Parallel()
	pdf := []byte("%PDF-1.4 tiny")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/docs/invoice.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(pdf)
		case "/download":
			w.Header().Set("Content-Disposition", `attachment; filename="Звіт.xlsx"`)
			w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
			_, _ = w.Write([]byte("xlsx"))
		case "/sniff":
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n rest")) // no Content-Type: detected
		case "/big":
			w.Header().Set("Content-Length", "999999999")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ctx := context.Background()

	tests := []struct {
		path, name, mime string
		err              error
	}{
		{"/docs/invoice.pdf", "invoice.pdf", "application/pdf", nil},
		{"/download", "Звіт.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", nil},
		{"/sniff", "sniff", "image/png", nil},
		{"/big", "", "", ErrFileTooLarge},
		{"/missing", "", "", ErrFileFetch},
	}
	for _, tt := range tests {
		f, err := fetchFile(ctx, srv.URL+tt.path)
		if !errors.Is(err, tt.err) {
			t.Errorf("%s: err = %v, want %v", tt.path, err, tt.err)
			continue
		}
		if err == nil && (f.name != tt.name || f.mime != tt.mime) {
			t.Errorf("%s: got %q %q, want %q %q", tt.path, f.name, f.mime, tt.name, tt.mime)
		}
	}
	if _, err := fetchFile(ctx, "file:///etc/passwd"); !errors.Is(err, ErrFileFetch) {
		t.Errorf("non-http URL: err = %v", err)
	}
}

func TestMediaURLSigning(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	s := newTestService(t)
	s.cfg.PublicURL = "https://msg.example.com/"

	u := s.mediaURL(42, 7)
	if !strings.HasPrefix(u, "https://msg.example.com/telegram/media/42/7?sig=") {
		t.Fatalf("url = %s", u)
	}
	if s.mediaSig(42, 7) == s.mediaSig(42, 8) || s.mediaSig(42, 7) == s.mediaSig(43, 7) {
		t.Error("signature must depend on peer and message")
	}

	r := gin.New()
	r.GET("/telegram/media/:peer/:id", s.serveMedia)
	for _, path := range []string{
		"/telegram/media/42/7?sig=forged",
		"/telegram/media/42/8?sig=" + s.mediaSig(42, 7), // valid sig for another message
		"/telegram/media/42/7",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, w.Code)
		}
	}
	// A valid signature gets past the check (then fails: not connected in tests).
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/telegram/media/42/7?sig="+s.mediaSig(42, 7), nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("valid sig = %d, want 503 (not connected)", w.Code)
	}

	s.cfg.PublicURL = ""
	if s.mediaURL(42, 7) != "" {
		t.Error("no public URL configured: no media URL")
	}
}

func TestFileOf(t *testing.T) {
	t.Parallel()
	photo := &tg.Message{ID: 5, Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1, Sizes: []tg.PhotoSizeClass{
		&tg.PhotoStrippedSize{Type: "i"},
		&tg.PhotoSize{Type: "m", Size: 10_000},
		&tg.PhotoSizeProgressive{Type: "y", Sizes: []int{5_000, 90_000}},
		&tg.PhotoSize{Type: "x", Size: 40_000},
	}}}}
	f, ok := fileOf(photo)
	if !ok || f.size != 90_000 || f.mime != "image/jpeg" || f.loc.(*tg.InputPhotoFileLocation).ThumbSize != "y" {
		t.Fatalf("photo: %+v %v", f, ok)
	}

	doc := &tg.Message{ID: 6, Media: doc("application/pdf", 2048, &tg.DocumentAttributeFilename{FileName: "a.pdf"})}
	if f, ok := fileOf(doc); !ok || f.name != "a.pdf" || f.size != 2048 || f.mime != "application/pdf" {
		t.Fatalf("document: %+v %v", f, ok)
	}
	if _, ok := fileOf(&tg.Message{Media: &tg.MessageMediaGeo{}}); ok {
		t.Error("a location has no file")
	}
}
