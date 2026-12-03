package main

import (
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"raven/internal/blobstorage"
	"raven/internal/conf"
	"raven/internal/db"
	"raven/internal/server"
)

const SERVER_IP = "0.0.0.0:143"
const SERVER_IP_SSL = "0.0.0.0:993"

func main() {
	// Command-line flags
	dbPath := flag.String("db", "/app/data/databases", "Path to database directory")
	configPath := flag.String("config", "/etc/raven/raven.yaml", "Path to configuration file")
	flag.Parse()

	log.Println("Starting Raven SQLite IMAP server...")

	// Initialize database manager
	dbManager, err := db.NewDBManager(*dbPath)
	if err != nil {
		log.Fatal("Failed to initialize database manager:", err)
	}
	// The database is closed only after every session has ended, at the end of
	// main, so in-flight commands are never cut off from their data.
	defer func() {
		if err := dbManager.Close(); err != nil {
			log.Printf("Error closing database manager: %v", err)
		}
	}()

	log.Printf("Database manager initialized: %s", *dbPath)

	// Try to load configuration for S3 blob storage
	var s3Storage *blobstorage.S3BlobStorage
	cfg, err := conf.LoadConfig()
	if err != nil {
		log.Printf("Warning: Failed to load config from %s: %v", *configPath, err)
		log.Println("S3 blob storage will be disabled")
	} else if cfg.BlobStorage.Enabled {
		log.Println("Initializing S3 blob storage...")
		s3Storage, err = blobstorage.NewS3BlobStorage(cfg.BlobStorage)
		if err != nil {
			log.Printf("Warning: Failed to initialize S3 blob storage: %v", err)
			log.Println("Falling back to local SQLite storage")
			s3Storage = nil
		} else {
			log.Printf("S3 blob storage initialized: %s (bucket: %s)", cfg.BlobStorage.Endpoint, cfg.BlobStorage.Bucket)
		}
	} else {
		log.Println("S3 blob storage is disabled in config, using local SQLite storage")
	}

	// Create IMAP server with S3 storage support
	imapServer := server.NewIMAPServerWithS3(dbManager, s3Storage)

	// Apply the configurable graceful-shutdown window.
	if cfg != nil {
		grace := time.Duration(cfg.ShutdownGraceSeconds) * time.Second
		imapServer.SetShutdownGracePeriod(grace)
		log.Printf("Graceful shutdown window: %s", grace)
	}

	// Handle termination signals by shutting down gracefully: stop accepting,
	// let in-flight commands finish within the grace window, then force-close.
	shutdownCh := make(chan struct{})
	shutdownDone := make(chan struct{})
	signalCh := make(chan os.Signal, 1)
	signal.Notify(signalCh, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		sig := <-signalCh
		log.Printf("Received signal %s; beginning graceful shutdown", sig)
		close(shutdownCh)
		imapServer.BeginShutdown()
		imapServer.WaitForSessions()
		close(shutdownDone)
	}()

	// Start plain IMAP (143)
	ln, err := net.Listen("tcp", SERVER_IP) // #nosec G102 -- Intentionally binding to all interfaces for IMAP server
	if err != nil {
		log.Fatal("Failed to start TCP listener:", err)
	}

	log.Printf("Raven SQLite IMAP server running on %s", SERVER_IP)
	log.Println("Configure your email client with:")
	log.Println("  Server: localhost (or container IP)")
	log.Println("  Port: 143")

	// Start IMAPS (993)
	lnSSL, err := net.Listen("tcp", SERVER_IP_SSL) // #nosec G102 -- Intentionally binding to all interfaces for IMAPS server
	if err != nil {
		_ = ln.Close()
		log.Fatal("Failed to start SSL TCP listener:", err)
	}

	log.Printf("Raven SQLite IMAPS server running on %s", SERVER_IP_SSL)
	log.Println("Configure your email client with:")
	log.Println("  Server: localhost (or container IP)")
	log.Println("  Port: 993")
	log.Println("  Security: SSL/TLS")

	go acceptLoop(ln, imapServer, false)
	go acceptLoop(lnSSL, imapServer, true)

	// Wait for a termination signal (or a listener that fails irrecoverably).
	<-shutdownCh

	// Stop accepting new connections. Closing the listeners makes the accept
	// loops return, and HandleConnection refuses anything already accepted.
	_ = ln.Close()
	_ = lnSSL.Close()

	// Wait for the sessions to drain (bounded by the grace window) before
	// returning so the deferred database close runs only after all sessions
	// have ended.
	<-shutdownDone

	log.Println("Raven SQLite IMAP server stopped")
}

// acceptLoop accepts connections until the listener is closed.
func acceptLoop(ln net.Listener, imapServer *server.IMAPServer, ssl bool) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if imapServer.IsShuttingDown() {
				return
			}
			log.Println("Accept error:", err)
			continue
		}

		if imapServer.IsShuttingDown() {
			// Shutdown started between Accept returning and serving the
			// connection. For plain IMAP, HandleConnection answers BYE then
			// closes. For implicit TLS the client has not handshaken yet, so
			// just close it.
			if ssl {
				_ = conn.Close()
			} else {
				go imapServer.HandleConnection(conn)
			}
			continue
		}

		if ssl {
			log.Printf("New SSL connection from: %s", conn.RemoteAddr())
			go imapServer.HandleSSLConnection(conn)
		} else {
			log.Printf("New connection from: %s", conn.RemoteAddr())
			go imapServer.HandleConnection(conn)
		}
	}
}
