package main

import (
	"fmt"
	"github.com/widelands/widelands-metaserver/wlms/packet"
	"log"
	"net"
	"reflect"
	"strings"
	"sync"
	"time"
)

type Permissions int

const (
	UNREGISTERED Permissions = iota
	REGISTERED
	SUPERUSER
	IRC
)

func (p Permissions) String() string {
	switch p {
	case UNREGISTERED:
		return "UNREGISTERED"
	case REGISTERED:
		return "REGISTERED"
	case SUPERUSER:
		return "SUPERUSER"
	case IRC:
		return "IRC"

	default:
		log.Fatalf("Unknown Permissions: %d", p)
	}
	// Never here
	return ""
}

type State int

const (
	HANDSHAKE State = iota
	CHECK_PWD
	CONNECTED
	RECENTLY_DISCONNECTED
)

// The protocol versions supported by the metaserver
const (
	BUILD19 int = 0
	BUILD20 int = 5
	BUILD21 int = 6
)

func isSupportedVersion(version int) bool {
	// BUILD19 is no longer supported: it sends the password in plain text.
	switch version {
	case BUILD20, BUILD21:
		return true
	}
	return false
}

type Client struct {
	// The connection (net.Conn most likely) that let us talk to the other site.
	conn ReadWriteCloserWithIp

	// We always read one whole packet and send it over this to the consumer.
	dataStream chan *packet.Packet

	// the current connection state.
	state State

	// stateMu protects state. It is read by broadcasts from other goroutines
	// (including the hosting timer) and written by the connection goroutine.
	stateMu sync.Mutex

	// time of last message received from user.
	timeLastMessage time.Time

	// the protocol version used for communication.
	protocolVersion int

	// is this a registered user/super user?
	permissions Permissions

	// name displayed in the GUI. This is guaranteed to be unique on the Server.
	userName string

	// the buildId of Widelands executable that this client is using.
	buildId string

	// The nonce to link multiple connections by the same client.
	// When a network client connects with LOGIN he also sends a nonce
	// which is stored in this field. Later on it is used to recognize
	// a (re)connecting client and assign its old identity back to it.
	// For registered clients, the nonce is used as temporary storage
	// for the challenge-response processes.
	nonce string

	// The expected response to the challenge sent to a registered client.
	expectedResponse string

	// The game we are currently in. nil if not in game.
	game *Game

	// mu protects the fields below. The connection goroutine of the client,
	// the defer of DealWithNewConnection and the identity takeover path all
	// touch them, so access goes through the small helpers further down.
	mu sync.Mutex

	// Various state variables needed for fulfilling the protocol.
	startToPingTimer *time.Timer
	timeoutTimer     *time.Timer
	waitingForPong   bool
	pendingLogin     *Client

	// A value != nil indicates that we are currently searching for a free name.
	// This is different than a relogin after a short network problem
	replaceCandidates []*Client

	// Wether the client has been announced in the chat and is returned
	// in client lists
	wasAnnounced bool
}

const ANNOUNCE_DELAY time.Duration = 3

type CmdError interface{}

type CmdPacketError struct {
	What string
}
type CriticalCmdPacketError struct {
	What string
}
type InvalidPacketError struct{}

func (c *Client) State() State {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.state
}
func (c *Client) setState(s State, server *Server) {
	c.stateMu.Lock()
	old := c.state
	c.state = s
	c.stateMu.Unlock()

	need_broadcast := false
	switch s {
	case HANDSHAKE, RECENTLY_DISCONNECTED:
		need_broadcast = old == CONNECTED
	case CONNECTED:
		need_broadcast = old == HANDSHAKE || old == RECENTLY_DISCONNECTED
	default:
		log.Fatal("Unkown state in setState")
	}
	if need_broadcast && s != RECENTLY_DISCONNECTED && c.replaceCandidates == nil {
		server.BroadcastToConnectedClients("CLIENTS_UPDATE")
	}
}

// stateIs is a locked comparison against the current state.
func (c *Client) stateIs(s State) bool {
	return c.State() == s
}

// setStateRaw changes the state without announcing it. Only used for
// intermediate handshake states that are not visible in the lobby.
func (c *Client) setStateRaw(s State) {
	c.stateMu.Lock()
	c.state = s
	c.stateMu.Unlock()
}

func (client *Client) Name() string {
	return client.userName
}

func (client *Client) Nonce() string {
	return client.nonce
}

func (client *Client) Permissions() Permissions {
	return client.permissions
}

func (client *Client) PendingLogin() *Client {
	return client.pendingLogin
}

// moveToGame changes the game the client belongs to and returns true if the
// membership actually changed. It does not broadcast, so callers can combine
// several changes into one update.
func (client *Client) moveToGame(game *Game, server *Server) bool {
	client.mu.Lock()
	if client.game == game {
		client.mu.Unlock()
		return false
	}
	old := client.game
	client.game = game
	client.mu.Unlock()

	if old != nil {
		// Removing the host from the players map never closes the game. The
		// game is only closed when the host explicitly asks for it, or when
		// the hosting period expires; losing the connection merely suspends
		// the game (see SuspendGuardingGame).
		old.RemovePlayer(client.Name(), server)
	}

	if game != nil {
		game.AddPlayer(client.Name())
	}
	return true
}

func (client *Client) setGame(game *Game, server *Server) {
	if client.moveToGame(game, server) {
		server.BroadcastToConnectedClients("CLIENTS_UPDATE")
	}
}

func (client *Client) Game() *Game {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.game
}

// HostedGame returns the game of this client if this client hosts it. If the
// game is currently hosted because the host connection was lost, it is
// returned too, so a returning host can take it over.
func (client *Client) HostedGame() *Game {
	game := client.Game()
	if game == nil {
		return nil
	}
	if game.Host() != client.Name() {
		return nil
	}
	if game.IsRemoved() {
		return nil
	}
	return game
}

func (client *Client) setGamePointerOnly(game *Game) {
	client.mu.Lock()
	client.game = game
	client.mu.Unlock()
}

