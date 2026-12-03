package handlers

import (
	"fmt"
	"os"

	w "v/pkg/webrtc"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/websocket/v2"
)

func Stream(c *fiber.Ctx) error {
	suuid := paramID(c, "suuid")
	if suuid == "" {
		c.Status(400)
		return nil
	}

	ws := "ws"
	if os.Getenv("ENVIRONMENT") == "PRODUCTION" {
		ws = "wss"
	}

	if room := w.LookupStream(suuid); room != nil {
		return c.Render("stream", fiber.Map{
			"StreamWebsocketAddr": fmt.Sprintf("%s://%s/stream/%s/websocket", ws, c.Hostname(), suuid),
			"ChatWebsocketAddr":   fmt.Sprintf("%s://%s/stream/%s/chat/websocket", ws, c.Hostname(), suuid),
			"ViewerWebsocketAddr": fmt.Sprintf("%s://%s/stream/%s/viewer/websocket", ws, c.Hostname(), suuid),
			"Type":                "stream",
		}, "layouts/main")
	}

	return c.Render("stream", fiber.Map{
		"NoStream": "true",
		"Leave":    "true",
	}, "layouts/main")
}

func StreamWebsocket(c *websocket.Conn) {
	suuid := paramIDConn(c, "suuid")
	if suuid == "" {
		return
	}

	room, ok := w.AcquireExistingStream(suuid)
	if !ok {
		return
	}

	w.StreamConn(c, room)
}

func StreamViewerWebsocket(c *websocket.Conn) {
	suuid := paramIDConn(c, "suuid")
	if suuid == "" {
		return
	}

	room, ok := w.AcquireExistingStream(suuid)
	if !ok {
		c.Close()
		return
	}
	defer w.ReleaseRoom(room)
	viewerConn(c, room)
}
