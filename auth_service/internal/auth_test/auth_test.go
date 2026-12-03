package authint

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	auth "github.com/afteracademy/gomicro/auth-service/api/auth"
	"github.com/stretchr/testify/require"
)

// TestSignUpSignInFlowUnchanged guards the documented happy path: registration
// then login yields a usable token pair and exactly one active session.
func TestSignUpSignInFlowUnchanged(t *testing.T) {
	h := newHarness(t)

	email := "signup-" + h.UserID + "@example.com"
	res, status := h.do(http.MethodPost, "/signup/basic", map[string]any{
		"email":    email,
		"password": "password123",
		"name":     "Signup User",
	}, "")
	require.Equal(t, http.StatusOK, status, "signup status: %+v", res)

	var signup struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Tokens tokenPair `json:"tokens"`
	}
	require.NoError(t, json.Unmarshal(res.Data, &signup))
	require.NotEmpty(t, signup.Tokens.AccessToken)
	require.NotEmpty(t, signup.Tokens.RefreshToken)

	// The access token issued at signup must authenticate.
	raw, status := h.do(http.MethodGet, "/profile/mine", nil, signup.Tokens.AccessToken)
	require.Equal(t, http.StatusOK, status, "profile status: %+v", raw)

	// Signing in again works and issues a second independent session.
	login, status := h.do(http.MethodPost, "/signin/basic", map[string]string{
		"email":    email,
		"password": "password123",
	}, "")
	require.Equal(t, http.StatusOK, status, "login status: %+v", login)

	var signin struct {
		Tokens tokenPair `json:"tokens"`
	}
	require.NoError(t, json.Unmarshal(login.Data, &signin))
	require.NotEmpty(t, signin.Tokens.AccessToken)

	// Two active sessions exist for the freshly registered account.
	var count int
	err := h.pool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM keystore k JOIN users u ON u.id = k.user_id
		 WHERE u.email = $1 AND k.status = TRUE`, email).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 2, count)
}

// TestConcurrentRefreshOnlyOneWins fires many renewals with the same refresh
// token simultaneously and verifies the database-level guarantee: at most one
// succeeds, the rest are rejected, and exactly one active record remains.
func TestConcurrentRefreshOnlyOneWins(t *testing.T) {
	h := newHarness(t)
	tokens := h.signIn()
	require.Equal(t, 1, h.activeKeystoreCount())

	const workers = 12

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		success []tokenPair
	)
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, status := h.refresh(tokens)
			if status == http.StatusOK {
				var out tokenPair
				if err := json.Unmarshal(res.Data, &out); err == nil && out.AccessToken != "" {
					mu.Lock()
					success = append(success, out)
					mu.Unlock()
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	require.Len(t, success, 1, "exactly one refresh must succeed")
	require.Equal(t, 1, h.activeKeystoreCount(), "exactly one active record must remain")
	require.Equal(t, 1, h.totalKeystoreCount(), "no orphan records may be left")

	// The winning pair is fully usable on both authentication surfaces.
	winning := success[0]
	_, status := h.do(http.MethodGet, "/profile/mine", nil, winning.AccessToken)
	require.Equal(t, http.StatusOK, status, "winning access token must authenticate")
	_, err := h.authenticateNATS(winning.AccessToken)
	require.NoError(t, err, "winning access token must authenticate over NATS")

	// Every loser's token must be dead.
	_, status = h.do(http.MethodGet, "/profile/mine", nil, tokens.AccessToken)
	require.Equal(t, http.StatusUnauthorized, status, "old access token must be rejected")

	// Replaying the already-consumed refresh token is rejected.
	later, status := h.refresh(tokens)
	require.Equal(t, http.StatusUnauthorized, status, "replayed refresh token: %+v", later)
	require.Equal(t, 1, h.activeKeystoreCount())
}

// TestRefreshRollbackKeepsOldSession injects a failure after the old record
// was invalidated but before the new one is written, and asserts the old
// session survives untouched.
func TestRefreshRollbackKeepsOldSession(t *testing.T) {
	h := newHarness(t)
	tokens := h.signIn()
	require.Equal(t, 1, h.activeKeystoreCount())

	setRotateInsertHook(func() error {
		return errSimulatedWriteFailure
	})

	res, status := h.refresh(tokens)
	require.Equal(t, http.StatusInternalServerError, status, "refresh should fail: %+v", res)
	require.Equal(t, 1, h.activeKeystoreCount(), "old record must survive a failed write")
	require.Equal(t, 1, h.totalKeystoreCount())

	setRotateInsertHook(nil)

	// Because the old record survived, the original access token still
	// authenticates and the original refresh token can still be redeemed.
	_, status = h.do(http.MethodGet, "/profile/mine", nil, tokens.AccessToken)
	require.Equal(t, http.StatusOK, status, "old access token must remain valid")

	res, status = h.refresh(tokens)
	require.Equal(t, http.StatusOK, status, "original refresh token must remain redeemable: %+v", res)
	require.Equal(t, 1, h.activeKeystoreCount())
}

// TestSignOutRefreshRaceControlled interleaves signout and refresh that both
// target the same session. Whichever commits first wins; the loser must not
// resurrect or duplicate the session.
func TestSignOutRefreshRaceControlled(t *testing.T) {
	h := newHarness(t)

	// Case A: signout commits first, then refresh arrives.
	tokens := h.signIn()
	_, status := h.signOut(tokens.AccessToken)
	require.Equal(t, http.StatusOK, status, "signout status")
	require.Equal(t, 0, h.activeKeystoreCount())

	res, status := h.refresh(tokens)
	require.Equal(t, http.StatusUnauthorized, status, "refresh after signout must fail: %+v", res)
	require.Equal(t, 0, h.activeKeystoreCount(), "signout must not be undone")
	require.Equal(t, 0, h.totalKeystoreCount())

	// Case B: refresh commits first, signout on the old token arrives after.
	tokens = h.signIn()
	res, status = h.refresh(tokens)
	require.Equal(t, http.StatusOK, status, "refresh status: %+v", res)
	var out tokenPair
	require.NoError(t, json.Unmarshal(res.Data, &out))

	_, status = h.signOut(tokens.AccessToken)
	require.Equal(t, http.StatusUnauthorized, status, "signout with consumed access token must be rejected")
	require.Equal(t, 1, h.activeKeystoreCount(), "the rotated session must remain the only active record")

	// The new session still works; the old one is gone.
	_, status = h.do(http.MethodGet, "/profile/mine", nil, out.AccessToken)
	require.Equal(t, http.StatusOK, status, "rotated session must stay usable")
}

// TestSignOutAndRefreshConcurrent hammers signout/refresh pairs at the same
// moment repeatedly and asserts the outcome is always one of the two legal
// terminal states.
func TestSignOutAndRefreshConcurrent(t *testing.T) {
	h := newHarness(t)

	for i := 0; i < 8; i++ {
		tokens := h.signIn()
		require.Equal(t, 1, h.activeKeystoreCount())

		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			refreshOK bool
			signoutOK bool
			newTokens tokenPair
		)
		start := make(chan struct{})

		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			res, status := h.refresh(tokens)
			if status == http.StatusOK {
				var out tokenPair
				_ = json.Unmarshal(res.Data, &out)
				mu.Lock()
				refreshOK = true
				newTokens = out
				mu.Unlock()
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if _, status := h.signOut(tokens.AccessToken); status == http.StatusOK {
				mu.Lock()
				signoutOK = true
				mu.Unlock()
			}
		}()
		close(start)
		wg.Wait()

		// Invariant: the database must converge to either no session at all
		// (signout won) or exactly one live replacement session (refresh won).
		// It may never hold multiple records, and an active record may never
		// be present alongside leftovers.
		active := h.activeKeystoreCount()
		total := h.totalKeystoreCount()
		require.Equal(t, active, total, "no inactive leftovers may survive")
		require.LessOrEqual(t, total, 1, "at most one session record may remain")
		require.True(t, refreshOK || signoutOK, "at least one racing request must make progress")

		switch {
		case refreshOK:
			// Renewal rotated the session. Regardless of whether the racing
			// signout also returned 200 (against the now-deleted stale id),
			// the freshly issued pair must be the one live session.
			require.Equal(t, 1, total)
			require.NotEmpty(t, newTokens.AccessToken)
			_, status := h.do(http.MethodGet, "/profile/mine", nil, newTokens.AccessToken)
			require.Equal(t, http.StatusOK, status, "rotated session must authenticate")
			_, status = h.do(http.MethodGet, "/profile/mine", nil, tokens.AccessToken)
			require.Equal(t, http.StatusUnauthorized, status, "old session must be gone")
		default:
			// Signout won: nothing may survive.
			require.Equal(t, 0, total)
			_, status := h.do(http.MethodGet, "/profile/mine", nil, tokens.AccessToken)
			require.Equal(t, http.StatusUnauthorized, status, "signed-out session must not authenticate")
		}

		// Reset by signing out any survivor so the next iteration starts clean.
		if h.activeKeystoreCount() > 0 {
			_, err := h.pool.Exec(t.Context(),
				`DELETE FROM keystore WHERE user_id = $1`, h.UserID)
			require.NoError(t, err)
		}
	}
}

// TestRevokedTokenRejectedOverNATS ensures the NATS authentication endpoint
// uses the identical validity check as the HTTP middleware: a token that was
// invalidated by signout must be rejected there too.
func TestRevokedTokenRejectedOverNATS(t *testing.T) {
	h := newHarness(t)
	tokens := h.signIn()

	// Sanity: the live token is accepted over NATS.
	_, err := h.authenticateNATS(tokens.AccessToken)
	require.NoError(t, err, "live token must authenticate over NATS")

	// Sign out; the same token must now be rejected over NATS as well.
	_, status := h.signOut(tokens.AccessToken)
	require.Equal(t, http.StatusOK, status)

	_, err = h.authenticateNATS(tokens.AccessToken)
	require.Error(t, err, "revoked token must be rejected over NATS")
	require.Contains(t, err.Error(), "permission denied")
}

// TestRevokedTokenAfterRefreshRejectedOverNATS is the rotation counterpart:
// after a successful refresh, the previous access token is rejected on both
// surfaces, while the new token is accepted on both.
func TestRevokedTokenAfterRefreshRejectedOverNATS(t *testing.T) {
	h := newHarness(t)
	tokens := h.signIn()

	res, status := h.refresh(tokens)
	require.Equal(t, http.StatusOK, status, "refresh status: %+v", res)
	var out tokenPair
	require.NoError(t, json.Unmarshal(res.Data, &out))

	_, err := h.authenticateNATS(out.AccessToken)
	require.NoError(t, err, "new token must authenticate over NATS")

	_, err = h.authenticateNATS(tokens.AccessToken)
	require.Error(t, err, "rotated-out token must be rejected over NATS")
	require.Contains(t, err.Error(), "permission denied")

	_, status = h.do(http.MethodGet, "/profile/mine", nil, tokens.AccessToken)
	require.Equal(t, http.StatusUnauthorized, status)
}

var errSimulatedWriteFailure = &simulatedError{}

type simulatedError struct{}

func (*simulatedError) Error() string { return "simulated keystore write failure" }

func setRotateInsertHook(fn func() error) {
	auth.SetRotateInsertHookForTest(fn)
}

// TestRefreshRejectsMismatchedTokenPair proves the access and refresh token
// must identify the same keystore record.
func TestRefreshRejectsMismatchedTokenPair(t *testing.T) {
	h := newHarness(t)

	first := h.signIn()
	second := h.signIn()

	// Access from session 1, refresh from session 2.
	res, status := h.do(http.MethodPost, "/token/refresh", map[string]string{
		"refreshToken": second.RefreshToken,
	}, first.AccessToken)
	require.Equal(t, http.StatusUnauthorized, status, "mismatched pair must be rejected: %+v", res)
	require.Equal(t, 2, h.activeKeystoreCount(), "neither session may be touched")
}

// TestRefreshRequiresBearerToken covers the transport-level contract.
func TestRefreshRequiresBearerToken(t *testing.T) {
	h := newHarness(t)
	tokens := h.signIn()

	res, status := h.do(http.MethodPost, "/token/refresh", map[string]string{
		"refreshToken": tokens.RefreshToken,
	}, "")
	require.Equal(t, http.StatusUnauthorized, status, "missing Authorization: %+v", res)

	res, status = h.do(http.MethodPost, "/token/refresh", map[string]string{
		"refreshToken": tokens.RefreshToken,
	}, strings.Repeat("x", 8))
	require.Equal(t, http.StatusUnauthorized, status, "malformed Authorization: %+v", res)
	require.Equal(t, 1, h.activeKeystoreCount())
}

// TestActiveKeystoreUniquenessEnforcedAtDatabaseLevel proves the schema itself
// refuses two simultaneously active records carrying the same token key, which
// is the last line of defence behind the transactional rotation logic.
func TestActiveKeystoreUniquenessEnforcedAtDatabaseLevel(t *testing.T) {
	h := newHarness(t)
	tokens := h.signIn()
	require.Equal(t, 1, h.activeKeystoreCount())

	// Reuse the live primary key for a second active row; the partial unique
	// index must reject it.
	var pKey, sKey string
	err := h.pool.QueryRow(t.Context(),
		`SELECT p_key, s_key FROM keystore WHERE user_id = $1 AND status = TRUE`, h.UserID).
		Scan(&pKey, &sKey)
	require.NoError(t, err)

	_, err = h.pool.Exec(t.Context(),
		`INSERT INTO keystore (user_id, p_key, s_key) VALUES ($1, $2, $3)`,
		h.UserID, pKey, "brand-new-secondary-key")
	require.Error(t, err, "duplicate active primary key must be rejected by the database")

	require.Equal(t, 1, h.activeKeystoreCount(), "a rejected insert must not add a row")
	require.Equal(t, 1, h.totalKeystoreCount())
	_ = tokens
}
