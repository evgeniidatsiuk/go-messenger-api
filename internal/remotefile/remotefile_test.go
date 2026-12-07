package remotefile

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetch(t *testing.T) {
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
		{"/big", "", "", ErrTooLarge},
		{"/missing", "", "", ErrFetch},
	}
	for _, tt := range tests {
		f, err := Fetch(ctx, srv.URL+tt.path)
		if !errors.Is(err, tt.err) {
			t.Errorf("%s: err = %v, want %v", tt.path, err, tt.err)
			continue
		}
		if err == nil && (f.Name != tt.name || f.Mime != tt.mime) {
			t.Errorf("%s: got %q %q, want %q %q", tt.path, f.Name, f.Mime, tt.name, tt.mime)
		}
	}
	if _, err := Fetch(ctx, "file:///etc/passwd"); !errors.Is(err, ErrFetch) {
		t.Errorf("non-http URL: err = %v", err)
	}
}
