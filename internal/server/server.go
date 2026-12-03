package server

import (
	"database/sql"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"raven/internal/auth/oauthbearer"
	"raven/internal/blobstorage"
	"raven/internal/conf"
	"raven/internal/db"
	"raven/internal/models"
	"raven/internal/server/auth"
)

type IMAPServer struct {
	dbManager *db.DBManager
	certPath  string
	keyPath   string
	s3Storage *blobstorage.S3BlobStorage
	cfg       *conf.Config
	oauthVal  *oauthbearer.Validator
	// sessions tracks established connections so the server can shut down
	// gracefully: stop accepting, let in-flight commands finish within the
	// grace window, then force-close whatever is left.
	sessions *sessionRegistry
}

func NewIMAPServer(dbManager *db.DBManager) *IMAPServer {
	server := &IMAPServer{
		dbManager: dbManager,
		certPath:  "/certs/fullchain.pem",
		keyPath:   "/certs/privkey.pem",
		s3Storage: nil,
		sessions:  newSessionRegistry(DefaultShutdownGracePeriod),
	}

	server.initOAuthValidation()

	return server
}

// NewIMAPServerWithS3 creates a new IMAP server with S3 blob storage support
func NewIMAPServerWithS3(dbManager *db.DBManager, s3Storage *blobstorage.S3BlobStorage) *IMAPServer {
	server := &IMAPServer{
		dbManager: dbManager,
		certPath:  "/certs/fullchain.pem",
		keyPath:   "/certs/privkey.pem",
		s3Storage: s3Storage,
		sessions:  newSessionRegistry(DefaultShutdownGracePeriod),
	}

	server.initOAuthValidation()

	return server
}

// ensureSessions lazily creates the registry so servers built as bare structs
// (as some tests do) still work.
func (s *IMAPServer) ensureSessions() *sessionRegistry {
	if s.sessions == nil {
		s.sessions = newSessionRegistry(DefaultShutdownGracePeriod)
	}
	return s.sessions
}

// SetShutdownGracePeriod configures how long established sessions may finish
// in-flight work before they are force-closed.
func (s *IMAPServer) SetShutdownGracePeriod(grace time.Duration) {
	s.ensureSessions().setGrace(grace)
}

// ShutdownGracePeriod returns the configured graceful shutdown window.
func (s *IMAPServer) ShutdownGracePeriod() time.Duration {
	return s.ensureSessions().gracePeriod()
}

// BeginShutdown stops the server from accepting new sessions and interrupts
// sessions that are waiting for their next command so they can answer BYE.
// Established commands that are already running are left to finish within the
// grace window; call Shutdown (or WaitForSessions) to enforce it.
func (s *IMAPServer) BeginShutdown() {
	s.ensureSessions().beginShutdown()
}

// IsShuttingDown reports whether BeginShutdown/Shutdown has been called.
func (s *IMAPServer) IsShuttingDown() bool {
	return s.ensureSessions().isStopping()
}

// WaitForSessions blocks until every established session ended or the grace
// window expires, then force-closes the stragglers and waits for their
// handlers to unwind. It is safe to call WaitForSessions after BeginShutdown.
func (s *IMAPServer) WaitForSessions() {
	registry := s.ensureSessions()
	grace := registry.gracePeriod()

	remaining := registry.wait(grace)
	if len(remaining) == 0 {
		log.Printf("IMAP: graceful shutdown complete; all sessions closed normally")
		return
	}

	registry.forceCloseAll(remaining)
	// Give the force-closed handlers time to unwind so the database is not
	// closed while a session is still using it.
	if leftover := registry.wait(30 * time.Second); len(leftover) > 0 {
		log.Printf("IMAP: %d session(s) still active after force close; closing database anyway", len(leftover))
	}
}

// Shutdown performs a full graceful shutdown: refuse new sessions, interrupt
// idle ones, wait for in-flight commands up to the grace window, then
// force-close the rest.
func (s *IMAPServer) Shutdown() {
	registry := s.ensureSessions()
	log.Printf("IMAP: starting graceful shutdown (grace window %s)", registry.gracePeriod())
	registry.beginShutdown()
	s.WaitForSessions()
}

func (s *IMAPServer) initOAuthValidation() {
	cfg, err := conf.LoadConfig()
	if err != nil {
		log.Printf("IMAP OAUTHBEARER: config load skipped at init: %v", err)
		return
	}

	validator, err := oauthbearer.NewValidator(oauthbearer.Config{
		IssuerURL: cfg.OAuthIssuer,
		JWKSURL:   cfg.OAuthJWKSURL,
		Audiences: cfg.OAuthAudience,
		ClockSkew: time.Duration(cfg.OAuthSkewSec) * time.Second,
	})
	if err != nil {
		log.Printf("IMAP OAUTHBEARER: validator init skipped at startup: %v", err)
		return
	}

	s.cfg = cfg
	s.oauthVal = validator
}

// GetConfig returns cached process configuration loaded at startup.
func (s *IMAPServer) GetConfig() *conf.Config {
	return s.cfg
}

// GetOAuthValidator returns the shared OAuth validator instance.
func (s *IMAPServer) GetOAuthValidator() *oauthbearer.Validator {
	return s.oauthVal
}

