package telegram

import "github.com/evgeniidatsiuk/go-messenger-api/internal/lru"

// msgCacheSize bounds how many recent messages are remembered. Telegram
// reports deletions by message ID only, so this is how a deletion is traced
// back to its chat. It is memory only and holds no message content.
const msgCacheSize = 10_000

// msgInfo is what is remembered about one message.
type msgInfo struct {
	peerID    int64
	content   uint64 // hash of text and media, to tell edits from reaction changes
	reactions string // last seen reactions, as reactionsKey renders them
	deleted   bool   // deleted through this API
	clientID  string // ID the API client gave the message when sending it, if any
}

// msgCache maps message ID to msgInfo. In private chats message IDs are
// unique per account, so the ID alone is the key.
type msgCache = lru.Cache[int, msgInfo]

func newMsgCache(max int) *msgCache { return lru.New[int, msgInfo](max) }
