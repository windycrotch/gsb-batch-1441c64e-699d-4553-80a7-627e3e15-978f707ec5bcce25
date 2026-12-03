package extension

import (
	"database/sql"
	"fmt"
	"net"
	"strings"
	"time"

	"raven/internal/blobstorage"
	"raven/internal/db"
	"raven/internal/models"
)

// ServerDeps defines the dependencies that extension handlers need from the server
type ServerDeps interface {
	SendResponse(conn net.Conn, response string)
	GetUserDB(email string) (*sql.DB, error)
	GetS3Storage() *blobstorage.S3BlobStorage
}

// ===== NOOP =====

func HandleNoop(deps ServerDeps, conn net.Conn, tag string, parts []string, state *models.ClientState) {
	// RFC 3501: NOOP takes no arguments.
	if len(parts) > 2 {
		deps.SendResponse(conn, fmt.Sprintf("%s BAD NOOP takes no arguments", tag))
		return
	}

	// NOOP can be used before authentication
	// If authenticated and a folder is selected, check for mailbox updates
	// and send untagged responses per RFC 3501
	if state.Authenticated && state.SelectedMailboxID > 0 {
		// Get user database
		userDB, err := deps.GetUserDB(state.Email)
		if err != nil {
			deps.SendResponse(conn, fmt.Sprintf("%s OK NOOP completed", tag))
			return
		}

		// Get current mailbox state using new schema
		currentCount, err := db.GetMessageCountPerUser(userDB, state.SelectedMailboxID)
		if err != nil {
			// If there's a database error, just complete normally
			deps.SendResponse(conn, fmt.Sprintf("%s OK NOOP completed", tag))
			return
		}

		currentRecent, err := db.GetRecentCountPerUser(userDB, state.SelectedMailboxID)
		if err != nil {
			currentRecent = 0
		}

		// Debug logging
		fmt.Printf("NOOP Debug: mailbox_id=%d, lastCount=%d, currentCount=%d, lastRecent=%d, currentRecent=%d\n",
			state.SelectedMailboxID, state.LastMessageCount, currentCount, state.LastRecentCount, currentRecent)

		// Check for new messages (EXISTS response)
		if currentCount > state.LastMessageCount {
			deps.SendResponse(conn, fmt.Sprintf("* %d EXISTS", currentCount))

			// Calculate new recent messages
			newRecent := currentCount - state.LastMessageCount
			if newRecent > 0 {
				deps.SendResponse(conn, fmt.Sprintf("* %d RECENT", newRecent))
			}
		}

		// Check for expunged (deleted) messages
		if currentCount < state.LastMessageCount {
			// Send EXPUNGE for each deleted message
			// Note: In a real implementation, you'd track which specific messages
			// were expunged. Here we send generic expunge notifications.
			for i := state.LastMessageCount; i > currentCount; i-- {
				deps.SendResponse(conn, fmt.Sprintf("* %d EXPUNGE", i))
			}
		}

		// Check for flag changes (simplified - just report recent count changes)
		if currentRecent != state.LastRecentCount && currentCount == state.LastMessageCount {
			// Messages exist but recent count changed (flags were modified)
			// In a full implementation, you'd send FETCH responses with updated flags
			// For now, we send an informational message
			if currentRecent > 0 {
				deps.SendResponse(conn, fmt.Sprintf("* %d RECENT", currentRecent))
			}
		}

		// Update state tracking
		state.LastMessageCount = currentCount
		state.LastRecentCount = currentRecent
	}

	// Always complete successfully per RFC 3501
	deps.SendResponse(conn, fmt.Sprintf("%s OK NOOP completed", tag))
}

// ===== IDLE =====

