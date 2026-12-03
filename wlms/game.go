package main

import (
	"log"
	"sync"
	"time"
)

type GameState int

const (
	INITIAL_SETUP GameState = iota
	NOT_CONNECTABLE
	CONNECTABLE
	RUNNING
	// HOSTED means that the connection of the host was lost, but the game is
	// kept around for a while so that the host can come back and take it over
	// again. While a game is hosted it stays visible, but can not be joined.
	HOSTED
)

func (g GameState) String() string {
	switch g {
	case INITIAL_SETUP:
		return "INITIAL_SETUP"
	case NOT_CONNECTABLE:
		return "NOT_CONNECTABLE"
	case CONNECTABLE:
		return "CONNECTABLE"
	case RUNNING:
		return "RUNNING"
	case HOSTED:
		return "HOSTED"
	default:
		log.Fatalf("Unknown game state: %d", g)
		return "UNKNOWN"
	}
}

type Game struct {
	// The host is also listed in players.
	host             string
	players          map[string]bool
	name             string
	buildId          string
	state            GameState
	usesRelay        bool // True if all network traffic passes through our relay server.
	timeLastActivity time.Time

	// The server that manages this game.
	server *Server

	// mu protects all mutable state below. It is changed from connection
	// goroutines and from the hosting timer, so all decisions that must happen
	// exactly once (suspending, taking over, removing) are made while holding
	// this mutex.
	mu sync.Mutex

	// removed is set before a game is taken out of the server's game list. It
	// makes removal idempotent: no matter how many close requests, timers or
	// relay notifications arrive, only the first one acts.
	removed bool

	// hostClient is the connection that currently owns the game. Only this
	// connection may suspend the game, and a stale connection of an earlier
	// incarnation (or of a relogin that was superseded) never matches, so late
	// PONG/DISCONNECT messages can not reactivate or re-suspend a game.
	hostClient *Client

	// Whether a connection of the host is currently attached to the game.
	hostPresent bool

	// hostGeneration is increased whenever the host leaves, comes back or is
	// replaced. A hosting timer only removes the game if the generation it was
	// started for is still the current one. This prevents a stale timer from
	// closing a game that the host already took over again.
	hostGeneration uint64

	// The nonce of the host. It is used to check that a client which wants to
	// take a hosted game over again really is the host, and not somebody else
	// using the same name. An empty value means the check is skipped.
	hostNonce string

	// The ticket that was handed to the relay when the game was created. It is
	// reused if the host opens the same game again, and re-sent when the very
	// same hosting client repeats GAME_OPEN (the real client does that after a
	// relogin).
	hostRelayPassword  string
	hostRelayChallenge string

	// Whether the relay told us that the game was closed. The game is kept as
	// hosted anyway; on takeover it is recreated on the relay.
	relayClosed bool

	// Removes the game when the hosting period expires.
	hostTimer *time.Timer

	// Whether the ping cycle for a self hosted (non relay) game is running.
	pinging bool
}

type GamePinger struct {
	C chan bool
}

// doPing asks the given address whether the game is still reachable. It only
// reports the raw result; the caller decides what that means for the state.
func (game *Game) doPing(server *Server, host string, pingTimeout time.Duration) bool {
	pinger := server.NewGamePinger(host, pingTimeout)
	success, ok := <-pinger.C
	return success && ok
}

func (game *Game) pingCycle(server *Server) {
	if game.usesRelay {
		log.Fatalf("Error: Started pingCycle for game %v on relay", game.Name())
	}

	pingTimeout := server.GameInitialPingTimeout()
	first_ping := true
	for {
		// This game is not even in our list anymore, is currently hosted, or
		// has no players left. Give up.
		if game.IsRemoved() || game.State() == HOSTED || game.NrPlayers() == 0 {
			game.stopPinging()
			return
		}
		if server.HasGame(game.Name()) != game {
			game.stopPinging()
			return
		}
		hostClient := game.HostConnection()
		host := server.HasClient(game.Host())
		if hostClient == nil || host == nil || host.Game() != game {
			// The host connection is gone. Keep the game in its hosted state
			// until its hosting period expires instead of closing it now.
			game.stopPinging()
			server.SuspendGameForClient(game, hostClient)
			return
		}

		connected := game.doPing(server, host.remoteIp(), pingTimeout)
		// If the host was replaced or the game was taken over while the ping
		// was running, this cycle is stale and a fresh one will handle it.
		if game.HostConnection() != hostClient || game.State() == HOSTED {
			game.stopPinging()
			return
		}

		if connected {
			switch game.State() {
			case INITIAL_SETUP, NOT_CONNECTABLE, HOSTED:
				game.SetState(server, CONNECTABLE)
			case CONNECTABLE, RUNNING:
				// Do nothing
			}
		} else {
			switch game.State() {
			case INITIAL_SETUP, CONNECTABLE:
				game.SetState(server, NOT_CONNECTABLE)
			case NOT_CONNECTABLE, RUNNING, HOSTED:
				// Do nothing.
			}
		}

		if first_ping {
			// On first ping, inform the client about the result
			if connected {
				host.SendPacket("GAME_OPEN")
			} else {
				host.SendPacket("ERROR", "GAME_OPEN", "GAME_TIMEOUT")
			}
			first_ping = false
		}
		if connected {
			game.setTimeLastActivity(time.Now())
		}

		pingTimeout = server.GamePingTimeout()
		time.Sleep(server.GamePingTimeout())
	}
}