// detachGame clears the game pointer without touching the game's player list.
// Used when a game is removed: the game is gone, so there is nothing left to
// remove the player from.
func (client *Client) detachGame(game *Game) bool {
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.game != game {
		return false
	}
	client.game = nil
	return true
}

// takeOverGameFor reclaims a hosted game for this client and announces it.
// Returns true when the takeover happened. The nonce identifies the client as
// the original host.
func (client *Client) takeOverGameFor(game *Game, server *Server) bool {
	if game == nil {
		return false
	}
	if !game.IsHosted() || game.Host() != client.Name() {
		return false
	}
	if existing := client.Game(); existing != nil && existing != game {
		return false
	}
	if !game.nonceMatches(client.Nonce()) {
		// Somebody else is trying to use the host's name. Do not hand the game
		// over; the caller falls back to the normal name selection.
		return false
	}
	if !server.ReclaimGame(game, client) {
		return false
	}
	client.moveToGame(game, server)
	game.StartPingCycle(server)

	// For a relay game the relay may have dropped the game when the host
	// connection died. It has to exist again before the host can reconnect to
	// it, so recreate it and hand the host the new ticket.
	if game.UsesRelay() {
		client.recreateRelayGame(server, game)
	}

	server.BroadcastToConnectedClients("GAMES_UPDATE")
	server.BroadcastToConnectedClients("CLIENTS_UPDATE")
	log.Printf("Client %v took game '%v' over again after it was hosted", client.Name(), game.Name())
	return true
}

// recreateRelayGame makes sure the game exists on the relay and sends the host
// the ticket for it. It is harmless when the relay still knows the game.
func (client *Client) recreateRelayGame(server *Server, game *Game) {
	challenge, response, success := client.relayCredentials(server)
	if !success {
		log.Printf("Error: Failed to generate challenge/response for returning host %v", client.userName)
		return
	}
	if game.RelayClosed() || !game.RelayPasswordKnown() {
		server.RelayRemoveGame(game.Name())
		if server.RelayCreateGame(game.Name(), response) {
			game.SetRelayPassword(response)
		}
	}
	game.MarkRelayOpen()
	game.SetRelayChallenge(challenge)
	client.sendGameOpenReply(server, challenge)
}

func (c *Client) TimeLastMessage() time.Time {
	return c.timeLastMessage
}

func (client *Client) Disconnect(server *Server) {
	client.conn.Close()
	client.setState(RECENTLY_DISCONNECTED, server)
}

func (client *Client) Announce(server *Server) {
	time.Sleep(ANNOUNCE_DELAY * time.Second)
	client.AnnounceNow(server)
}

func (client *Client) AnnounceNow(server *Server) {
	if client.wasAnnounced && !server.HasClientObject(client) {
		// Client was connected but is no longer. Send "removed" messages
		server.BroadcastToIrcFromUser(client.Name()+" has left the lobby", client.Name())
		server.BroadcastToConnectedClients("CLIENTS_UPDATE")
		client.wasAnnounced = false
	} else if !client.wasAnnounced && server.HasClientObject(client) {
		// Client was not connected but is now. Send "added" messages
		server.BroadcastToIrc(client.Name() + " has joined the lobby.")
		server.BroadcastToConnectedClients("CLIENTS_UPDATE")
		client.wasAnnounced = true
	}
	// All other cases: Nothing to do, it was only a short connect/disconnect
}

func (client *Client) SendPacket(data ...interface{}) {
	if client.conn != nil {
		_, err := client.conn.Write(packet.New(data...))
		if err != nil {
			log.Printf("Warning: Error while sending data to client %v: %v", client.Name(), err)
		}
	}
}

func DealWithNewConnection(conn ReadWriteCloserWithIp, server *Server) {
	client := newClient(conn)
	go client.readingLoop(server)

	defer func() {
		time.AfterFunc(server.ClientForgetTimeout(), func() {
			if server.HasClient(client.Name()) == client {
				client.setGame(nil, server)
				server.RemoveClient(client)
			}
		})
	}()

	client.startToPingTimer.Reset(server.PingCycleTime())
	client.timeoutTimer.Reset(server.ClientSendingTimeout())
	client.waitingForPong = false

	for {
		select {
		case pkg, ok := <-client.dataStream:
			if !ok {
				if !client.stateIs(RECENTLY_DISCONNECTED) {
					log.Printf("Empty data stream for client %v. Will disconnect", client.Name())
					// The connection is gone (peer closed it, crash, network
					// error). The identity is kept for a while so it can come
					// back, and any game it hosts is suspended, not closed.
					client.failedPong(server)
				}
				return
			}
			client.waitingForPong = false
			client.startToPingTimer.Reset(server.PingCycleTime())
			client.timeoutTimer.Reset(server.ClientSendingTimeout())

			if client.pendingLogin != nil {
				log.Printf("Dealing with pending login for client %v, new client is %v", client.Name(), client.pendingLogin.Name())
				if client.pendingLogin.replaceCandidates == nil {
					// legacy path
					client.pendingLogin.SendPacket("ERROR", "RELOGIN", "CONNECTION_STILL_ALIVE")
					client.pendingLogin.Disconnect(server)
				} else {
					// replaceCandidates might be an empty list but won't be nil
					client.pendingLogin.checkCandidates(server)
				}
				client.pendingLogin = nil
			}

			cmdName, err := pkg.ReadString()
			if err != nil {
				client.Disconnect(server)
				return
			}

			client.timeLastMessage = time.Now()
			handlerFunc := reflect.ValueOf(client).MethodByName(strings.Join([]string{"Handle_", cmdName}, ""))
			pkgErr := CmdError(InvalidPacketError{})
			if handlerFunc.IsValid() {
				handlerFunc := handlerFunc.Interface().(func(*Server, *packet.Packet) CmdError)
				pkgErr = handlerFunc(server, pkg)
			}
			if pkgErr != nil {
				switch pkgErr := pkgErr.(type) {
				case CmdPacketError:
					log.Printf("Error while handling command %v for client %v: %v", cmdName, client.Name(), pkgErr.What)
					client.SendPacket("ERROR", cmdName, pkgErr.What)
				case CriticalCmdPacketError:
					log.Printf("Critical error while handling command %v for client %v: %v", cmdName, client.Name(), pkgErr.What)
					client.SendPacket("ERROR", cmdName, pkgErr.What)
					client.Disconnect(server)
				case InvalidPacketError:
					log.Printf("Error while handling invalid command %v from client %v", cmdName, client.Name())
					client.SendPacket("ERROR", "GARBAGE_RECEIVED", "INVALID_CMD")
					client.Disconnect(server)
				default:
					log.Fatal("Unknown error type returned by handler function")
				}
			}

		case <-client.timeoutTimer.C:
			log.Printf("Timeout of client %v", client.userName)
			client.SendPacket("DISCONNECT", "CLIENT_TIMEOUT")
			// The identity is kept for a while so the same client can log in
			// again. Any game it hosts keeps running in hosted state.
			client.failedPong(server)
			return

		case <-client.startToPingTimer.C:
			if !client.waitingForPong {
				client.restartPingLoop(server.PingCycleTime())
			} else {
				log.Printf("Client %v failed to PONG. Will disconnect", client.Name())
				client.failedPong(server)
				return
			}
		}
	}
}

