package telegram

import "github.com/gotd/td/tg"

// Media describes what a message carries besides text. The file itself is
// not downloaded; a caption, if any, is the message text.
type Media struct {
	// Type is one of: photo, video, video_note, animation, voice, audio,
	// sticker, document, location, contact, poll, dice, other.
	Type     string  `json:"type"`
	FileName string  `json:"file_name,omitempty"`
	MimeType string  `json:"mime_type,omitempty"`
	Size     int64   `json:"size,omitempty"`     // bytes
	Duration float64 `json:"duration,omitempty"` // seconds, for audio and video
	Emoji    string  `json:"emoji,omitempty"`    // sticker's emoji or dice emoticon
	// URL downloads the file (streamed from Telegram, signed, no token
	// needed). Set when the server's public URL is configured.
	URL string `json:"url,omitempty"`
}

// newMedia maps Telegram media to Media. It returns nil for no media and for
// link previews, which are part of the text.
func newMedia(mc tg.MessageMediaClass) *Media {
	switch m := mc.(type) {
	case nil, *tg.MessageMediaEmpty, *tg.MessageMediaWebPage:
		return nil
	case *tg.MessageMediaPhoto:
		return &Media{Type: "photo"}
	case *tg.MessageMediaDocument:
		return newDocumentMedia(m)
	case *tg.MessageMediaGeo, *tg.MessageMediaGeoLive, *tg.MessageMediaVenue:
		return &Media{Type: "location"}
	case *tg.MessageMediaContact:
		return &Media{Type: "contact"}
	case *tg.MessageMediaPoll:
		return &Media{Type: "poll"}
	case *tg.MessageMediaDice:
		return &Media{Type: "dice", Emoji: m.Emoticon}
	default:
		return &Media{Type: "other"}
	}
}

func newDocumentMedia(m *tg.MessageMediaDocument) *Media {
	out := &Media{Type: "document"}
	doc, ok := m.Document.(*tg.Document)
	if !ok {
		return out // expired self-destructing media and the like
	}
	out.MimeType, out.Size = doc.MimeType, doc.Size

	// Attributes can combine (a GIF has both animated and video), so collect
	// them first and pick the most specific type afterwards.
	var sticker, animated, video, round, audio, voice bool
	for _, a := range doc.Attributes {
		switch a := a.(type) {
		case *tg.DocumentAttributeFilename:
			out.FileName = a.FileName
		case *tg.DocumentAttributeSticker:
			sticker, out.Emoji = true, a.Alt
		case *tg.DocumentAttributeAnimated:
			animated = true
		case *tg.DocumentAttributeVideo:
			video, round, out.Duration = true, a.RoundMessage, a.Duration
		case *tg.DocumentAttributeAudio:
			audio, voice, out.Duration = true, a.Voice, float64(a.Duration)
		}
	}
	switch {
	case sticker:
		out.Type = "sticker"
	case animated:
		out.Type = "animation"
	case round:
		out.Type = "video_note"
	case video:
		out.Type = "video"
	case voice:
		out.Type = "voice"
	case audio:
		out.Type = "audio"
	}
	return out
}
