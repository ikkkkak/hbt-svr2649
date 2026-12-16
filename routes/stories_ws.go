package routes

import (
	"log"
	"time"

	"apartments-clone-server/realtime"

	"github.com/gorilla/websocket"
	"github.com/kataras/iris/v12"
)

// StoryEvent is pushed to every connected app when the stories inbox changes.
type StoryEvent struct {
	Type    string `json:"type"` // "story:created" | "story:deleted"
	UserID  uint   `json:"user_id"`
	StoryID uint   `json:"story_id"`
}

func publishStoryEvent(eventType string, userID, storyID uint) {
	realtime.PublishPublicEvent(StoryEvent{Type: eventType, UserID: userID, StoryID: storyID})
}

// StoriesWS — GET /api/stories/ws. Public (no token needed): any app, logged in
// or not, is told immediately when a story is posted or deleted, and refetches
// the stories inbox. Server -> client only.
func StoriesWS(ctx iris.Context) {
	conn, err := messagingUpgrader.Upgrade(ctx.ResponseWriter(), ctx.Request(), nil)
	if err != nil {
		log.Printf("ws upgrade (stories): %v", err)
		return
	}
	client := &realtime.PublicClient{SendChan: make(chan []byte, 16)}
	hub := realtime.PublicHubInstance()
	if !hub.Register(client) {
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "busy"), time.Now().Add(time.Second))
		_ = conn.Close()
		return
	}
	defer func() {
		hub.Unregister(client)
		_ = conn.Close()
	}()

	const pongWait = 60 * time.Second
	conn.SetReadLimit(512)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case msg, ok := <-client.SendChan:
				if !ok {
					return
				}
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
					return
				}
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(3*time.Second)); err != nil {
					return
				}
			}
		}
	}()

	// Reader: nothing is accepted from clients; reading keeps pongs and close frames flowing.
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
	close(done)
}
