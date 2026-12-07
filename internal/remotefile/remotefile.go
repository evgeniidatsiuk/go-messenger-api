// Package remotefile downloads a file a client points to by URL (a CRM's
// attachment), so a messenger can send it. Nothing is written to disk.
package remotefile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"time"
)

const (
	// MaxBytes bounds a downloaded file; it is held in memory while it is
	// uploaded to a messenger.
	MaxBytes     = 50 << 20
	fetchTimeout = time.Minute
)

var (
	ErrFetch    = errors.New("could not download the file")
	ErrTooLarge = fmt.Errorf("file is larger than %d MB", MaxBytes>>20)
)

// File is a downloaded file, held in memory.
type File struct {
	Name, Mime string
	Data       []byte
}

var client = &http.Client{Timeout: fetchTimeout}

// Fetch downloads rawURL, up to MaxBytes.
func Fetch(ctx context.Context, rawURL string) (File, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return File{}, fmt.Errorf("%w: not an http(s) URL", ErrFetch)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return File{}, fmt.Errorf("%w: %v", ErrFetch, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return File{}, fmt.Errorf("%w: %v", ErrFetch, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return File{}, fmt.Errorf("%w: server answered %d", ErrFetch, resp.StatusCode)
	}
	if resp.ContentLength > MaxBytes {
		return File{}, ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		return File{}, fmt.Errorf("%w: %v", ErrFetch, err)
	}
	if len(data) > MaxBytes {
		return File{}, ErrTooLarge
	}

	f := File{Data: data, Name: path.Base(u.Path)}
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil && params["filename"] != "" {
		f.Name = params["filename"]
	}
	if f.Name == "" || f.Name == "/" || f.Name == "." {
		f.Name = "file"
	}
	f.Mime, _, _ = mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if f.Mime == "" || f.Mime == "application/octet-stream" {
		f.Mime, _, _ = mime.ParseMediaType(http.DetectContentType(data))
	}
	return f, nil
}
