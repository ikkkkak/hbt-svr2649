package realtime

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"sync/atomic"

	"apartments-clone-server/storage"
)

// PublicClient is one websocket connection that receives public events
// (no account needed): e.g. a new story was posted.
type PublicClient struct {
	SendChan chan []byte
}

// PublicHub broadcasts public events to every connected app, logged in or not.
type PublicHub struct {
	mu      sync.RWMutex
	clients map[*PublicClient]bool
}

// MaxPublicClients bounds open public sockets per server instance.
const MaxPublicClients = 20000

var globalPublicHub = &PublicHub{clients: make(map[*PublicClient]bool)}

func PublicHubInstance() *PublicHub { return globalPublicHub }

// Register adds a client; false when the instance is at capacity.
func (h *PublicHub) Register(c *PublicClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clients) >= MaxPublicClients {
		return false
	}
	h.clients[c] = true
	return true
}

func (h *PublicHub) Unregister(c *PublicClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		close(c.SendChan)
	}
}

func (h *PublicHub) broadcastLocal(payload []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		select {
		case c.SendChan <- payload:
		default: // slow client: drop, it refetches on its next event or focus
		}
	}
}

const redisPublicEventsChannel = "meskeny:public-events:v1"

var publicSubscriberUp atomic.Bool

// PublishPublicEvent sends an event to every connected app on every server
// instance (through Redis when it is available, otherwise locally).
func PublishPublicEvent(event any) {
	b, err := json.Marshal(event)
	if err != nil {
		return
	}
	if storage.Redis != nil && publicSubscriberUp.Load() {
		if err := storage.Redis.Publish(context.Background(), redisPublicEventsChannel, b).Err(); err == nil {
			return // the subscriber delivers it locally too
		}
	}
	PublicHubInstance().broadcastLocal(b)
}

// StartPublicHubRedisSubscriber should be called once at startup (best-effort).
func StartPublicHubRedisSubscriber() {
	if storage.Redis == nil {
		return
	}
	go func() {
		ctx := context.Background()
		sub := storage.Redis.Subscribe(ctx, redisPublicEventsChannel)
		defer sub.Close()
		if _, err := sub.Receive(ctx); err != nil {
			log.Printf("⚠️ PublicHub Redis subscribe failed, local broadcast only: %v", err)
			return
		}
		publicSubscriberUp.Store(true)
		defer publicSubscriberUp.Store(false)
		log.Printf("✅ PublicHub Redis subscriber started (%s)", redisPublicEventsChannel)
		for msg := range sub.Channel() {
			PublicHubInstance().broadcastLocal([]byte(msg.Payload))
		}
	}()
}