func (client *Client) failedPong(server *Server) {
	// The host connection is deemed lost before the client is marked offline,
	// so any game this client hosts enters its hosted period instead of being
	// closed.
	client.SuspendGuardingGame(server)
	client.SendPacket("DISCONNECT", "CLIENT_TIMEOUT")
	client.Disconnect(server)
	if client.pendingLogin != nil {
		if client.pendingLogin.replaceCandidates == nil {
			// legacy path
			log.Printf("Client %v has successfully relogged in", client.Name())
			client.pendingLogin.successfulRelogin(server, client)
		} else {
			log.Printf("Client %v replaced old client with that name", client.Name())
			pending := client.pendingLogin
			pending.userName = client.userName
			pending.setGamePointerOnly(client.Game())
			server.RemoveClient(client)
			pending.loginDone(server)
		}
	}
}

// SuspendGuardingGame makes sure the game this client hosts is not closed
// when the connection of the host is lost. The game is put into its hosted
// state and stays around for HostedGameTimeout; its other players stay in it.
// It is safe to call this repeatedly and for clients that do not host a game.
// Only the connection that currently owns the game may suspend it, so a late
// disconnect of an old incarnation can not suspend a game that was taken over
// again in the meantime.
func (client *Client) SuspendGuardingGame(server *Server) {
	game := client.Game()
	if game == nil {
		return
	}
	server.SuspendGameForClient(game, client)
}

func newClient(r ReadWriteCloserWithIp) *Client {
	client := &Client{
		conn:              r,
		dataStream:        make(chan *packet.Packet, 10),
		state:             HANDSHAKE,
		permissions:       UNREGISTERED,
		startToPingTimer:  time.NewTimer(time.Hour * 1),
		timeoutTimer:      time.NewTimer(time.Hour * 1),
		replaceCandidates: nil,
		wasAnnounced:      false,
	}
	return client
}

func NewIRCClient(nick string) *Client {
	client := &Client{
		state:        CONNECTED,
		permissions:  IRC,
		userName:     nick,
		buildId:      "IRC",
		nonce:        "irc",
		wasAnnounced: true,
	}
	return client
}

func (client *Client) readingLoop(server *Server) {
	defer close(client.dataStream)
	for {
		pkg, err := packet.Read(client.conn)
		if err != nil {
			return
		}
		client.dataStream <- pkg
	}
}

func (client *Client) restartPingLoop(pingCycleTime time.Duration) {
	if client.stateIs(CONNECTED) {
		client.SendPacket("PING")
		client.waitingForPong = true
	}
	client.startToPingTimer.Reset(pingCycleTime)
}

func (client *Client) remoteIp() string {
	host, _, err := net.SplitHostPort(client.conn.RemoteAddr().String())
	if err != nil {
		log.Fatalf("Client %v has no valid ip address", client.userName)
	}
	return host
}

func (newClient *Client) successfulRelogin(server *Server, oldClient *Client) {
	// legacy function
	if newClient.Game() == nil {
		if game := oldClient.Game(); game != nil && !game.IsRemoved() {
			newClient.setGamePointerOnly(game)
		}
	}
	server.RemoveClient(oldClient)

	newClient.SendPacket("RELOGIN")
	_ = newClient.takeOverAfterRelogin(server)
	server.AddClient(newClient)
	newClient.setState(CONNECTED, server)
}

// takeOverAfterRelogin reclaims a hosted game of the same identity after a
// legacy RELOGIN. It reports whether the game was taken over.
func (client *Client) takeOverAfterRelogin(server *Server) bool {
	if game := client.HostedGame(); game != nil && game.IsHosted() {
		return client.takeOverGameFor(game, server)
	}
	if game := server.HostedGameOf(client.Name()); game != nil {
		return client.takeOverGameFor(game, server)
	}
	return false
}

func (client *Client) Handle_CHAT(server *Server, pkg *packet.Packet) CmdError {
	var message, receiver string
	if err := pkg.Unpack(&message, &receiver); err != nil {
		return CmdPacketError{err.Error()}
	}

	if len(receiver) == 0 {
		if !client.wasAnnounced {
			client.AnnounceNow(server)
		}
		server.BroadcastToConnectedClients("CHAT", client.Name(), message, "public")
		server.BroadcastToIrc(client.Name() + ": " + message)
	} else {
		recv_client := server.HasClient(receiver)
		recv_client_irc := server.HasIRCClient(receiver)
		if recv_client == nil {
			if recv_client_irc != nil && recv_client_irc.permissions == IRC {
				// Bad luck, whispering to IRC is not supported yet
				client.SendPacket("CHAT", "", "Private messages to IRC users are not supported.", "system")
			} else if client.protocolVersion >= BUILD20 {
				client.SendPacket("ERROR", "CHAT", "NO_SUCH_USER")
			}
			return nil
		} else {
			if recv_client != client {
				// Don't send the message if sender and receiver are the same
				// A "copy" of this message is generated at the sender anyway
				recv_client.SendPacket("CHAT", client.Name(), message, "private")
			}
		}
	}
	return nil
}