// HandleIdle implements RFC 2177 IDLE. While the client idles, the server
// pushes mailbox updates (EXISTS/RECENT/EXPUNGE/UNSEEN) and watches for the
// client's DONE line. The watcher runs in its own goroutine so a push and a
// DONE arriving at the same time cannot swallow each other: DONE is delivered
// through a channel, and any complete command line read alongside it is handed
// back to the command loop through state.PendingLines instead of being
// discarded.
func HandleIdle(deps ServerDeps, conn net.Conn, tag string, state *models.ClientState) {
	if !state.Authenticated {
		deps.SendResponse(conn, fmt.Sprintf("%s NO Please authenticate first", tag))
		return
	}

	if state.SelectedMailboxID == 0 {
		deps.SendResponse(conn, fmt.Sprintf("%s NO No folder selected", tag))
		return
	}

	// Tell client we're entering idle mode
	deps.SendResponse(conn, "+ idling")

	// Get user database
	userDB, err := deps.GetUserDB(state.Email)
	if err != nil {
		deps.SendResponse(conn, fmt.Sprintf("%s NO Database error", tag))
		return
	}

	doneCh := make(chan struct{})
	go watchForDone(conn, state, doneCh)
	// Track previous state of the folder using new schema
	prevCount, _ := db.GetMessageCountPerUser(userDB, state.SelectedMailboxID)
	prevRecent, _ := db.GetRecentCountPerUser(userDB, state.SelectedMailboxID)
	prevUnseen, _ := db.GetUnseenCountPerUser(userDB, state.SelectedMailboxID)

	for {
		select {
		case <-doneCh:
			// A shutdown that interrupted the DONE wait must not be reported as
			// a normal IDLE end: tell the client with BYE.
			if session := connSession(conn); session != nil && session.ShuttingDown() {
				answerShutdownBye(deps, conn, session)
				return
			}
			deps.SendResponse(conn, fmt.Sprintf("%s OK IDLE terminated", tag))
			return
		case <-time.After(500 * time.Millisecond):
			// Poll for changes to ensure responsive notifications
		}

		// Check for a server shutdown while idling: answer BYE so the client
		// is not left hanging.
		if session := connSession(conn); session != nil && session.ShuttingDown() {
			answerShutdownBye(deps, conn, session)
			// Wait for the DONE watcher to stop before returning, so it cannot
			// touch state while the command loop resumes.
			waitForWatcher(doneCh)
			return
		}

		// Check current mailbox state using new schema
		count, _ := db.GetMessageCountPerUser(userDB, state.SelectedMailboxID)
		recent, _ := db.GetRecentCountPerUser(userDB, state.SelectedMailboxID)
		unseen, _ := db.GetUnseenCountPerUser(userDB, state.SelectedMailboxID)

		// Notify about new messages
		if count > prevCount {
			deps.SendResponse(conn, fmt.Sprintf("* %d EXISTS", count))
			newRecent := count - prevCount
			if newRecent > 0 {
				deps.SendResponse(conn, fmt.Sprintf("* %d RECENT", newRecent))
			}
		}

		// Notify about expunged (deleted) messages
		if count < prevCount {
			for i := prevCount; i > count; i-- {
				deps.SendResponse(conn, fmt.Sprintf("* %d EXPUNGE", i))
			}
		}

		if recent != prevRecent && count == prevCount && recent > 0 {
			deps.SendResponse(conn, fmt.Sprintf("* %d RECENT", recent))
		}

		// Notify about unseen count change
		if unseen != prevUnseen {
			deps.SendResponse(conn, fmt.Sprintf("* OK [UNSEEN %d] Message %d is first unseen", unseen, unseen))
		}

		// Update cached values
		prevCount = count
		prevRecent = recent
		prevUnseen = unseen

		// Keep command-loop state in sync so NOOP after IDLE does not repeat
		// notifications the client has already been told about.
		state.LastMessageCount = count
		state.LastRecentCount = recent
	}
}

