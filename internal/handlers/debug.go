package handlers

import (
	w "v/pkg/webrtc"

	"github.com/gofiber/fiber/v2"
)

// DebugRooms exposes the current room lifecycle state so idle grace, reclaim
// and re-entry can be observed locally:
//
//	curl -s localhost:8080/debug/rooms | jq
//
// Each entry reports refs (live meeting+chat+viewer connections),
// pendingReclaim (an idle grace timer is armed) and closed (the room was
// reclaimed).
func DebugRooms(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{
		"idleTimeoutMs": w.IdleTimeout().Milliseconds(),
		"roomCount":     w.RoomCount(),
		"streamCount":   w.StreamCount(),
		"rooms":         w.SnapshotRooms(),
	})
}