func (client *Client) Handle_CMD(server *Server, pkg *packet.Packet) CmdError {
	var cmd, params string
	if err := pkg.Unpack(&cmd, &params); err != nil {
		return CmdPacketError{err.Error()}
	}

	if client.permissions != SUPERUSER {
		return CmdPacketError{"DEFICIENT_PERMISSION"}
	}

	switch cmd {
	case "kick":
		recv_client := server.HasClient(params)
		if recv_client != nil && recv_client.permissions != SUPERUSER {
			server.AddKickedClient(recv_client)
			recv_client.Disconnect(server)
			server.RemoveClient(recv_client)
			client.SendPacket("CHAT", "", "Kicked the user for 5 minutes.", "system")
			return nil
		}
		game := server.HasGame(params)
		if game != nil {
			if game.UsesRelay() {
				server.RelayRemoveGame(params)
			}
			server.RemoveGame(game)
			return nil
		}
		if recv_client != nil && recv_client.permissions == SUPERUSER {
			client.SendPacket("CHAT", "", "Kicking admin users is not supported.", "system")
			return nil
		}
		recv_client_irc := server.HasIRCClient(params)
		if recv_client_irc != nil && recv_client_irc.permissions == IRC {
			client.SendPacket("CHAT", "", "Kicking IRC users is not supported.", "system")
			return nil
		}
		if client.protocolVersion >= BUILD20 {
			client.SendPacket("ERROR", "CMD", "NO_SUCH_USER")
			return nil
		}
	case "ban":
		recv_client := server.HasClient(params)
		if recv_client != nil {
			if recv_client.permissions == SUPERUSER {
				client.SendPacket("CHAT", "", "Banning admin users is not supported.", "system")
				return nil
			}
			server.AddBannedClient(recv_client)
			recv_client.Disconnect(server)
			server.RemoveClient(recv_client)
			client.SendPacket("CHAT", "", "Banning the IP of the user for 24 hours.", "system")
			return nil
		}
		recv_client_irc := server.HasIRCClient(params)
		if recv_client_irc != nil && recv_client_irc.permissions == IRC {
			client.SendPacket("CHAT", "", "Banning IRC users is not supported.", "system")
			return nil
		}
		if client.protocolVersion >= BUILD20 {
			client.SendPacket("ERROR", "CMD", "NO_SUCH_USER")
			return nil
		}
	case "warn":
		parts := strings.SplitN(params, " ", 2)
		if len(parts) != 2 {
			return CmdPacketError{"INVALID_CMD_PARAMETERS"}
		}
		recv_client := server.HasClient(parts[0])
		recv_client_irc := server.HasIRCClient(parts[0])
		if recv_client == nil {
			if recv_client_irc != nil && recv_client_irc.permissions == IRC {
				// Bad luck, whispering to IRC is not supported yet
				client.SendPacket("CHAT", "", "Private messages to IRC users are not supported.", "system")
			} else if client.protocolVersion >= BUILD20 {
				client.SendPacket("ERROR", "CMD", "NO_SUCH_USER")
			}
			return nil
		} else {
			recv_client.SendPacket("CHAT", "", parts[1], "system")
		}

	default:
		return CmdPacketError{"UNKNOWN_COMMAND"}
	}

	return nil
}

func (client *Client) Handle_MOTD(server *Server, pkg *packet.Packet) CmdError {
	var message string
	if err := pkg.Unpack(&message); err != nil {
		return CmdPacketError{err.Error()}
	}

	if client.permissions != SUPERUSER {
		return CmdPacketError{"DEFICIENT_PERMISSION"}
	}
	server.SetMotd(message)
	server.BroadcastToConnectedClients("CHAT", "", server.Motd(), "system")
	return nil
}

func (client *Client) Handle_ANNOUNCEMENT(server *Server, pkg *packet.Packet) CmdError {
	var message string
	if err := pkg.Unpack(&message); err != nil {
		return CmdPacketError{err.Error()}
	}

	if client.permissions != SUPERUSER {
		return CmdPacketError{"DEFICIENT_PERMISSION"}
	}
	server.BroadcastToConnectedClients("CHAT", "", message, "system")
	return nil
}

func (client *Client) Handle_DISCONNECT(server *Server, pkg *packet.Packet) CmdError {
	var reason string
	if err := pkg.Unpack(&reason); err != nil {
		log.Printf("Client %v left for unknown reason", client.Name())
		return CmdPacketError{err.Error()}
	}
	log.Printf("Client %v left. Reason: '%v'", client.Name(), reason)

	// Leaving the lobby is one of the ways a connection can be lost. If this
	// client hosts a game, the game is suspended, not closed, so the host can
	// come back for it.
	client.SuspendGuardingGame(server)
	client.setGame(nil, server)

	client.Disconnect(server)
	server.RemoveClient(client)
	return nil
}

func (client *Client) Handle_PONG(server *Server, pkg *packet.Packet) CmdError {
	// Nothing to do, is handled in the main receive loop
	return nil
}