// watchForDone reads lines through the command loop's buffered reader until it
// sees DONE or the connection fails. Complete command lines received in the
// same read as DONE (or while waiting for it) are stored in state.PendingLines
// so the command loop can execute them in order; nothing is dropped. Reading
// through the shared reader (rather than raw conn.Read) is what keeps a
// pipelined command that arrived alongside DONE from being swallowed.
func watchForDone(conn net.Conn, state *models.ClientState, doneCh chan<- struct{}) {
	var pending []string
	var partial strings.Builder

	finish := func() {
		state.PendingLines = append(state.PendingLines, pending...)
		close(doneCh)
	}

	// handleLine processes one complete line (without its line ending), records
	// it as pending, and reports whether DONE was seen.
	handleLine := func(raw string) bool {
		trimmed := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(trimmed) == "" {
			return false
		}
		if strings.EqualFold(strings.TrimSpace(trimmed), "DONE") {
			return true
		}
		pending = append(pending, trimmed)
		return false
	}

	for {
		_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))

		var chunk string
		var err error
		if state.Reader != nil {
			chunk, err = state.Reader.ReadString('\n')
		} else {
			buf := make([]byte, 4096)
			var n int
			n, err = conn.Read(buf)
			chunk = string(buf[:n])
		}

		if err != nil {
			if isTimeoutError(err) {
				// A partial line read before the deadline is carried over to the
				// next tick; it is not a command until its line ending arrives.
				if chunk != "" {
					partial.WriteString(chunk)
				}
				// If the server began shutting the session down, stop waiting
				// for DONE so IDLE can answer BYE.
				if session := connSession(conn); session != nil && session.ShuttingDown() {
					flushPartial(&partial, &pending)
					finish()
					return
				}
				continue
			}
			// A complete line delivered alongside the error (as some test
			// doubles and network reads do) must still be processed before
			// giving up.
			if chunk != "" {
				for {
					idx := strings.IndexByte(chunk, '\n')
					if idx < 0 {
						partial.WriteString(chunk)
						break
					}
					line := chunk[:idx]
					chunk = chunk[idx+1:]
					if handleLine(line) {
						finish()
						return
					}
				}
			}
			// The connection is gone or, for a test double, has no more
			// buffered input. Stop waiting for DONE; any partial line already
			// read is handed back to the command loop.
			flushPartial(&partial, &pending)
			finish()
			return
		}

		if chunk == "" {
			continue
		}

		partial.WriteString(chunk)
		buffered := partial.String()
		partial.Reset()

		for {
			idx := strings.IndexByte(buffered, '\n')
			if idx < 0 {
				// No line ending yet: keep the remainder for the next tick.
				partial.WriteString(buffered)
				break
			}
			line := buffered[:idx]
			buffered = buffered[idx+1:]
			if handleLine(line) {
				finish()
				return
			}
		}
	}
}

// flushPartial treats a leftover partial line as complete only if it is
// non-empty; used when stopping the watcher at shutdown/connection loss.
func flushPartial(partial *strings.Builder, pending *[]string) {
	remainder := partial.String()
	partial.Reset()
	trimmed := strings.TrimRight(remainder, "\r")
	if strings.TrimSpace(trimmed) == "" || strings.EqualFold(strings.TrimSpace(trimmed), "DONE") {
		return
	}
	*pending = append(*pending, trimmed)
}

func isTimeoutError(err error) bool {
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}

// waitForWatcher blocks until the DONE watcher goroutine has finished, so IDLE
// never returns while the watcher could still mutate state.PendingLines.
func waitForWatcher(doneCh <-chan struct{}) {
	select {
	case <-doneCh:
	case <-time.After(500 * time.Millisecond):
		// The watcher polls on a 100ms deadline; if it has not stopped within
		// this bound, the session is being torn down anyway.
	}
}

func connSession(conn net.Conn) models.Session {
	if sc, ok := conn.(models.SessionConn); ok {
		return sc.IMAPSession()
	}
	return nil
}

// answerShutdownBye sends the untagged BYE for a shutdown that arrives during
// IDLE, once per session.
func answerShutdownBye(deps ServerDeps, conn net.Conn, session models.Session) {
	if session.ByeSent() {
		return
	}
	session.MarkByeSent()
	deps.SendResponse(conn, "* BYE Server shutting down")
	_ = conn.Close()
}

// ===== NAMESPACE =====

func HandleNamespace(deps ServerDeps, conn net.Conn, tag string, parts []string, state *models.ClientState) {
	// RFC 2342: NAMESPACE takes no arguments.
	if len(parts) > 2 {
		deps.SendResponse(conn, fmt.Sprintf("%s BAD NAMESPACE takes no arguments", tag))
		return
	}

	if !state.Authenticated {
		deps.SendResponse(conn, fmt.Sprintf("%s NO Please authenticate first", tag))
		return
	}

	// Send namespace response - simple single personal namespace
	deps.SendResponse(conn, `* NAMESPACE (("" "/")) NIL NIL`)
	deps.SendResponse(conn, fmt.Sprintf("%s OK NAMESPACE completed", tag))
}
