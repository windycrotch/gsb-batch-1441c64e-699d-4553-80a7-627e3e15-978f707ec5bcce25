package handlers

import (
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/utils"
	"github.com/gofiber/websocket/v2"
)

// paramID reads a route parameter as a string that is safe to keep after the
// handler returns. Fiber/fasthttp back the parameter with a pooled request
// buffer, so a raw c.Params value used as a registry key or template argument
// can be overwritten by the next request on the same connection.
func paramID(c *fiber.Ctx, name string) string {
	return utils.CopyString(c.Params(name))
}

// paramIDConn reads the room/stream route parameter inside a websocket
// handler. The string is copied so it stays valid once the handler returns
// and the room's wait loops outlive the request buffer.
func paramIDConn(c *websocket.Conn, name string) string {
	return utils.CopyString(c.Params(name))
}