func (c *Client) Handle_LOGIN(server *Server, pkg *packet.Packet) CmdError {
	if c.stateIs(CONNECTED) {
		// Client is already connected? Then LOGIN isn't permitted
		return CriticalCmdPacketError{"ALREADY_LOGGED_IN"}
	}
	var isRegisteredOnServer bool
	if err := pkg.Unpack(&c.protocolVersion, &c.userName, &c.buildId, &isRegisteredOnServer); err != nil {
		return CriticalCmdPacketError{err.Error()}
	}
	log.Printf("Client %v wants to log in (%v, version %v, registered=%v)", c.userName, c.buildId, c.protocolVersion, isRegisteredOnServer)

	// Check protocol version
	if !isSupportedVersion(c.protocolVersion) {
		return CriticalCmdPacketError{"UNSUPPORTED_PROTOCOL"}
	}

	nonce, err := pkg.ReadString()
	if err != nil {
		return CriticalCmdPacketError{err.Error()}
	}
	c.nonce = nonce

	// Check if the user has been banned
	if server.IsBannedClient(c) {
		if c.protocolVersion < BUILD21 {
			return CriticalCmdPacketError{"WRONG_PASSWORD"}
		} else {
			return CriticalCmdPacketError{"BANNED"}
		}
	}

	// Check if registered. If it is, check credentials. If invalid, abort.
	if isRegisteredOnServer {
		if !server.UserDb().ContainsName(c.userName) {
			return CriticalCmdPacketError{"WRONG_PASSWORD"}
		}
		// Send a challenge for secure passwort transmission
		return c.sendChallenge(server)
	}
	return c.findReplaceCandidates(server, isRegisteredOnServer)
}

func (c *Client) Handle_CHECK_PWD(server *Server, pkg *packet.Packet) CmdError {
	if c.stateIs(CONNECTED) {
		// Client is already connected? Then LOGIN isn't permitted
		return CriticalCmdPacketError{"ALREADY_LOGGED_IN"}
	}
	if err := pkg.Unpack(&c.protocolVersion, &c.userName, &c.buildId); err != nil {
		return CriticalCmdPacketError{err.Error()}
	}
	log.Printf("Client %v wants to check its password (%v, version %v)", c.userName, c.buildId, c.protocolVersion)

	// Check protocol version
	if c.protocolVersion < BUILD21 {
		return CriticalCmdPacketError{"UNSUPPORTED_PROTOCOL"}
	}

	// Check if registered. If it is, check credentials. If invalid, abort.
	if !server.UserDb().ContainsName(c.userName) {
		return CriticalCmdPacketError{"WRONG_PASSWORD"}
	}
	// Send a challenge for secure passwort transmission
	if err := c.sendChallenge(server); err != nil {
		return err
	}
	c.setStateRaw(CHECK_PWD)
	return nil
}

func (c *Client) sendChallenge(server *Server) CmdError {
	// The nonce is empty when using challenge-response. Use it to store the response
	var challenge string
	var success bool
	challenge, c.expectedResponse, success = server.UserDb().GenerateChallengeResponsePairFromUsername(c.userName)
	if !success {
		// No password set, or the website account is inactive or deleted
		return CriticalCmdPacketError{"WRONG_PASSWORD"}
	}
	c.SendPacket("PWD_CHALLENGE", challenge)
	return nil
}

func (c *Client) Handle_PWD_CHALLENGE(server *Server, pkg *packet.Packet) CmdError {
	var response string
	if err := pkg.Unpack(&response); err != nil {
		return CriticalCmdPacketError{err.Error()}
	}
	if c.expectedResponse != response {
		return CriticalCmdPacketError{"WRONG_PASSWORD"}
	}
	// Password is fine
	switch c.State() {
	case HANDSHAKE:
		c.permissions = server.UserDb().Permissions(c.userName)
		c.nonce = server.UserDb().GenerateDowngradedUserNonce(c.userName, c.userName)
		return c.findReplaceCandidates(server, true)
	case CHECK_PWD:
		c.setStateRaw(HANDSHAKE)
		permissions := server.UserDb().Permissions(c.userName)
		c.SendPacket("PWD_OK", c.userName, permissions.String())
	default:
		c.SendPacket("ERROR", "PWD_CHALLENGE", "Invalid connection state")
		c.Disconnect(server)
	}
	return nil
}

func (c *Client) findReplaceCandidates(server *Server, isRegisteredOnServer bool) CmdError {
	// Check for clients which are using the same nonce
	c.replaceCandidates = server.FindClientsToReplace(c.nonce, c.userName)
	if len(c.replaceCandidates) == 0 {
		// The host of a hosted game keeps its name while the game waits for it.
		// Only the same identity may take the name (and with it the game);
		// anybody else must pick another one, otherwise the host could never
		// come back to its game.
		if hosted := server.HostedGameOf(c.userName); hosted != nil {
			if hosted.nonceMatches(c.nonce) {
				return c.loginDone(server)
			}
			c.findUnconnectedName(server)
			return nil
		}
		// Noone connected with our nonce
		// TODO(Notabilis): Maybe do the ContainsName() check here case-insensitive?
		//                  Having "Peter" and "peter" is quite strange. Same for HasClient().
		if server.HasClient(c.userName) == nil && (isRegisteredOnServer || !server.UserDb().ContainsName(c.userName)) {
			// Name not in use
			return c.loginDone(server)
		} else if (server.HasClient(c.userName) == server.HasIRCClient(c.userName)) && isRegisteredOnServer {
			// Name is used on IRC but belongs to a registered user on the metaserver
			return c.loginDone(server)
		}
		// Name is in use or registered for someone else: Search for a free one
		c.findUnconnectedName(server)
		return nil
	}
	c.checkCandidates(server)
	return nil
}

func (c *Client) loginDone(server *Server) CmdError {
	if !c.stateIs(HANDSHAKE) {
		log.Printf("Told to finish login of client %v but client already is logged in. Disconnecting.", c.Name())
		c.SendPacket("ERROR", "LOGIN", "ALREADY_LOGGED_IN")
		c.Disconnect(server)
		return nil
	}

	log.Printf("Client %v logged in (%v, version %v, %v)", c.userName, c.buildId, c.protocolVersion, c.permissions)

	c.SendPacket("LOGIN", c.userName, c.permissions.String())
	if c.protocolVersion <= BUILD19 {
		// Old MotD, now only used in build 19 and older. Newer client display this text locally
		c.SendPacket("CHAT", "", "Welcome on the Widelands Metaserver!", "system")

	}
	c.SendPacket("TIME", int(time.Now().Unix()))
	if c.protocolVersion <= BUILD19 {
		c.SendPacket("CHAT", "", "Our forums can be found at:", "system")
		c.SendPacket("CHAT", "", "https://www.widelands.org/forum/", "system")
		c.SendPacket("CHAT", "", "For reporting bugs, visit:", "system")
		c.SendPacket("CHAT", "", "https://www.widelands.org/wiki/ReportingBugs/", "system")
	}
	server.AddClient(c)
	c.setState(CONNECTED, server)

	if len(server.Motd()) != 0 {
		c.SendPacket("CHAT", "", server.Motd(), "system")
	}
	c.replaceCandidates = nil

	// If a game is hosted on behalf of this identity, the host is back: take it
	// over so the game becomes joinable for everybody else. The takeover
	// announces GAMES_UPDATE itself.
	if hosted := server.HostedGameOf(c.userName); hosted != nil {
		c.takeOverGameFor(hosted, server)
	}
	return nil

}

