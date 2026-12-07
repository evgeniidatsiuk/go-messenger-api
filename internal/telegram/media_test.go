package telegram

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func doc(mime string, size int64, attrs ...tg.DocumentAttributeClass) *tg.MessageMediaDocument {
	return &tg.MessageMediaDocument{Document: &tg.Document{MimeType: mime, Size: size, Attributes: attrs}}
}

func TestNewMedia(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   tg.MessageMediaClass
		want *Media
	}{
		{"none", nil, nil},
		{"link preview", &tg.MessageMediaWebPage{}, nil},
		{"photo", &tg.MessageMediaPhoto{}, &Media{Type: "photo"}},
		{"file", doc("application/pdf", 1024, &tg.DocumentAttributeFilename{FileName: "a.pdf"}),
			&Media{Type: "document", FileName: "a.pdf", MimeType: "application/pdf", Size: 1024}},
		{"voice", doc("audio/ogg", 10, &tg.DocumentAttributeAudio{Voice: true, Duration: 3}),
			&Media{Type: "voice", MimeType: "audio/ogg", Size: 10, Duration: 3}},
		{"music", doc("audio/mpeg", 10, &tg.DocumentAttributeAudio{Duration: 200}),
			&Media{Type: "audio", MimeType: "audio/mpeg", Size: 10, Duration: 200}},
		{"video", doc("video/mp4", 10, &tg.DocumentAttributeVideo{Duration: 1.5}),
			&Media{Type: "video", MimeType: "video/mp4", Size: 10, Duration: 1.5}},
		{"round video", doc("video/mp4", 10, &tg.DocumentAttributeVideo{RoundMessage: true, Duration: 4}),
			&Media{Type: "video_note", MimeType: "video/mp4", Size: 10, Duration: 4}},
		{"gif", doc("video/mp4", 10, &tg.DocumentAttributeVideo{}, &tg.DocumentAttributeAnimated{}),
			&Media{Type: "animation", MimeType: "video/mp4", Size: 10}},
		{"sticker", doc("image/webp", 10, &tg.DocumentAttributeSticker{Alt: "😀"}, &tg.DocumentAttributeFilename{FileName: "sticker.webp"}),
			&Media{Type: "sticker", FileName: "sticker.webp", MimeType: "image/webp", Size: 10, Emoji: "😀"}},
		{"expired document", &tg.MessageMediaDocument{Document: &tg.DocumentEmpty{}}, &Media{Type: "document"}},
		{"location", &tg.MessageMediaGeo{}, &Media{Type: "location"}},
		{"dice", &tg.MessageMediaDice{Emoticon: "🎲"}, &Media{Type: "dice", Emoji: "🎲"}},
		{"unknown", &tg.MessageMediaGame{}, &Media{Type: "other"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := newMedia(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("newMedia = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestServiceChatIsNotForwarded(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()

	s := New(Config{AppID: 1, AppHash: "x", SessionPath: t.TempDir() + "/s.json"}, slog.New(slog.DiscardHandler))
	t.Cleanup(s.hub.Close)
	if _, err := s.Subscribe(context.Background(), srv.URL, "*", ""); err != nil {
		t.Fatal(err)
	}
	msg := func(from int64) *tg.UpdateNewMessage {
		return &tg.UpdateNewMessage{Message: &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: from}, Message: "x"}}
	}
	_ = s.onNewMessage(context.Background(), tg.Entities{}, msg(serviceUserID))
	_ = s.onNewMessage(context.Background(), tg.Entities{}, msg(42))

	waitFor(t, func() bool { return hits.Load() >= 1 })
	time.Sleep(50 * time.Millisecond) // give a wrongly forwarded event time to arrive
	if n := hits.Load(); n != 1 {
		t.Fatalf("deliveries = %d, want 1 (only user 42)", n)
	}
}
