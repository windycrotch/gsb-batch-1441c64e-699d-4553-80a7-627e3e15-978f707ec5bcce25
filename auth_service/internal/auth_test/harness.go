package authint

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	auth "github.com/afteracademy/gomicro/auth-service/api/auth"
	authMessage "github.com/afteracademy/gomicro/auth-service/api/auth/message"
	authMW "github.com/afteracademy/gomicro/auth-service/api/auth/middleware"
	"github.com/afteracademy/gomicro/auth-service/api/user"
	userModel "github.com/afteracademy/gomicro/auth-service/api/user/model"
	"github.com/afteracademy/gomicro/auth-service/config"
	"github.com/afteracademy/gomicro/auth-service/internal/testinfra"
	"github.com/afteracademy/goserve/v2/micro"
	"github.com/afteracademy/goserve/v2/postgres"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

const testPassword = "password123"

// harness wires a fully-real service stack (PostgreSQL, NATS, the gin router
// and the auth/user services) against disposable infrastructure. Each
// harness owns a fresh user so tests can run in parallel without sharing
// keystore state.
type harness struct {
	t       *testing.T
	env     *config.Env
	db      *testinfra.Database
	pool    *pgxpool.Pool
	dbIface postgres.Database
	http    *httptest.Server

	Auth auth.Service
	User user.Service

	UserID string
	Email  string
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}

	db, stopDB, err := testinfra.StartDatabase()
	require.NoError(t, err, "start database")
	t.Cleanup(stopDB)

	natsUrl, stopNATS, err := testinfra.StartNATS()
	require.NoError(t, err, "start nats")
	t.Cleanup(stopNATS)

	keysDir := t.TempDir()
	priv, pub, err := testinfra.WriteRSAKeys(keysDir)
	require.NoError(t, err, "write RSA keys")

	env := &config.Env{
		GoMode:                  gin.TestMode,
		DBHost:                  db.Host,
		DBPort:                  db.Port,
		DBName:                  db.Name,
		DBUser:                  db.User,
		DBUserPwd:               db.Password,
		DBMinPoolSize:           1,
		DBMaxPoolSize:           16,
		DBQueryTimeout:          30,
		NatsUrl:                 natsUrl,
		NatsServiceName:         "auth",
		NatsServiceVersion:      "1.0.0",
		NatsTimeoutSec:          10,
		RSAPrivateKeyPath:       priv,
		RSAPublicKeyPath:        pub,
		AccessTokenValiditySec:  7200,
		RefreshTokenValiditySec: 86400,
		TokenIssuer:             "api.goserve.afteracademy.com",
		TokenAudience:           "goserve.afteracademy.com",
	}

	h := &harness{t: t, env: env, db: db}

	pgxPool, err := pgxpool.New(context.Background(), db.DSN())
	require.NoError(t, err, "open pgx pool")
	h.pool = pgxPool
	t.Cleanup(pgxPool.Close)

	dbIface := postgres.NewDatabase(context.Background(), postgres.DbConfig{
		User:        db.User,
		Pwd:         db.Password,
		Host:        db.Host,
		Port:        db.Port,
		Name:        db.Name,
		MinPoolSize: 1,
		MaxPoolSize: 16,
		Timeout:     30 * time.Second,
	})
	dbIface.Connect()
	t.Cleanup(dbIface.Disconnect)
	h.dbIface = dbIface

	h.User = user.NewService(dbIface)
	h.Auth = auth.NewService(dbIface, env, h.User)

	// Seed the learner role and a user through the public user service so
	// the data matches what signup would create.
	_, err = h.User.CreateRole(userModel.RoleCodeLearner)
	if err != nil {
		// A role may already exist when the database is shared; ignore.
		t.Logf("create role: %v", err)
	}

	email := fmt.Sprintf("user-%d@example.com", time.Now().UnixNano())
	role, err := h.User.FetchRoleByCode(userModel.RoleCodeLearner)
	require.NoError(t, err, "fetch learner role")

	hashed, err := bcrypt.GenerateFromPassword([]byte(testPassword), 5)
	require.NoError(t, err, "hash password")

	created, err := h.User.CreateUser(email, string(hashed), "Test User", nil, []*userModel.Role{role})
	require.NoError(t, err, "create user")
	require.NotNil(t, created)

	h.UserID = created.ID.String()
	h.Email = email

	// Bind NATS with the real controller so the authentication endpoint and
	// the HTTP middleware share this exact auth service instance.
	natsClient := micro.NewNatsClient(&micro.Config{
		NatsUrl:            env.NatsUrl,
		NatsServiceName:    env.NatsServiceName,
		NatsServiceVersion: env.NatsServiceVersion,
		Timeout:            time.Duration(env.NatsTimeoutSec) * time.Second,
	})
	t.Cleanup(natsClient.Disconnect)

	router := micro.NewRouter(gin.TestMode, natsClient)
	authProvider := authMW.NewAuthenticationProvider(h.Auth, h.User)
	authzProvider := authMW.NewAuthorizationProvider(h.Auth)
	router.LoadControllers([]micro.Controller{
		auth.NewController(authProvider, authzProvider, h.Auth, h.User),
		user.NewController(authProvider, authzProvider, h.User),
	})
	h.http = httptest.NewServer(router.GetEngine())
	t.Cleanup(h.http.Close)

	require.NoError(t, waitForNATS(natsUrl), "wait for nats")
	return h
}