func (c *Client) checkCandidates(server *Server) {
	if !c.stateIs(HANDSHAKE) {
		log.Printf("Told to check candidates for client %v but client already is logged in. Disconnecting.", c.Name())
		c.SendPacket("ERROR", "LOGIN", "ALREADY_LOGGED_IN")
		c.Disconnect(server)
		return
	}
	log.Printf("Client %v checks for client to replace, %v found", c.userName, len(c.replaceCandidates))
	if len(c.replaceCandidates) == 0 {
		c.findUnconnectedName(server)
		return
	}
	var oldClient *Client
	oldClient, c.replaceCandidates = c.replaceCandidates[0], c.replaceCandidates[1:]
	if oldClient.userName != c.userName && c.permissions != UNREGISTERED {
		// TODO(Notabilis): This can probably done later when the oldClient really is replaced
		// Other username: Drop permissions
		c.nonce = server.UserDb().GenerateDowngradedUserNonce(c.userName, oldClient.userName)
		c.permissions = UNREGISTERED
	}
	if oldClient.pendingLogin != nil {
		// If there is a login pending, skip the old client
		c.checkCandidates(server)
		return
	}
	if oldClient.stateIs(RECENTLY_DISCONNECTED) {
		// Already known as offline
		c.userName = oldClient.userName
		server.RemoveClient(oldClient)
		c.loginDone(server)
		// loginDone already picks up any hosted game of this identity.
	} else {
		// Start a fast ping and check whether the client is still active
		oldClient.restartPingLoop(server.PingCycleTime() / 5)
		oldClient.pendingLogin = c
	}
}

func (c *Client) findUnconnectedName(server *Server) {
	log.Printf("Client %v generates new name", c.userName)
	nameIndex := 0
	baseName := c.userName
	loops := 0
	for {
		loops++
		if loops > 1000 {
			// This code should never be reached but there is an unreproduced bug where this loop
			// looped forever. See https://github.com/widelands/widelands-metaserver/issues/38
			log.Printf("ERROR: Tried to find an unused name for client %v but failed 1000 times. This should not happen", baseName)
			c.Disconnect(server)
			return
		}
		// Generate new name
		nameIndex++
		c.userName = fmt.Sprintf("%s%d", baseName, nameIndex)

		if server.UserDb().ContainsName(c.userName) {
			continue
		}

		oldClient := server.HasClient(c.userName)
		if oldClient == nil {
			// Found a free name
			if c.protocolVersion >= BUILD20 && (c.permissions == REGISTERED || c.permissions == SUPERUSER) {
				c.nonce = server.UserDb().GenerateDowngradedUserNonce(baseName, c.userName)
			}
			c.permissions = UNREGISTERED
			c.loginDone(server)
			return
		}
	}
}

// Only for legacy clients
func (client *Client) Handle_RELOGIN(server *Server, pkg *packet.Packet) CmdError {
	if !client.stateIs(HANDSHAKE) {
		return CriticalCmdPacketError{"ALREADY_LOGGED_IN"}
	}
	var isRegisteredOnServer bool
	var protocolVersion int
	var userName, buildId, nonce string
	if err := pkg.Unpack(&protocolVersion, &userName, &buildId, &isRegisteredOnServer); err != nil {
		return CriticalCmdPacketError{err.Error()}
	}

	if isRegisteredOnServer || protocolVersion >= BUILD20 {
		n, err := pkg.ReadString()
		if err != nil {
			return CriticalCmdPacketError{err.Error()}
		}
		nonce = n
	}

	// Check if the user has been banned
	if server.IsBannedClient(client) {
		if client.protocolVersion < BUILD21 {
			return CriticalCmdPacketError{"WRONG_PASSWORD"}
		} else {
			return CriticalCmdPacketError{"BANNED"}
		}
	}

	oldClient := server.HasClient(userName)
	if oldClient == nil {
		return CriticalCmdPacketError{"NOT_LOGGED_IN"}
	}

	informationMatches :=
		protocolVersion == oldClient.protocolVersion &&
			buildId == oldClient.buildId &&
			nonce == oldClient.nonce

	// Don't check permissions since they might have been different from what the client requested.
	// The current client understands the "permission downgrade" but I can't modify the old one.

	if !informationMatches {
		return CriticalCmdPacketError{"WRONG_INFORMATION"}
	}

	client.timeLastMessage = time.Now()
	client.protocolVersion = oldClient.protocolVersion
	client.permissions = oldClient.permissions
	client.userName = oldClient.userName
	client.buildId = oldClient.buildId
	client.setGamePointerOnly(oldClient.Game())
	client.nonce = oldClient.nonce

	log.Printf("Client %v wants to reconnect.\n", client.Name())
	if oldClient.stateIs(RECENTLY_DISCONNECTED) {
		log.Printf(" Successfully immediately, because we had a recent disconnect")
		// successfulRelogin picks up the hosted game of this identity and
		// announces the game update itself.
		client.successfulRelogin(server, oldClient)
	} else {
		log.Printf(" Send to handshaking first")
		client.setStateRaw(HANDSHAKE)
		// Force a quicker ping now, so that handshaking goes smoothly.
		oldClient.restartPingLoop(server.PingCycleTime() / 3)
		oldClient.pendingLogin = client
	}
	return nil
}

