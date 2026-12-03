package main

import (
	. "gopkg.in/check.v1"
	"time"
)

// These tests cover the hosting life cycle: a game must survive the loss of its
// host connection for a while, must be joinable again after the host took it
// over, and must be removed exactly once when nobody does.
//
// The server sends GAMES_UPDATE/CLIENTS_UPDATE subscriptions interleaved with
// replies, so the helpers below look for a specific command instead of relying
// on strict packet order.

func matchPacket(c *C, pkt []string, expected []interface{}) {
	c.Check(len(pkt), Equals, len(expected))
	for i := 0; i < len(pkt) && i < len(expected); i++ {
		switch expect := expected[i].(type) {
		case Matching:
			c.Check(pkt[i], Matches, string(expect))
		default:
			c.Check(pkt[i], Equals, expected[i])
		}
	}
}

// expectCommand waits for the first packet with the given command and checks
// its payload.
func expectCommand(c *C, f FakeConn, timeout time.Duration, expected ...interface{}) {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			c.Errorf("Packet %v did not arrive", expected)
			return
		}
		select {
		case pkt := <-f.Packets:
			if len(pkt.RawData) == 0 || len(expected) == 0 || pkt.RawData[0] != expected[0] {
				continue
			}
			matchPacket(c, pkt.RawData, expected)
			return
		case <-time.After(remaining):
		}
	}
}

func grabPackets(f FakeConn, window time.Duration) [][]string {
	var result [][]string
	deadline := time.After(window)
	for {
		select {
		case pkt := <-f.Packets:
			result = append(result, pkt.RawData)
		case <-deadline:
			return result
		}
	}
}

func countPackets(packets [][]string, command string) int {
	count := 0
	for _, p := range packets {
		if len(p) == 1 && p[0] == command {
			count++
		}
	}
	return count
}

// drain removes packets that are already queued.
func drain(f FakeConn) {
	for {
		select {
		case <-f.Packets:
		default:
			return
		}
	}
}

type HostingSuite struct{}

var _ = Suite(&HostingSuite{})

