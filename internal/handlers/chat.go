package handlers

import (
	"v/pkg/chat"
	w "v/pkg/webrtc"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/websocket/v2"
)

func RoomChat(c *fiber.Ctx) error {
	return c.Render("chat", fiber.Map{}, "layouts/main")
}

func RoomChatWebsocket(c *websocket.Conn) {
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

	chat.PeerChatConn(c.Conn, room.Hub)
}

func StreamChatWebsocket(c *websocket.Conn) {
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

	chat.PeerChatConn(c.Conn, room.Hub)
}