func (client *Client) Handle_GAME_OPEN(server *Server, pkg *packet.Packet) CmdError {
	var gameName string
	if client.protocolVersion == BUILD19 {
		var maxPlayer int
		if err := pkg.Unpack(&gameName, &maxPlayer); err != nil {
			return CmdPacketError{err.Error()}
		}
	} else {
		if err := pkg.Unpack(&gameName); err != nil {
			return CmdPacketError{err.Error()}
		}
	}

	if existing := server.HasGame(gameName); existing != nil {
		// The very same host repeating GAME_OPEN (which the real client does
		// after a relogin) only needs the ticket again. It must not create a
		// second game and must not disturb the running one.
		sameHost := existing.Host() == client.Name() && existing.nonceMatches(client.Nonce())
		if sameHost && !existing.IsRemoved() &&
			(client.Game() == existing || existing.IsHosted()) {
			if existing.IsHosted() {
				if client.reopenHostedGame(server, existing) {
					return nil
				}
				return CmdPacketError{"GAME_EXISTS"}
			}
			client.resendGameOpen(server, existing)
			return nil
		}
		return CmdPacketError{"GAME_EXISTS"}
	}

	// The client might host a game already (e.g. after a relogin). Do not
	// silently create a second one under a different name.
	if client.Game() != nil && client.Game().Host() == client.Name() && !client.Game().IsRemoved() {
		return CmdPacketError{"GAME_EXISTS"}
	}

	if client.protocolVersion == BUILD19 {
		// Client does not support the relay server. Let him host his game
		log.Printf("Starting new game '%v' on computer of host %v", gameName, client.Name())
		game := NewGame(client.userName, client.buildId, server, gameName, false /* do not use relay */)
		if game == nil {
			return CmdPacketError{"GAME_EXISTS"}
		}
		game.SetHostNonce(client.Nonce())
		game.SetHostConnection(client)
		client.setGame(game, server)
	} else {
		// Client does support the relay server. Start a game there
		log.Printf("Starting new game '%v' on relay for host %v", gameName, client.Name())
		challenge, response, success := client.relayCredentials(server)
		if !success {
			// Should not happen
			log.Printf("Error: Failed to generate challenge/response for client %v when opening game on relay", client.userName)
			client.Disconnect(server)
			return nil
		}
		created := server.RelayCreateGame(gameName, response)
		if !created {
			// Not good. Should not happen
			return CmdPacketError{"RELAY_ERROR"}
		}
		game := NewGame(client.userName, client.buildId, server, gameName, true /* use relay */)
		if game == nil {
			// Somebody was faster; do not leave a game behind on the relay.
			server.RelayRemoveGame(gameName)
			return CmdPacketError{"GAME_EXISTS"}
		}
		game.SetHostNonce(client.Nonce())
		game.SetHostConnection(client)
		game.SetRelayPassword(response)
		game.SetRelayChallenge(challenge)
		client.sendGameOpenReply(server, challenge)
		client.setGame(game, server)
	}

	log.Printf("Client %v hosts game '%v'", client.userName, gameName)
	return nil
}

func (client *Client) relayCredentials(server *Server) (string, string, bool) {
	if client.permissions == REGISTERED || client.permissions == SUPERUSER {
		return server.UserDb().GenerateChallengeResponsePairFromUsername(client.userName)
	}
	return GenerateChallengeResponsePairFromSecret(client.nonce)
}

// sendGameOpenReply tells the host where the relay is and how to authenticate
// as the host of its game.
func (client *Client) sendGameOpenReply(server *Server, challenge string) {
	ips := server.GetRelayAddresses()
	// Send that IP address version first the client is using
	if client.conn.RemoteAddr().(*net.TCPAddr).IP.To4() != nil {
		client.SendPacket("GAME_OPEN", challenge, ips.ipv4, true, ips.ipv6)
	} else {
		client.SendPacket("GAME_OPEN", challenge, ips.ipv6, true, ips.ipv4)
	}
}

// reopenHostedGame makes a returning host the owner of its hosted game again
// when it opens the same game name. The relay ticket is not recreated if it is
// still known; when recreating, the same password is used so the relay game
// stays the one the host knows.
func (client *Client) reopenHostedGame(server *Server, game *Game) bool {
	if !game.nonceMatches(client.Nonce()) {
		return false
	}
	if !server.ReclaimGame(game, client) {
		return false
	}
	client.setGame(game, server)
	game.StartPingCycle(server)

	if game.UsesRelay() {
		client.recreateRelayGame(server, game)
	}
	log.Printf("Client %v reopened hosted game '%v'", client.Name(), game.Name())
	return true
}

// resendGameOpen answers a repeated GAME_OPEN of the current host. The game
// stays exactly as it is; this only hands the relay ticket to the client again.
func (client *Client) resendGameOpen(server *Server, game *Game) {
	if !game.UsesRelay() {
		// Self hosted (legacy) game: the client already knows the host address.
		client.SendPacket("GAME_OPEN")
		return
	}
	challenge := game.RelayChallenge()
	if challenge == "" {
		var response string
		var success bool
		challenge, response, success = client.relayCredentials(server)
		if !success {
			return
		}
		if game.RelayPassword() == "" {
			game.SetRelayPassword(response)
		}
		game.SetRelayChallenge(challenge)
	}
	client.sendGameOpenReply(server, challenge)
}