// waitFor polls a condition for up to a second.
func waitFor(c *C, what string, condition func() bool) {
	for i := 0; i < 200; i++ {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.Fatalf("Timed out waiting for %v", what)
}

// hostingSetup logs a host in and opens a (relay) game, without any initial
// ping reply: the game is in INITIAL_SETUP. A second client joins it, so the
// game has a host and one other player.
func hostingSetup(c *C) (*Server, []FakeConn) {
	server, clients := SetupServer(c, 4)
	server.SetClientForgetTimeout(time.Second)
	server.SetHostingTimeout(time.Second)
	server.SetGamePingTimeout(time.Hour) // Ping cycle is irrelevant here.

	ExpectLoginAsUnregisteredWorks(c, clients[0], "bert")
	ExpectLoginAsUnregisteredWorks(c, clients[1], "ernie")
	WaitForLoginToFinish()

	SendPacket(clients[0], "GAME_OPEN", "my cool game")
	waitFor(c, "game to be created", func() bool { return server.HasGame("my cool game") != nil })
	waitFor(c, "host to be in its game", func() bool {
		host := server.HasClient("bert")
		return host != nil && host.Game() != nil
	})

	SendPacket(clients[1], "GAME_CONNECT", "my cool game")
	waitFor(c, "second player to join", func() bool {
		c := server.HasClient("ernie")
		return c != nil && c.Game() != nil
	})

	time.Sleep(10 * time.Millisecond)
	drain(clients[0])
	drain(clients[1])

	return server, clients
}

// waitForHosted waits until the named game is in its hosted state.
func waitForHosted(c *C, server *Server, name string) {
	waitFor(c, "game to be hosted", func() bool {
		game := server.HasGame(name)
		return game != nil && game.IsHosted()
	})
}

// Test that a hosted game stays in the list, marked as not joinable, while its
// other players are kept.
func (h *HostingSuite) TestGameStaysListedWhileHosted(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "CLOSED")

	// Disconnected clients are not listed in CLIENTS, as before. The hosted
	// game itself keeps the host as its owner.
	SendPacket(clients[1], "CLIENTS")
	expectCommand(c, clients[1], 300*time.Millisecond, "CLIENTS", "1",
		"ernie", "build-16", "my cool game", "UNREGISTERED")

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a hosted game can not be joined until its host came back.
func (h *HostingSuite) TestHostedGameCannotBeJoined(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")
	drain(clients[2])

	SendPacket(clients[2], "LOGIN", BUILD21, "alice", "build-16", false, "nonce-alice")
	expectCommand(c, clients[2], 300*time.Millisecond, "LOGIN", "alice", "UNREGISTERED")
	expectCommand(c, clients[2], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()

	SendPacket(clients[2], "GAME_CONNECT", "my cool game")
	expectCommand(c, clients[2], 300*time.Millisecond,
		"ERROR", "GAME_CONNECT", "NO_SUCH_GAME")

	// The game is still there, still hosted.
	c.Assert(server.HasGame("my cool game").IsHosted(), Equals, true)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that the original host logging in again takes the game over, making it
// joinable for everybody.
func (h *HostingSuite) TestHostTakesOverHostedGame(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")
	drain(clients[1])
	drain(clients[3])

	SendPacket(clients[3], "LOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	expectCommand(c, clients[3], 300*time.Millisecond, "LOGIN", "bert", "UNREGISTERED")
	expectCommand(c, clients[3], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()

	// The other player is told that the game is available again.
	expectCommand(c, clients[1], 300*time.Millisecond, "GAMES_UPDATE")

	game := server.HasGame("my cool game")
	c.Assert(game.IsHosted(), Equals, false)
	c.Assert(game.State(), Equals, CONNECTABLE)
	c.Assert(game.HostConnection(), NotNil)

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "SETUP")

	// And a new player can join it.
	SendPacket(clients[2], "LOGIN", BUILD21, "alice", "build-16", false, "nonce-alice")
	expectCommand(c, clients[2], 300*time.Millisecond, "LOGIN", "alice", "UNREGISTERED")
	expectCommand(c, clients[2], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()
	SendPacket(clients[2], "GAME_CONNECT", "my cool game")
	expectCommand(c, clients[2], 300*time.Millisecond,
		"GAME_CONNECT", "127.0.0.1", "true", "::1")

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a hosted game is removed exactly once when nobody takes it over,
// leaving neither a ghost game nor ghost players behind.
func (h *HostingSuite) TestHostedGameExpiresOnce(c *C) {
	server, clients := hostingSetup(c)
	server.SetHostingTimeout(60 * time.Millisecond)

	server.SetClientForgetTimeout(200 * time.Millisecond)
	clients[0].Close()
	waitForHosted(c, server, "my cool game")
	drain(clients[1])
	waitFor(c, "game to disappear", func() bool { return server.HasGame("my cool game") == nil })

	packets := grabPackets(clients[1], 300*time.Millisecond)
	c.Check(countPackets(packets, "GAMES_UPDATE"), Equals, 1)

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond, "GAMES", "0")

	SendPacket(clients[1], "CLIENTS")
	expectCommand(c, clients[1], 300*time.Millisecond, "CLIENTS", "1",
		"ernie", "build-16", "", "UNREGISTERED")

	// The host identity is forgotten after the forget timeout: no ghost
	// client survives either.
	waitFor(c, "host identity to be forgotten", func() bool { return server.HasClient("bert") == nil })

	ExpectServerToShutdownCleanly(c, server)
}

// Test that the host leaving on purpose closes the game immediately, even if it
// was hosted because of an earlier lost connection.
func (h *HostingSuite) TestHostLeavingWhileHostedClosesGame(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")
	drain(clients[1])

	// Host reconnects and leaves the game on purpose.
	SendPacket(clients[3], "LOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	expectCommand(c, clients[3], 300*time.Millisecond, "LOGIN", "bert", "UNREGISTERED")
	expectCommand(c, clients[3], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()
	drain(clients[3])
	drain(clients[1])

	// Let the broadcasts of the takeover itself drain.
	time.Sleep(20 * time.Millisecond)
	drain(clients[1])

	SendPacket(clients[3], "GAME_DISCONNECT")
	waitFor(c, "game to be closed", func() bool { return server.HasGame("my cool game") == nil })

	packets := grabPackets(clients[1], 300*time.Millisecond)
	c.Logf("packets after close: %v", packets)
	c.Check(countPackets(packets, "GAMES_UPDATE"), Equals, 1)
	c.Check(countPackets(packets, "CLIENTS_UPDATE"), Equals, 1)

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond, "GAMES", "0")

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a late GAME_DISCONNECT from an old connection does not close a
// hosted game.
func (h *HostingSuite) TestLateDisconnectFromOldConnectionIsIgnored(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")
	drain(clients[1])

	// The old connection's message arrives after the game is hosted.
	SendPacket(clients[0], "GAME_DISCONNECT")
	time.Sleep(20 * time.Millisecond)

	c.Assert(server.HasGame("my cool game"), NotNil)
	c.Assert(server.HasGame("my cool game").IsHosted(), Equals, true)

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "CLOSED")

	ExpectServerToShutdownCleanly(c, server)
}

// Test that one game name always maps to one game, even when somebody else
// tries to open it while it is hosted.
func (h *HostingSuite) TestGameNameStaysSingleValued(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	// A different identity uses the same name: it gets a new name.
	SendPacket(clients[2], "LOGIN", BUILD21, "bert", "build-16", false, "imposter-nonce")
	expectCommand(c, clients[2], 300*time.Millisecond, "LOGIN", "bert1", "UNREGISTERED")
	expectCommand(c, clients[2], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()

	SendPacket(clients[2], "GAME_OPEN", "my cool game")
	expectCommand(c, clients[2], 300*time.Millisecond, "ERROR", "GAME_OPEN", "GAME_EXISTS")

	c.Assert(server.NrGames(), Equals, 1)

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "CLOSED")

	ExpectServerToShutdownCleanly(c, server)
}

// Test that the very same host repeating GAME_OPEN does not create a second
// game and does not change the game list.
func (h *HostingSuite) TestRepeatedGameOpenIsIdempotent(c *C) {
	server, clients := hostingSetup(c)

	drain(clients[1])
	SendPacket(clients[0], "GAME_OPEN", "my cool game")
	// The host gets the relay ticket again.
	expectCommand(c, clients[0], 300*time.Millisecond,
		"GAME_OPEN", Matching("\\w+"), "127.0.0.1", "true", "::1")

	// No game list change for the other player.
	time.Sleep(20 * time.Millisecond)
	packets := grabPackets(clients[1], 50*time.Millisecond)
	c.Check(countPackets(packets, "GAMES_UPDATE"), Equals, 0)
	c.Check(server.NrGames(), Equals, 1)

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "CLOSED")

	ExpectServerToShutdownCleanly(c, server)
}

// Test that the relay reporting the game as closed does not kill a hosted
// game, since the host may come back for it.
func (h *HostingSuite) TestRelayCloseDoesNotKillHostedGame(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")
	drain(clients[1])

	server.GameClosed("my cool game")
	time.Sleep(20 * time.Millisecond)

	game := server.HasGame("my cool game")
	c.Assert(game, NotNil)
	c.Assert(game.IsHosted(), Equals, true)

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "CLOSED")

	ExpectServerToShutdownCleanly(c, server)
}

// Test that shutdown removes games that are currently hosted and does not hang
// or leave clients behind.
func (h *HostingSuite) TestShutdownCleansHostedGames(c *C) {
	server, clients := hostingSetup(c)
	server.SetHostingTimeout(time.Hour) // Would keep the game much longer.

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	ExpectServerToShutdownCleanly(c, server)

	c.Assert(server.HasGame("my cool game"), IsNil)
	c.Assert(server.NrActiveClients(), Equals, 0)
	c.Assert(server.NrGames(), Equals, 0)
}

// Test that a member of the hosted game leaving frees its slot while the host
// is gone, and the remaining players stay attached.
func (h *HostingSuite) TestPlayersStayConsistentAcrossHosting(c *C) {
	server, clients := hostingSetup(c)

	SendPacket(clients[2], "LOGIN", BUILD21, "alice", "build-16", false, "nonce-alice")
	expectCommand(c, clients[2], 300*time.Millisecond, "LOGIN", "alice", "UNREGISTERED")
	expectCommand(c, clients[2], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()
	SendPacket(clients[2], "GAME_CONNECT", "my cool game")
	waitFor(c, "alice to join", func() bool {
		alice := server.HasClient("alice")
		return alice != nil && alice.Game() != nil
	})

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	SendPacket(clients[1], "GAME_DISCONNECT")
	waitFor(c, "ernie to leave the game", func() bool {
		ernie := server.HasClient("ernie")
		return ernie != nil && ernie.Game() == nil
	})

	// Both surviving players are attached exactly once: ernie left the game
	// but is still in the lobby, alice is still in the hosted game.
	ernie := server.HasClient("ernie")
	alice := server.HasClient("alice")
	c.Assert(ernie, NotNil)
	c.Assert(alice, NotNil)
	c.Assert(ernie.Game(), IsNil)
	c.Assert(alice.Game(), NotNil)
	c.Assert(alice.Game().Name(), Equals, "my cool game")
	c.Assert(server.NrGames(), Equals, 1)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a takeover racing with a late GAME_DISCONNECT from the old
// connection leaves the game alive: the old connection is no longer the owner,
// so its close request is ignored.
func (h *HostingSuite) TestOldConnectionCloseDoesNotKillReclaimedGame(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	// The original host comes back in the meantime.
	SendPacket(clients[3], "LOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	expectCommand(c, clients[3], 300*time.Millisecond, "LOGIN", "bert", "UNREGISTERED")
	expectCommand(c, clients[3], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()
	waitFor(c, "game to be reclaimed", func() bool {
		game := server.HasGame("my cool game")
		return game != nil && !game.IsHosted()
	})

	// Now the old connection's close request arrives. The game stays.
	SendPacket(clients[0], "GAME_DISCONNECT")
	time.Sleep(20 * time.Millisecond)

	game := server.HasGame("my cool game")
	c.Assert(game, NotNil)
	c.Assert(game.IsHosted(), Equals, false)
	c.Assert(game.HostConnection(), Equals, server.HasClient("bert"))

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a late PONG from the old connection does not bring the hosted game
// back and does not disturb the game either.
func (h *HostingSuite) TestLatePongFromOldConnectionIsIgnored(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	SendPacket(clients[0], "PONG")
	time.Sleep(20 * time.Millisecond)
	c.Assert(server.HasGame("my cool game"), NotNil)
	c.Assert(server.HasGame("my cool game").IsHosted(), Equals, true)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that many takeovers and close requests in a row keep exactly one game
// and end with it removed once.
func (h *HostingSuite) TestDuplicateTakeoversAndCloses(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	// The host comes back once and then repeats GAME_OPEN, which must be
	// idempotent and must not create a second game.
	SendPacket(clients[3], "LOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	expectCommand(c, clients[3], 300*time.Millisecond, "LOGIN", "bert", "UNREGISTERED")
	expectCommand(c, clients[3], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()
	waitFor(c, "game to be reclaimed", func() bool {
		game := server.HasGame("my cool game")
		return game != nil && !game.IsHosted()
	})
	for i := 0; i < 3; i++ {
		SendPacket(clients[3], "GAME_OPEN", "my cool game")
	}
	time.Sleep(20 * time.Millisecond)
	c.Assert(server.NrGames(), Equals, 1)

	// Repeated close requests: the first closes the game, the rest are
	// ignored and must not produce extra broadcasts or a second removal.
	drain(clients[1])
	for i := 0; i < 3; i++ {
		SendPacket(clients[3], "GAME_DISCONNECT")
	}
	waitFor(c, "game to be closed", func() bool { return server.HasGame("my cool game") == nil })
	time.Sleep(20 * time.Millisecond)

	packets := grabPackets(clients[1], 100*time.Millisecond)
	c.Check(countPackets(packets, "GAMES_UPDATE"), Equals, 1)
	c.Assert(server.NrGames(), Equals, 0)
	c.Assert(server.HasGame("my cool game"), IsNil)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a game which was hosted, taken over and hosted again can still be
// joined, and that the second hosting period also expires only once.
func (h *HostingSuite) TestRepeatedHostingPeriods(c *C) {
	server, clients := hostingSetup(c)
	server.SetHostingTimeout(80 * time.Millisecond)

	// First hosting period: the host comes back before it expires.
	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	SendPacket(clients[3], "LOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	expectCommand(c, clients[3], 300*time.Millisecond, "LOGIN", "bert", "UNREGISTERED")
	expectCommand(c, clients[3], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()
	waitFor(c, "game to be reclaimed", func() bool {
		game := server.HasGame("my cool game")
		return game != nil && !game.IsHosted()
	})

	// Second hosting period: the host loses its connection again and never
	// comes back.
	clients[3].Close()
	waitForHosted(c, server, "my cool game")
	drain(clients[1])
	waitFor(c, "game to disappear", func() bool { return server.HasGame("my cool game") == nil })

	packets := grabPackets(clients[1], 300*time.Millisecond)
	c.Check(countPackets(packets, "GAMES_UPDATE"), Equals, 1)
	c.Assert(server.NrGames(), Equals, 0)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a legacy RELOGIN by the host takes over the hosted game.
func (h *HostingSuite) TestLegacyReloginTakesOverHostedGame(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")
	drain(clients[1])

	SendPacket(clients[3], "RELOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	expectCommand(c, clients[3], 300*time.Millisecond, "RELOGIN")
	waitFor(c, "game to be reclaimed", func() bool {
		game := server.HasGame("my cool game")
		return game != nil && !game.IsHosted()
	})

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "SETUP")

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a game which had started survives a hosting period and is restored
// to a joinable state when the host comes back. The relay game itself died with
// the host, so the returning host opens a fresh setup and players rejoin.
func (h *HostingSuite) TestRunningGameSurvivesHosting(c *C) {
	server, clients := hostingSetup(c)

	SendPacket(clients[0], "GAME_START")
	expectCommand(c, clients[0], 300*time.Millisecond, "GAME_START")
	waitFor(c, "game to be running", func() bool {
		game := server.HasGame("my cool game")
		return game != nil && game.State() == RUNNING
	})

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	// While hosted the game stays in the list but is not joinable.
	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "CLOSED")

	SendPacket(clients[3], "LOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	expectCommand(c, clients[3], 300*time.Millisecond, "LOGIN", "bert", "UNREGISTERED")
	expectCommand(c, clients[3], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()
	waitFor(c, "game to be reclaimed", func() bool {
		game := server.HasGame("my cool game")
		return game != nil && !game.IsHosted()
	})

	// The game is back and joinable again, as a fresh setup.
	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "SETUP")
	c.Assert(server.NrGames(), Equals, 1)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that the host re-opening the same game while it is hosted recreates the
// game (a takeover via GAME_OPEN) without creating a second entry.
func (h *HostingSuite) TestGameOpenTakesOverHostedGame(c *C) {
	server, clients := hostingSetup(c)

	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	SendPacket(clients[3], "LOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	expectCommand(c, clients[3], 300*time.Millisecond, "LOGIN", "bert", "UNREGISTERED")
	expectCommand(c, clients[3], 300*time.Millisecond, "TIME", Matching("\\d+"))
	WaitForLoginToFinish()
	waitFor(c, "game to be reclaimed", func() bool {
		game := server.HasGame("my cool game")
		return game != nil && !game.IsHosted()
	})
	drain(clients[3])

	SendPacket(clients[3], "GAME_OPEN", "my cool game")
	expectCommand(c, clients[3], 300*time.Millisecond,
		"GAME_OPEN", Matching("\\w+"), "127.0.0.1", "true", "::1")
	c.Assert(server.NrGames(), Equals, 1)
	c.Assert(server.HasGame("my cool game").HostConnection(), Equals, server.HasClient("bert"))

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a hosted game that is lost forever does not come back when a client
// with an unrelated nonce sends late messages.
func (h *HostingSuite) TestGhostGameDoesNotComeBack(c *C) {
	server, clients := hostingSetup(c)
	server.SetHostingTimeout(40 * time.Millisecond)

	clients[0].Close()
	waitFor(c, "game to disappear", func() bool { return server.HasGame("my cool game") == nil })

	// Late messages from the old connection must not resurrect anything.
	SendPacket(clients[0], "GAME_OPEN", "my cool game")
	SendPacket(clients[0], "PONG")
	SendPacket(clients[0], "GAME_DISCONNECT")
	time.Sleep(20 * time.Millisecond)

	c.Assert(server.NrGames(), Equals, 0)
	c.Assert(server.HasGame("my cool game"), IsNil)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that the old connection closing at the same moment the host reconnects
// and opens a new game does not leave two games or two memberships.
func (h *HostingSuite) TestReconnectAndReopenRace(c *C) {
	server, clients := hostingSetup(c)

	// The host loses its connection.
	clients[0].Close()
	waitForHosted(c, server, "my cool game")

	// The host comes back and immediately sends both LOGIN and GAME_OPEN, in
	// quick succession. The takeover must happen once, with one game.
	SendPacket(clients[3], "LOGIN", BUILD21, "bert", "build-16", false, "nonce-bert")
	SendPacket(clients[3], "GAME_OPEN", "my cool game")
	expectCommand(c, clients[3], 500*time.Millisecond, "LOGIN", "bert", "UNREGISTERED")
	expectCommand(c, clients[3], 500*time.Millisecond, "GAME_OPEN",
		Matching("\\w+"), "127.0.0.1", "true", "::1")
	waitFor(c, "single game", func() bool {
		return server.NrGames() >= 0 && server.HasGame("my cool game") != nil
	})
	time.Sleep(20 * time.Millisecond)

	// Exactly one game exists and one host is attached to it.
	c.Assert(server.HasGame("my cool game"), NotNil)
	count := 0
	server.ForeachGame(func(game *Game) { count++ })
	c.Assert(count, Equals, 1)

	hostedCount := 0
	players := 0
	for _, cl := range server.allClients() {
		if cl.Permissions() == IRC {
			continue
		}
		if cl.Game() != nil {
			players++
			if cl.Game().Host() == cl.Name() && cl.Game() == server.HasGame("my cool game") {
				hostedCount++
			}
		}
	}
	c.Assert(hostedCount, Equals, 1)
	c.Assert(players <= 3, Equals, true)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that the client which hosted the game can not also be a player of a
// different game at the same time: joining another game either moves it or is
// refused, and the hosted game always keeps exactly one owner.
func (h *HostingSuite) TestOneGameMembershipPerPlayer(c *C) {
	server, clients := hostingSetup(c)

	// The second client opens a second game. A player may do that; it moves the
	// player out of the first game, and must not leave a ghost membership.
	SendPacket(clients[1], "GAME_OPEN", "second game")
	expectCommand(c, clients[1], 300*time.Millisecond, "GAME_OPEN",
		Matching("\\w+"), "127.0.0.1", "true", "::1")
	waitFor(c, "second game", func() bool { return server.HasGame("second game") != nil })
	game := server.HasGame("my cool game")
	game.mu.Lock()
	ernieIsPlayer := game.players["ernie"]
	game.mu.Unlock()
	c.Assert(ernieIsPlayer, Equals, false)

	// The host of "my cool game" never appears in the player list of any
	// other game and is only owned by "my cool game".
	host := server.HasClient("bert")
	c.Assert(host, NotNil)
	c.Assert(host.Game(), NotNil)
	c.Assert(host.Game().Name(), Equals, "my cool game")
	c.Assert(host.Game().Host(), Equals, "bert")

	// Exactly one host for the game, and the number of games that the player
	// "ernie" belongs to is at most one.
	membershipGames := 0
	server.ForeachGame(func(game *Game) {
		game.mu.Lock()
		active := game.players["ernie"]
		game.mu.Unlock()
		if active {
			membershipGames++
		}
	})
	c.Assert(membershipGames <= 1, Equals, true)

	ExpectServerToShutdownCleanly(c, server)
}

// Test that a host whose heartbeat times out also enters the hosted state, so
// a lost connection does not close the game no matter how it was detected.
func (h *HostingSuite) TestHostTimeoutEntersHostedState(c *C) {
	server, clients := hostingSetup(c)

	// Make the ping cycle tight so the missing PONG is detected quickly.
	server.SetPingCycleTime(30 * time.Millisecond)

	// The host accepts one PING but never answers the following one.
	SendPacket(clients[0], "PONG")
	waitFor(c, "a ping for the host", func() bool {
		select {
		case pkt := <-clients[0].Packets:
			return len(pkt.RawData) == 1 && pkt.RawData[0] == "PING"
		default:
			return false
		}
	})

	// Wait until the server declares the host gone; the game must be hosted,
	// not removed.
	waitForHosted(c, server, "my cool game")

	SendPacket(clients[1], "GAMES")
	expectCommand(c, clients[1], 300*time.Millisecond,
		"GAMES", "1", "my cool game", "build-16", "CLOSED")

	ExpectServerToShutdownCleanly(c, server)
}