// StartPingCycle starts the ping cycle for a self hosted game if it was not
// running already. It is used after a hosted game was taken over again.
func (game *Game) StartPingCycle(server *Server) {
	if game.usesRelay || game.IsRemoved() || game.State() == HOSTED {
		return
	}
	game.mu.Lock()
	if game.pinging {
		game.mu.Unlock()
		return
	}
	game.pinging = true
	game.mu.Unlock()
	go game.pingCycle(server)
}

func (game *Game) stopPinging() {
	game.mu.Lock()
	game.pinging = false
	game.mu.Unlock()
}

func NewGame(host string, buildId string, server *Server, gameName string, shouldUseRelay bool) *Game {
	game := &Game{
		players:          make(map[string]bool),
		host:             host,
		buildId:          buildId,
		name:             gameName,
		state:            INITIAL_SETUP,
		usesRelay:        shouldUseRelay,
		timeLastActivity: time.Now(),
		server:           server,
		hostPresent:      true,
	}
	if !server.AddGame(game) {
		// A game with this name already exists. Refuse to create a second one,
		// so that one game name never maps to two game objects.
		return nil
	}
	if !shouldUseRelay {
		game.StartPingCycle(server)
	}
	return game
}

func (g *Game) Name() string {
	return g.name
}

func (g *Game) BuildId() string {
	return g.buildId
}

func (g *Game) State() GameState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state
}

func (g *Game) SetState(server *Server, state GameState) {
	g.mu.Lock()
	if state == g.state || g.removed {
		g.mu.Unlock()
		return
	}
	g.state = state
	g.mu.Unlock()
	server.BroadcastToConnectedClients("GAMES_UPDATE")
	log.Printf("Game '%v' is now in state %v", g.Name(), state.String())
}

func (g *Game) Host() string {
	return g.host
}

func (g *Game) HostNonce() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hostNonce
}

// SetHostNonce records the nonce of the host. It is set when the game is
// created and on every takeover, so only the original host can take a hosted
// game over again.
func (g *Game) SetHostNonce(nonce string) {
	g.mu.Lock()
	g.hostNonce = nonce
	g.mu.Unlock()
}

// SetHostConnection makes the given client the attached host of the game.
func (g *Game) SetHostConnection(client *Client) {
	g.mu.Lock()
	g.hostClient = client
	g.hostPresent = client != nil
	g.mu.Unlock()
}

// HostConnection returns the connection that currently owns the game, or nil.
func (g *Game) HostConnection() *Client {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.hostPresent {
		return nil
	}
	return g.hostClient
}

// OwnsConnection reports whether the given connection is the one currently
// attached as host. Stale connections of earlier incarnations never match.
func (g *Game) OwnsConnection(client *Client) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hostClient != nil && g.hostClient == client
}

func (g *Game) RelayPassword() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hostRelayPassword
}

func (g *Game) SetRelayPassword(password string) {
	g.mu.Lock()
	g.hostRelayPassword = password
	g.mu.Unlock()
}

func (g *Game) RelayChallenge() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hostRelayChallenge
}

func (g *Game) SetRelayChallenge(challenge string) {
	g.mu.Lock()
	g.hostRelayChallenge = challenge
	g.mu.Unlock()
}

// RelayClosed reports whether the relay told us this game is gone.
func (g *Game) RelayClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.relayClosed
}

// RelayPasswordKnown reports whether the relay ticket of this game is known.
func (g *Game) RelayPasswordKnown() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hostRelayPassword != ""
}

// MarkRelayClosed records that the relay no longer knows the game.
func (g *Game) MarkRelayClosed() {
	g.mu.Lock()
	g.relayClosed = true
	g.mu.Unlock()
}

// MarkRelayOpen records that the relay knows the game.
func (g *Game) MarkRelayOpen() {
	g.mu.Lock()
	g.relayClosed = false
	g.mu.Unlock()
}

func (g *Game) IsRemoved() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.removed
}

func (g *Game) IsHosted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state == HOSTED && !g.removed
}

func (g *Game) AddPlayer(userName string) {
	g.mu.Lock()
	g.timeLastActivity = time.Now()
	g.players[userName] = true
	g.mu.Unlock()
}