func (client *Client) Handle_GAME_CONNECT(server *Server, pkg *packet.Packet) CmdError {
	gameName, err := pkg.ReadString()
	if err != nil {
		return CmdPacketError{err.Error()}
	}

	game := server.HasGame(gameName)
	if game == nil {
		return CmdPacketError{"NO_SUCH_GAME"}
	}
	// A hosted game is still visible, but it can not be joined until its host
	// came back. Report it as gone so the client does not wait for an IP.
	if game.IsHosted() || game.IsRemoved() {
		return CmdPacketError{"NO_SUCH_GAME"}
	}
	// One player can only be in one game at a time. Moving to another game is
	// allowed: this is exactly how a client switches tables, and it must not
	// leave a ghost entry in the old game. Leaving the game a client hosts
	// would end it, so that case is refused instead.
	if old := client.Game(); old != nil && old != game {
		if old.Host() == client.Name() {
			return CmdPacketError{"NO_SUCH_GAME"}
		}
		client.setGame(nil, server)
	}

	log.Printf("Client %v joined game '%v'", client.userName, game.Name())
	if client.protocolVersion == BUILD19 {
		if game.UsesRelay() {
			// Should never happen. The game should be a legacy game,
			// since the client only sees those as open
			return CmdPacketError{"NO_SUCH_GAME"}
		}
		// Legacy client: Send the IPv4 address, which is the only one the client has
		host := server.HasClient(game.Host())
		if host == nil {
			// Host connection is gone, the game is (about to be) hosted.
			return CmdPacketError{"NO_SUCH_GAME"}
		}
		client.SendPacket("GAME_CONNECT", host.remoteIp())
	} else {
		// Newer client which possibly supports two IPs and uses the relay
		ips := server.GetRelayAddresses()
		// Send that IP address version first the client is using
		if client.conn.RemoteAddr().(*net.TCPAddr).IP.To4() != nil {
			client.SendPacket("GAME_CONNECT", ips.ipv4, true, ips.ipv6)
		} else {
			client.SendPacket("GAME_CONNECT", ips.ipv6, true, ips.ipv4)
		}
	}
	client.setGame(game, server)
	return nil
}

func (client *Client) Handle_GAME_START(server *Server, pkg *packet.Packet) CmdError {
	game := client.Game()
	if game == nil {
		return InvalidPacketError{}
	}

	if game.Host() != client.Name() {
		return CmdPacketError{"DEFICIENT_PERMISSION"}
	}

	// Only the connection that currently owns the game may start it. A late
	// GAME_START from an earlier incarnation, or while the game is hosted,
	// must not change the game state.
	if !game.OwnsConnection(client) || game.IsHosted() || game.IsRemoved() {
		return nil
	}

	client.SendPacket("GAME_START")
	game.SetState(server, RUNNING)
	return nil
}

func (client *Client) Handle_GAME_DISCONNECT(server *Server, pkg *packet.Packet) CmdError {
	game := client.Game()
	if game == nil {
		// Nothing to leave. Repeated requests are harmless.
		return nil
	}

	if game.Host() == client.Name() {
		// The host closing the game means the game ends for everybody. This
		// has to work whether it is still alive or was suspended because the
		// host connection was lost earlier. RemoveGame detaches this client and
		// announces the removal, so no separate update is sent here.
		//
		// Only the connection that currently owns the game may close it. A
		// late GAME_DISCONNECT from an old connection of the same identity
		// must not kill a game that was already taken over again.
		if !game.OwnsConnection(client) {
			log.Printf("Ignoring close of game '%v' by stale connection of %v", game.Name(), client.Name())
			return nil
		}
		log.Printf("Host %v closes game '%v'", client.Name(), game.Name())
		server.CloseGame(game)
		return nil
	}

	log.Printf("Client %v leaves game '%v'", client.Name(), game.Name())
	client.setGame(nil, server)
	return nil
}

func (client *Client) Handle_CLIENTS(server *Server, pkg *packet.Packet) CmdError {
	var nrClients int = 0
	nFields := 4
	if client.protocolVersion < BUILD20 {
		nFields = 5
	}
	server.ForeachActiveClient(func(otherClient *Client) {
		// Hide IRC users in the lobby of build19 clients. They would appear
		// at the top of the player list, confusing the user
		if client.protocolVersion == BUILD19 && otherClient.permissions == IRC {
			return
		}
		// Only list clients that have been announced
		if !otherClient.wasAnnounced && otherClient != client {
			return
		}
		nrClients++
	})
	data := make([]interface{}, 2+nrClients*nFields)

	data[0] = "CLIENTS"
	data[1] = nrClients
	n := 2
	server.ForeachActiveClient(func(otherClient *Client) {
		if client.protocolVersion == BUILD19 && otherClient.permissions == IRC {
			return
		}
		if !otherClient.wasAnnounced && otherClient != client {
			return
		}
		data[n+0] = otherClient.userName
		data[n+1] = otherClient.buildId
		if game := otherClient.Game(); game != nil {
			data[n+2] = game.Name()
		} else {
			data[n+2] = ""
		}
		data[n+3] = otherClient.permissions.String()
		if client.protocolVersion < 4 {
			data[n+4] = ""
		}
		n += nFields
	})
	client.SendPacket(data...)
	return nil
}

func (client *Client) Handle_GAMES(server *Server, pkg *packet.Packet) CmdError {
	nrGames := server.NrGames()
	data := make([]interface{}, 2+nrGames*3)

	isReleaseBuild := func(b string) bool {
		return strings.HasPrefix(b, "build-")
	}
	releaseClient := isReleaseBuild(client.buildId)
	versionsMatch := func(game *Game) bool {
		// Its the same version? Of course that works
		if game.BuildId() == client.buildId {
			return true
		}
		// It might work if both are development clients
		return !releaseClient && !isReleaseBuild(game.BuildId())
	}

	data[0] = "GAMES"
	data[1] = nrGames
	n := 2
	server.ForeachGame(func(game *Game) {
		data[n+0] = game.Name()
		data[n+1] = game.BuildId()
		state := game.State()
		if client.protocolVersion == BUILD19 {
			data[n+2] = !game.UsesRelay() && state == CONNECTABLE && game.BuildId() == client.buildId
		} else {
			if !game.UsesRelay() || !versionsMatch(game) {
				data[n+2] = "CLOSED"
			} else if state == CONNECTABLE {
				data[n+2] = "SETUP"
			} else if state == RUNNING {
				data[n+2] = "RUNNING"
			} else {
				// HOSTED (the host connection was lost) and the half second
				// before the host connects to the relay are not joinable, but
				// the game is still listed.
				data[n+2] = "CLOSED"
			}
		}
		n += 3
	})
	client.SendPacket(data...)
	return nil
}
