package handlers

import (
	"fmt"
	"os"
	"time"

	w "v/pkg/webrtc"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/websocket/v2"
	guuid "github.com/google/uuid"
)

func RoomCreate(c *fiber.Ctx) error {
	return c.Redirect(fmt.Sprintf("/room/%s", guuid.New().String()))
}

func Room(c *fiber.Ctx) error {
	uuid := paramID(c, "uuid")
	if uuid == "" {
		c.Status(400)
		return nil
	}

	ws := "ws"
	if os.Getenv("ENVIRONMENT") == "PRODUCTION" {
		ws = "wss"
	}

	// Rendering the page does not count as a live connection: the room is
	// created (or reused) here, but its idle grace keeps running until a
	// websocket actually acquires it.
	uuid, suuid, _ := w.GetOrCreateRoom(uuid)
	return c.Render("peer", fiber.Map{
		"RoomWebsocketAddr":   fmt.Sprintf("%s://%s/room/%s/websocket", ws, c.Hostname(), uuid),
		"RoomLink":            fmt.Sprintf("%s://%s/room/%s", c.Protocol(), c.Hostname(), uuid),
		"ChatWebsocketAddr":   fmt.Sprintf("%s://%s/room/%s/chat/websocket", ws, c.Hostname(), uuid),
		"ViewerWebsocketAddr": fmt.Sprintf("%s://%s/room/%s/viewer/websocket", ws, c.Hostname(), uuid),
		"StreamLink":          fmt.Sprintf("%s://%s/stream/%s", c.Protocol(), c.Hostname(), suuid),
		"Type":                "room",
	}, "layouts/main")
}

func RoomWebsocket(c *websocket.Conn) {
	uuid := paramIDConn(c, "uuid")
	if uuid == "" {
		return
	}

	room, ok := w.AcquireRoom(uuid)
	if !ok {
		return
	}

	// RoomConn releases the reference when the connection ends.
	w.RoomConn(c, room)
}

// RoomViewerWebsocket pushes the live participant count. It only attaches
// while the room exists; once the room is reclaimed the pump exits and the
// socket is closed, so old viewers stop receiving updates.
func RoomViewerWebsocket(c *websocket.Conn) {
	uuid := paramIDConn(c, "uuid")
	if uuid == "" {
		return
	}

	room, ok := w.AcquireExistingRoom(uuid)
	if !ok {
		c.Close()
		return
	}
	defer w.ReleaseRoom(room)
	viewerConn(c, room)
}

// viewerConn is shared by room and stream viewers; it stops as soon as the
// room is reclaimed (room.Done closes).
func viewerConn(c *websocket.Conn, room *w.Room) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	defer c.Close()

	w.ViewerPump(room.Done(), ticker.C, room.PeersList().ConnectionCount, func(count string) error {
		writer, err := c.Conn.NextWriter(websocket.TextMessage)
		if err != nil {
			return err
		}
		if _, err := writer.Write([]byte(count)); err != nil {
			writer.Close()
			return err
		}
		return writer.Close()
	})
}

type websocketMessage struct {
	Event string `json:"event"`
	Data  string `json:"data"`
}
