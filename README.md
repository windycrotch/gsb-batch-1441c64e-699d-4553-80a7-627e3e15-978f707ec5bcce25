# Quik.do

<div align="center">
	<img height="300px" src="doc/quik.do.png">
	<p>
		talk, easily.
	</p>
</div>

## What

Quik.do is a video conferencing tool.  
We want to be able to talk in the simplest way. That's why we created **Quik.do**.

## Features

**Accountless**  
You don't need to create any account to use Quik.do, Just use it!

**No installation**  
You don't need to install anything. Simply use it in your browser, in any device.

**No money charge**  
Free, forever.

**Share as stream**  
You will be able share your video meeting to the world as stream.

**Self hosted**  
If you wish, you can run this application as self-hosted for your own domain.

## Preview

<img src="doc/preview.gif">

## Behind

Quik.do works on Pion ecosystem. Used technologies are below;

- Pion/WebRTC
- Pion/Turn
- Fiber
- FastHTTP Websocket

## Room lifecycle

Rooms are created when a room link is opened and reclaimed when nobody uses
them anymore, so the in-memory `Rooms`/`Streams` maps do not grow forever.

- A room is alive while **any** of its entries has a live connection:
  the meeting websocket, the chat websocket, or the viewer websocket
  (also through the `/stream/...` variants).
- When the last connection goes away the room starts an *idle grace* timer
  (default `30s`, configurable with `ROOM_IDLE_TIMEOUT`, e.g. `ROOM_IDLE_TIMEOUT=5s`).
- A new connection during the grace cancels the reclaim and reuses the
  room; when the grace expires the room is removed from both registries,
  its chat hub is shut down, its viewer count push stops, and any remaining
  sockets are closed.
- After a reclaim, the same link creates a brand new room: chat history and
  viewer count start from zero.
- Reclaim and re-entry are serialised by the registry lock, so the link
  never maps to two live rooms and a new entrant never receives a room that
  is being reclaimed.

The state is observable at `GET /debug/rooms`:

```json
{"idleTimeoutMs":2000,"roomCount":1,"rooms":[{"uuid":"demo","refs":1,
  "pendingReclaim":false,"closed":false,"peers":0,"chatClosed":false}]}
```

`refs` counts live connections across all three entry points, `pendingReclaim`
means the grace timer is armed, and the room disappears entirely once reclaimed.

To watch it locally:

```bash
ROOM_IDLE_TIMEOUT=2s go run ./cmd        # then, in another shell:
curl -s localhost:8080/room/demo -o /dev/null
curl -s localhost:8080/debug/rooms       # refs=0, pendingReclaim=true
sleep 3
curl -s localhost:8080/debug/rooms       # roomCount=0: reclaimed
curl -s localhost:8080/room/demo -o /dev/null
curl -s localhost:8080/debug/rooms       # a fresh room for the same link
```

The automated coverage lives in `pkg/webrtc/lifecycle_test.go` (grace,
each connection kind, reconnect, chat shutdown, viewer push, re-entry and
the reclaim/re-entry race) and `internal/handlers/lifecycle_e2e_test.go`
(real websocket handlers end to end).
