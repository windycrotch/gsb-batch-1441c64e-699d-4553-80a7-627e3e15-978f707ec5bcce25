package chat

import "sync"

type Hub struct {
	clients    map[*Client]bool
	broadcast  chan []byte
	register   chan *Client
	unregister chan *Client

	// done is closed by Shutdown. It lets Run exit, closes every client's
	// Send channel, and makes register/broadcast/unregister calls from
	// connections that are still winding down return instead of blocking
	// forever on a hub that no longer has a running goroutine.
	done      chan struct{}
	closeOnce sync.Once
}

func NewHub() *Hub {
	return &Hub{
		broadcast:  make(chan []byte),
		register:   make(chan *Client),
		unregister: make(chan *Client),
		clients:    make(map[*Client]bool),
		done:       make(chan struct{}),
	}
}

// Done reports when the hub has been shut down.
func (h *Hub) Done() <-chan struct{} {
	return h.done
}

// Shutdown stops the hub. It is safe to call multiple times.
func (h *Hub) Shutdown() {
	h.closeOnce.Do(func() {
		close(h.done)
	})
}

// Register adds a client to the hub. It reports false when the hub has
// already been shut down, in which case the client must not be used.
func (h *Hub) Register(client *Client) bool {
	if h.Closed() {
		return false
	}
	select {
	case h.register <- client:
		return true
	case <-h.done:
		return false
	}
}

// Unregister removes a client without blocking on a shut down hub.
func (h *Hub) Unregister(client *Client) {
	select {
	case h.unregister <- client:
	case <-h.done:
	}
}

// Broadcast publishes a message. It reports false when the hub has been
// shut down so the caller can stop reading instead of writing into a room
// that no longer exists.
func (h *Hub) Broadcast(message []byte) bool {
	if h.Closed() {
		return false
	}
	select {
	case h.broadcast <- message:
		return true
	case <-h.done:
		return false
	}
}

func (h *Hub) Run() {
	for {
		select {
		case <-h.done:
			h.closeClients()
			return
		case client := <-h.register:
			h.clients[client] = true
		case client := <-h.unregister:
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.Send)
			}
		case message := <-h.broadcast:
			for client := range h.clients {
				select {
				case client.Send <- message:
				default:
					close(client.Send)
					delete(h.clients, client)
				}
			}
		}
	}
}

// closeClients is only called from Run, so it owns the clients map.
func (h *Hub) closeClients() {
	for client := range h.clients {
		delete(h.clients, client)
		close(client.Send)
	}
}

// Closed reports whether the hub has been shut down.
func (h *Hub) Closed() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}
