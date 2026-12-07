package telegram

import (
	"container/list"
	"sync"
)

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
}

// msgCache is a fixed-size LRU from message ID to msgInfo. In private chats
// message IDs are unique per account, so the ID alone is the key.
type msgCache struct {
	mu    sync.Mutex
	max   int
	order *list.List // front = most recently used; values are msgCacheEntry
	byID  map[int]*list.Element
}

type msgCacheEntry struct {
	id   int
	info msgInfo
}

func newMsgCache(max int) *msgCache {
	return &msgCache{max: max, order: list.New(), byID: make(map[int]*list.Element)}
}

func (c *msgCache) put(id int, info msgInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.byID[id]; ok {
		e.Value = msgCacheEntry{id, info}
		c.order.MoveToFront(e)
		return
	}
	c.byID[id] = c.order.PushFront(msgCacheEntry{id, info})
	if c.order.Len() > c.max {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.byID, oldest.Value.(msgCacheEntry).id)
	}
}

func (c *msgCache) get(id int) (msgInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.byID[id]
	if !ok {
		return msgInfo{}, false
	}
	c.order.MoveToFront(e)
	return e.Value.(msgCacheEntry).info, true
}

func (c *msgCache) remove(id int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.byID[id]; ok {
		c.order.Remove(e)
		delete(c.byID, id)
	}
}
