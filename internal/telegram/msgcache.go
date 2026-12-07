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
	clientID  string // ID the API client gave the message when sending it, if any
}

// lru is a fixed-size, concurrency-safe least-recently-used map.
type lru[K comparable, V any] struct {
	mu    sync.Mutex
	max   int
	order *list.List // front = most recently used; values are lruEntry[K, V]
	byKey map[K]*list.Element
}

type lruEntry[K comparable, V any] struct {
	key K
	val V
}

func newLRU[K comparable, V any](max int) *lru[K, V] {
	return &lru[K, V]{max: max, order: list.New(), byKey: make(map[K]*list.Element)}
}

func (c *lru[K, V]) put(k K, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(k, v)
}

func (c *lru[K, V]) putLocked(k K, v V) {
	if e, ok := c.byKey[k]; ok {
		e.Value = lruEntry[K, V]{k, v}
		c.order.MoveToFront(e)
		return
	}
	c.byKey[k] = c.order.PushFront(lruEntry[K, V]{k, v})
	if c.order.Len() > c.max {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.byKey, oldest.Value.(lruEntry[K, V]).key)
	}
}

func (c *lru[K, V]) get(k K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.byKey[k]
	if !ok {
		var zero V
		return zero, false
	}
	c.order.MoveToFront(e)
	return e.Value.(lruEntry[K, V]).val, true
}

// update stores f applied to the value under k (the zero value if absent),
// atomically.
func (c *lru[K, V]) update(k K, f func(V) V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var cur V
	if e, ok := c.byKey[k]; ok {
		cur = e.Value.(lruEntry[K, V]).val
	}
	c.putLocked(k, f(cur))
}

func (c *lru[K, V]) remove(k K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.byKey[k]; ok {
		c.order.Remove(e)
		delete(c.byKey, k)
	}
}

// msgCache maps message ID to msgInfo. In private chats message IDs are
// unique per account, so the ID alone is the key.
type msgCache = lru[int, msgInfo]

func newMsgCache(max int) *msgCache { return newLRU[int, msgInfo](max) }