func waitForNATS(url string) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		nc, err := nats.Connect(url)
		if err == nil {
			nc.Close()
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("nats %s not reachable", url)
}

// apiResponse mirrors the envelope produced by goserve's network sender.
type apiResponse struct {
	Code    string          `json:"code"`
	Status  int             `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type tokenPair struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

func (h *harness) do(method, path string, body any, accessToken string) (*apiResponse, int) {
	h.t.Helper()

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(h.t, err)
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequest(method, h.http.URL+path, reader)
	require.NoError(h.t, err)
	req.Header.Set("Content-Type", "application/json")
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}

	res, err := http.DefaultClient.Do(req)
	require.NoError(h.t, err)
	defer res.Body.Close()

	var parsed apiResponse
	raw, err := io.ReadAll(res.Body)
	require.NoError(h.t, err)
	if len(raw) > 0 {
		require.NoError(h.t, json.Unmarshal(raw, &parsed), "unmarshal body: %s", string(raw))
	}
	return &parsed, res.StatusCode
}

// signIn performs a normal sign-in and returns the fresh token pair, which
// exercises the unchanged registration/login flow as a precondition.
func (h *harness) signIn() tokenPair {
	h.t.Helper()
	res, status := h.do(http.MethodPost, "/signin/basic", map[string]string{
		"email":    h.Email,
		"password": testPassword,
	}, "")
	require.Equal(h.t, http.StatusOK, status, "signin status: %+v", res)

	var out struct {
		Tokens tokenPair `json:"tokens"`
	}
	require.NoError(h.t, json.Unmarshal(res.Data, &out), "decode signin tokens")
	require.NotEmpty(h.t, out.Tokens.AccessToken)
	require.NotEmpty(h.t, out.Tokens.RefreshToken)
	return out.Tokens
}

func (h *harness) refresh(tokens tokenPair) (*apiResponse, int) {
	h.t.Helper()
	return h.do(http.MethodPost, "/token/refresh", map[string]string{
		"refreshToken": tokens.RefreshToken,
	}, tokens.AccessToken)
}

func (h *harness) signOut(accessToken string) (*apiResponse, int) {
	h.t.Helper()
	return h.do(http.MethodDelete, "/signout", nil, accessToken)
}

// authenticateNATS sends a token to the auth service's NATS
// "authentication" endpoint, exactly as other services would. It uses the
// same message envelope helper (micro.MsgToJson) that production clients use.
func (h *harness) authenticateNATS(accessToken string) (string, error) {
	h.t.Helper()
	nc, err := nats.Connect(h.env.NatsUrl)
	if err != nil {
		return "", err
	}
	defer nc.Close()

	text := authMessage.NewText("Bearer " + accessToken)
	raw, err := micro.MsgToJson(text)
	if err != nil {
		return "", err
	}

	m, err := nc.Request("auth.authentication", raw, 5*time.Second)
	if err != nil {
		return "", err
	}
	if m == nil {
		return "", fmt.Errorf("no response from authentication endpoint")
	}

	var out struct {
		Data  json.RawMessage `json:"data"`
		Error *string         `json:"error"`
	}
	if err := json.Unmarshal(m.Data, &out); err != nil {
		return "", err
	}
	if out.Error != nil {
		return "", fmt.Errorf("nats error: %s", *out.Error)
	}
	return string(out.Data), nil
}

// activeKeystoreCount returns the number of active keystore rows for the
// harness user; it is the ground truth for the session invariants.
func (h *harness) activeKeystoreCount() int {
	h.t.Helper()
	var n int
	err := h.pool.QueryRow(
		context.Background(),
		`SELECT COUNT(*) FROM keystore WHERE user_id = $1 AND status = TRUE`,
		h.UserID,
	).Scan(&n)
	require.NoError(h.t, err)
	return n
}

func (h *harness) totalKeystoreCount() int {
	h.t.Helper()
	var n int
	err := h.pool.QueryRow(
		context.Background(),
		`SELECT COUNT(*) FROM keystore WHERE user_id = $1`,
		h.UserID,
	).Scan(&n)
	require.NoError(h.t, err)
	return n
}
