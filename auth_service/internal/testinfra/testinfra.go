// Package testinfra provides process-level dependencies for the
// integration tests: a throwaway PostgreSQL database and an embedded NATS
// server. Nothing in this file is used by the shipping binary; it is only
// compiled into the test binaries of the auth service.
package testinfra

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

// Database spins up a disposable PostgreSQL instance. It prefers an
// environment-provided DSN (TEST_DATABASE_URL) and otherwise starts a
// container through the local Docker daemon.
type Database struct {
	Host     string
	Port     uint16
	Name     string
	User     string
	Password string

	containerID string
}

func (d *Database) DSN() string {
	return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		d.User, d.Password, d.Host, d.Port, d.Name)
}

// StartDatabase returns a migrated database and a cleanup function. If
// TEST_DATABASE_URL is set the existing database is used as-is (callers are
// expected to point it at a schema that is safe to truncate).
func StartDatabase() (*Database, func(), error) {
	ctx := context.Background()

	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn != "" {
		cfg, err := parseDSN(dsn)
		if err != nil {
			return nil, nil, err
		}
		if err := cfg.migrate(ctx); err != nil {
			return nil, nil, err
		}
		return cfg, func() {}, nil
	}

	db := &Database{
		Host:     "127.0.0.1",
		Name:     "auth_test_db",
		User:     "auth_test_db_user",
		Password: "changeit",
	}

	port, containerID, err := startPostgresContainer(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	db.Port = port
	db.containerID = containerID

	if err := db.migrate(ctx); err != nil {
		stopContainer(containerID)
		return nil, nil, err
	}

	cleanup := func() {
		if db.containerID != "" {
			stopContainer(db.containerID)
		}
	}

	return db, cleanup, nil
}

func parseDSN(dsn string) (*Database, error) {
	// postgres://user:pass@host:port/db?sslmode=disable
	rest := strings.TrimPrefix(dsn, "postgres://")
	if rest == dsn {
		rest = strings.TrimPrefix(dsn, "postgresql://")
	}
	if i := strings.Index(rest, "?"); i >= 0 {
		rest = rest[:i]
	}
	auth, addr, ok := strings.Cut(rest, "@")
	if !ok {
		return nil, fmt.Errorf("invalid TEST_DATABASE_URL: missing credentials")
	}
	user, pass, ok := strings.Cut(auth, ":")
	if !ok {
		return nil, fmt.Errorf("invalid TEST_DATABASE_URL: missing password")
	}
	hostPort, name, ok := strings.Cut(addr, "/")
	if !ok {
		return nil, fmt.Errorf("invalid TEST_DATABASE_URL: missing database name")
	}
	host, portStr, err := net.SplitHostPort(hostPort)
	if err != nil {
		return nil, fmt.Errorf("invalid TEST_DATABASE_URL: %w", err)
	}
	port, err := strconvParseUint16(portStr)
	if err != nil {
		return nil, err
	}
	host = strings.Trim(host, "[]")
	return &Database{
		Host:     host,
		Port:     port,
		Name:     name,
		User:     user,
		Password: pass,
	}, nil
}

func (d *Database) migrate(ctx context.Context) error {
	pool, err := pgxpool.New(ctx, d.DSN())
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := applySchema(ctx, pool); err != nil {
		return err
	}
	return nil
}

// StartNATS boots an in-process NATS server and returns its URL together
// with a cleanup function.
func StartNATS() (string, func(), error) {
	opts := &natsserver.Options{
		Host:   "127.0.0.1",
		Port:   -1, // pick a free port
		NoSigs: true,
		NoLog:  true,
	}
	ns, err := natsserver.NewServer(opts)
	if err != nil {
		return "", nil, err
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		ns.Shutdown()
		return "", nil, fmt.Errorf("nats server did not become ready")
	}
	url := ns.ClientURL()
	cleanup := func() {
		ns.Shutdown()
		ns.WaitForShutdown()
	}
	return url, cleanup, nil
}

// WriteRSAKeys writes an ephemeral RSA key pair into dir and returns the
// private/public paths. Keys are never shared between tests.
func WriteRSAKeys(dir string) (string, string, error) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", err
	}
	privatePath := filepath.Join(dir, "private.pem")
	publicPath := filepath.Join(dir, "public.pem")

	privPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})
	if err := os.WriteFile(privatePath, privPEM, 0o600); err != nil {
		return "", "", err
	}

	derBytes, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		return "", "", err
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: derBytes})
	if err := os.WriteFile(publicPath, pubPEM, 0o600); err != nil {
		return "", "", err
	}

	return privatePath, publicPath, nil
}

// -------------------------------------------------------------------------
// docker helpers (kept intentionally tiny so no extra module is required)
// -------------------------------------------------------------------------

func startPostgresContainer(ctx context.Context, db *Database) (uint16, string, error) {
	ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	args := []string{
		"run", "--rm", "-d",
		"-e", "POSTGRES_USER=" + db.User,
		"-e", "POSTGRES_PASSWORD=" + db.Password,
		"-e", "POSTGRES_DB=" + db.Name,
		"-p", "127.0.0.1::5432",
		"postgres:16-alpine",
	}
	cmd := exec.CommandContext(ctxTimeout, "docker", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, "", fmt.Errorf("failed to start postgres container: %v: %s", err, string(out))
	}
	containerID := strings.TrimSpace(string(out))

	portOut, err := exec.CommandContext(ctxTimeout, "docker", "port", containerID, "5432/tcp").Output()
	if err != nil {
		stopContainer(containerID)
		return 0, "", fmt.Errorf("failed to inspect postgres port: %w", err)
	}
	hostPort := lastNonEmptyLine(string(portOut))
	_, portStr, err := net.SplitHostPort(hostPort)
	if err != nil {
		stopContainer(containerID)
		return 0, "", fmt.Errorf("could not parse container port %q: %w", hostPort, err)
	}
	port, err := strconvParseUint16(portStr)
	if err != nil {
		stopContainer(containerID)
		return 0, "", err
	}

	db.Port = port
	if err := waitForPostgres(ctxTimeout, db, 60*time.Second); err != nil {
		stopContainer(containerID)
		return 0, "", err
	}
	return port, containerID, nil
}

func waitForPostgres(ctx context.Context, db *Database, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pool, err := pgxpool.New(ctx, db.DSN())
		if err == nil {
			pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err = pool.Ping(pingCtx)
			cancel()
			pool.Close()
			if err == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("postgres at %s:%d did not accept queries", db.Host, db.Port)
}

func stopContainer(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "docker", "stop", id).Run()
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}
	return ""
}