// RemovePlayer removes a normal player from the game. The host is never
// removed this way: when the host connection is lost the game is suspended
// instead, and when the host explicitly leaves the whole game is closed.
func (g *Game) RemovePlayer(userName string, server *Server) {
	g.mu.Lock()
	if userName == g.host {
		g.timeLastActivity = time.Now()
		g.mu.Unlock()
		log.Printf("Host %v is no longer attached to game '%v'", userName, g.name)
		return
	}
	if _, ok := g.players[userName]; ok {
		log.Printf("Client %v leaves game '%v'", userName, g.name)
		delete(g.players, userName)
	}
	g.timeLastActivity = time.Now()
	g.mu.Unlock()
}

func (g *Game) NrPlayers() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.players)
}

func (g *Game) UsesRelay() bool {
	return g.usesRelay
}

func (g *Game) TimeLastActivity() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.timeLastActivity
}

func (g *Game) setTimeLastActivity(t time.Time) {
	g.mu.Lock()
	g.timeLastActivity = t
	g.mu.Unlock()
}

// nonceMatches reports whether the given nonce identifies the same host. An
// empty stored or given nonce means the host is identified by its name only.
func (g *Game) nonceMatches(nonce string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hostNonce == "" || nonce == "" || g.hostNonce == nonce
}

// suspend turns the game into a hosted game: the host connection is gone but
// the game and the other players are kept. It returns false if the game was
// already removed, is hosted already, or if the suspending connection is not
// the one that currently owns the game. That last check is what keeps a late
// message from an old connection from suspending a game that was taken over
// again in the meantime.
func (g *Game) suspend(client *Client, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = time.Minute
	}
	g.mu.Lock()
	if g.removed || g.state == HOSTED {
		g.mu.Unlock()
		return false
	}
	if client != nil && g.hostClient != client {
		g.mu.Unlock()
		return false
	}
	if g.hostClient == nil {
		g.mu.Unlock()
		return false
	}
	g.state = HOSTED
	g.hostPresent = false
	// Keep hostClient: it is the connection that is allowed to close the game
	// explicitly while it is hosted.
	g.hostGeneration++
	generation := g.hostGeneration
	g.timeLastActivity = time.Now()
	if g.hostTimer != nil {
		g.hostTimer.Stop()
	}
	server := g.server
	g.hostTimer = time.AfterFunc(timeout, func() {
		server.expireHostedGame(g, generation)
	})
	g.mu.Unlock()
	log.Printf("Game '%v' is hosted now, host %v can come back for %v", g.name, g.host, timeout)
	return true
}

// reclaim restores a hosted game when its host comes back. The connection
// becomes the new owner. resetToSetup puts the game back into initial setup
// (used when the host opens the same game name again).
func (g *Game) reclaim(client *Client, resetToSetup bool) bool {
	g.mu.Lock()
	if g.removed || g.state != HOSTED || client == nil || client.Name() != g.host {
		g.mu.Unlock()
		return false
	}
	if !(g.hostNonce == "" || client.Nonce() == "" || g.hostNonce == client.Nonce()) {
		g.mu.Unlock()
		return false
	}
	g.hostGeneration++
	g.hostClient = client
	g.hostPresent = true
	if client.Nonce() != "" {
		g.hostNonce = client.Nonce()
	}
	if g.hostTimer != nil {
		g.hostTimer.Stop()
		g.hostTimer = nil
	}
	// The host is back, so the game becomes joinable again. A game that had
	// already started also returns as joinable: the takeover starts a fresh
	// setup on the relay, since the old relay game died with the host.
	g.state = CONNECTABLE
	g.players[g.host] = true
	g.timeLastActivity = time.Now()
	g.mu.Unlock()
	log.Printf("Host %v took game '%v' over again, it is now %v", client.Name(), g.name, g.State())
	return true
}

// markRemoved claims the right to remove the game. Only the first caller gets
// true; all later close attempts (duplicate GAME_DISCONNECT, a second timer, a
// relay notification) get false and must not broadcast anything.
func (g *Game) markRemoved() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.removed {
		return false
	}
	g.removed = true
	g.pinging = false
	g.hostPresent = false
	if g.hostTimer != nil {
		g.hostTimer.Stop()
		g.hostTimer = nil
	}
	return true
}

// claimExpiry is like markRemoved but only removes the game if the expiry
// timer still belongs to the current hosting generation. This closes the race
// between a timer firing and the host taking the game over at the same time.
func (g *Game) claimExpiry(generation uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.removed || g.state != HOSTED || g.hostGeneration != generation {
		return false
	}
	g.removed = true
	g.pinging = false
	g.hostPresent = false
	if g.hostTimer != nil {
		g.hostTimer.Stop()
		g.hostTimer = nil
	}
	return true
}