// SetS3Storage sets the S3 blob storage (useful for adding storage after creation)
func (s *IMAPServer) SetS3Storage(s3Storage *blobstorage.S3BlobStorage) {
	s.s3Storage = s3Storage
}

// GetS3Storage returns the S3 blob storage
func (s *IMAPServer) GetS3Storage() *blobstorage.S3BlobStorage {
	return s.s3Storage
}

// SetTLSCertificates sets custom TLS certificate paths (useful for testing)
func (s *IMAPServer) SetTLSCertificates(certPath, keyPath string) {
	s.certPath = certPath
	s.keyPath = keyPath
}

func (s *IMAPServer) HandleConnection(conn net.Conn) {
	registry := s.ensureSessions()

	// Refuse new work once shutdown has begun: tell the client with BYE
	// instead of silently dropping it.
	sess := newSession(conn)
	if !registry.register(sess) {
		sess.setReason("server shutting down")
		writeSessionResponse(conn, "* BYE Server shutting down")
		_ = conn.Close()
		return
	}
	defer registry.unregister(sess)

	wrapped := attachSession(sess, conn)
	defer sess.finish()

	state := &models.ClientState{
		Authenticated: false,
		Conn:          wrapped,
	}

	// Greeting - use BuildCapabilities so greeting and CAPABILITY command are always in sync
	s.sendGreeting(wrapped, false)

	handleClient(s, wrapped, state)
}

func (s *IMAPServer) sendGreeting(conn net.Conn, isTLS bool) {
	s.sendResponse(conn, fmt.Sprintf("* OK [CAPABILITY %s] SQLite IMAP server ready", strings.Join(auth.BuildCapabilities(s, isTLS), " ")))
}

// ===== Helper functions for new schema =====

// EnsureUserAndMailboxes ensures user database exists and has default mailboxes (exported for commands)
func (s *IMAPServer) EnsureUserAndMailboxes(email string) error {
	// Get user database (this will create default mailboxes if it's a new user)
	_, err := s.dbManager.GetUserDB(email)
	if err != nil {
		return fmt.Errorf("failed to initialize user database: %v", err)
	}
	return nil
}

// GetUserDB returns the database connection for a user (exported for commands)
func (s *IMAPServer) GetUserDB(email string) (*sql.DB, error) {
	return s.dbManager.GetUserDB(email)
}

// GetSelectedDB returns the selected user's database (exported for commands)
func (s *IMAPServer) GetSelectedDB(state *models.ClientState) (*sql.DB, error) {
	email := resolveStateEmail(state)
	userDB, err := s.dbManager.GetUserDB(email)
	return userDB, err
}

func resolveStateEmail(state *models.ClientState) string {
	if state.Email != "" {
		return state.Email
	}
	if state.Username == "" {
		if state.UserID > 0 {
			if email := getTestUserEmail(state.UserID); email != "" {
				return email
			}
			if email := getSingleTestUserEmail(); email != "" {
				return email
			}
			return fmt.Sprintf("user-%d@localhost", state.UserID)
		}
		return ""
	}
	if strings.Contains(state.Username, "@") {
		return state.Username
	}
	return state.Username + "@localhost"
}

// GetSharedDB returns the shared database connection (exported for commands)
func (s *IMAPServer) GetSharedDB() *sql.DB {
	return s.dbManager.GetSharedDB()
}

// GetDBManager returns the database manager (exported for commands)
func (s *IMAPServer) GetDBManager() *db.DBManager {
	return s.dbManager
}

// GetCertPath returns the TLS certificate path (exported for commands)
func (s *IMAPServer) GetCertPath() string {
	return s.certPath
}

// GetKeyPath returns the TLS key path (exported for commands)
func (s *IMAPServer) GetKeyPath() string {
	return s.keyPath
}

// GetUserDomain extracts domain only from an explicit email value (exported for commands)
func (s *IMAPServer) GetUserDomain(username string) string {
	// If username contains @, extract domain
	if strings.Contains(username, "@") {
		parts := strings.Split(username, "@")
		if len(parts) == 2 {
			return strings.Trim(parts[1], ".")
		}
	}

	return ""
}

// ExtractUsername removes domain from username if present (exported for commands)
func (s *IMAPServer) ExtractUsername(email string) string {
	if strings.Contains(email, "@") {
		parts := strings.Split(email, "@")
		return parts[0]
	}
	return email
}

// HandleSSLConnection handles SSL/TLS connections (delegates to auth package)
func (s *IMAPServer) HandleSSLConnection(conn net.Conn) {
	registry := s.ensureSessions()

	sess := newSession(conn)
	if !registry.register(sess) {
		sess.setReason("server shutting down")
		writeSessionResponse(conn, "* BYE Server shutting down")
		_ = conn.Close()
		return
	}
	defer registry.unregister(sess)

	wrapped := attachSession(sess, conn)
	defer sess.finish()
	clientHandler := func(tlsConn net.Conn, state *models.ClientState) {
		// sendGreeting and handleClient run on the TLS connection, which stays
		// inside the session wrapper so writes remain serialized.
		sessionBound := attachSession(sess, tlsConn)
		state.Conn = sessionBound
		// Send greeting for SSL/TLS connections
		s.sendGreeting(sessionBound, true)
		handleClient(s, sessionBound, state)
	}
	auth.HandleSSLConnectionWithCerts(clientHandler, wrapped, s.certPath, s.keyPath)
}
