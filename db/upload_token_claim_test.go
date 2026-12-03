package db

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestClaimUploadTokenAtomicUnderConcurrency proves the conditional UPDATE is
// an atomic occupation: N simultaneous claims of one token yield exactly one
// owner and N-1 ErrUploadTokenBusy rejections.
func TestClaimUploadTokenAtomicUnderConcurrency(t *testing.T) {
	d := setupFileDB(t)
	accountID := insertTestAccount(t, d, "claim-racer")
	token := "claim-race-token-" + uuid.NewString()
	if err := d.CreateUploadToken(accountID, token, "avatar", 10*time.Minute); err != nil {
		t.Fatalf("CreateUploadToken: %v", err)
	}

	const n = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var owners []*UploadTokenClaim
	busy := 0
	otherErr := 0

	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			claim, err := d.ClaimUploadToken(token, time.Minute)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && claim != nil:
				owners = append(owners, claim)
			case errors.Is(err, ErrUploadTokenBusy):
				busy++
			case errors.Is(err, ErrUploadTokenInvalid):
				otherErr++
				t.Errorf("concurrent claim reported invalid for a fresh token")
			default:
				otherErr++
				t.Errorf("unexpected claim error: %v", err)
			}
		}()
	}

	close(start)
	wg.Wait()

	if len(owners) != 1 {
		t.Fatalf("expected exactly 1 claim owner, got %d (busy=%d other=%d)", len(owners), busy, otherErr)
	}
	if busy != n-1 {
		t.Fatalf("expected %d busy rejections, got %d (other=%d)", n-1, busy, otherErr)
	}

	// The winning claim is persisted as processing with a nonce.
	info, err := d.ReadUploadToken(token)
	if err != nil {
		t.Fatalf("ReadUploadToken: %v", err)
	}
	if info.Status != UploadTokenStatusProcessing {
		t.Fatalf("token status = %q, want %q", info.Status, UploadTokenStatusProcessing)
	}
	if owners[0].Nonce == "" {
		t.Fatal("claim nonce must not be empty")
	}
}

// TestClaimReleaseAllowsRetry verifies a failed processing attempt releases
// the token back to active so the original link can be submitted again.
func TestClaimReleaseAllowsRetry(t *testing.T) {
	d := setupFileDB(t)
	accountID := insertTestAccount(t, d, "release-user")
	token := "release-token-" + uuid.NewString()
	if err := d.CreateUploadToken(accountID, token, "avatar", 10*time.Minute); err != nil {
		t.Fatalf("CreateUploadToken: %v", err)
	}

	claim, err := d.ClaimUploadToken(token, time.Minute)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}

	// A second claim while the first is live must be busy.
	if _, err := d.ClaimUploadToken(token, time.Minute); !errors.Is(err, ErrUploadTokenBusy) {
		t.Fatalf("expected ErrUploadTokenBusy, got %v", err)
	}

	// Simulate a processing failure: release.
	if err := d.ReleaseUploadToken(claim); err != nil {
		t.Fatalf("ReleaseUploadToken: %v", err)
	}

	info, err := d.ReadUploadToken(token)
	if err != nil {
		t.Fatalf("ReadUploadToken after release: %v", err)
	}
	if info.Status != UploadTokenStatusActive {
		t.Fatalf("status after release = %q, want active", info.Status)
	}

	// The original token is claimable again with the same value.
	claim2, err := d.ClaimUploadToken(token, time.Minute)
	if err != nil {
		t.Fatalf("re-claim after release failed: %v", err)
	}
	if claim2.AccountID != accountID || claim2.TokenType != "avatar" {
		t.Fatalf("re-claim returned wrong account/type: %+v", claim2)
	}

	// Completing the upload flips the avatar and deletes the token atomically.
	avatarURL := "/avatars/" + uuid.NewString() + ".png"
	if err := d.CompleteAvatarUpload(claim2, accountID, avatarURL); err != nil {
		t.Fatalf("CompleteAvatarUpload: %v", err)
	}

	if _, err := d.ReadUploadToken(token); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("token should be deleted after completion, got err=%v", err)
	}
	errAcc, acc := d.ReadAccById(accountID)
	if errAcc != nil {
		t.Fatalf("ReadAccById: %v", errAcc)
	}
	if acc.AvatarURL != avatarURL {
		t.Fatalf("avatar URL = %q, want %q", acc.AvatarURL, avatarURL)
	}

	// The consumed token can never be claimed again.
	if _, err := d.ClaimUploadToken(token, time.Minute); !errors.Is(err, ErrUploadTokenInvalid) {
		t.Fatalf("post-completion claim should be invalid, got %v", err)
	}
}

// TestClaimStaleProcessingCanBeTakenOver verifies a claim older than the stale
// threshold (e.g. a crashed process) can be reclaimed, while a fresh claim
// cannot.
func TestClaimStaleProcessingCanBeTakenOver(t *testing.T) {
	d := setupFileDB(t)
	accountID := insertTestAccount(t, d, "stale-user")
	token := "stale-token-" + uuid.NewString()
	if err := d.CreateUploadToken(accountID, token, "avatar", 10*time.Minute); err != nil {
		t.Fatalf("CreateUploadToken: %v", err)
	}

	oldClaim, err := d.ClaimUploadToken(token, time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	// Age the claim well beyond the takeover threshold.
	oldTimestamp := time.Now().Add(-time.Hour).Format(time.RFC3339)
	if _, err := d.db.Exec(`UPDATE upload_tokens SET claimed_at = ? WHERE token = ?`, oldTimestamp, token); err != nil {
		t.Fatalf("age claim: %v", err)
	}

	// A stale claim is reclaimable with the same threshold.
	newClaim, err := d.ClaimUploadToken(token, 5*time.Minute)
	if err != nil {
		t.Fatalf("reclaim stale claim: %v", err)
	}
	if newClaim.Nonce == oldClaim.Nonce {
		t.Fatal("takeover must issue a new claim nonce")
	}

	// The old owner's release must not clear the new owner's claim.
	if err := d.ReleaseUploadToken(oldClaim); err != nil {
		t.Fatalf("stale owner release: %v", err)
	}
	info, err := d.ReadUploadToken(token)
	if err != nil {
		t.Fatalf("ReadUploadToken: %v", err)
	}
	if info.Status != UploadTokenStatusProcessing {
		t.Fatalf("new claim must remain processing, got status %q", info.Status)
	}

	// Releasing the current claim restores active.
	if err := d.ReleaseUploadToken(newClaim); err != nil {
		t.Fatalf("new owner release: %v", err)
	}
	info, _ = d.ReadUploadToken(token)
	if info.Status != UploadTokenStatusActive {
		t.Fatalf("status = %q, want active", info.Status)
	}
}

// TestClaimExpiredTokenRejected ensures expiry is enforced by the claim.
func TestClaimExpiredTokenRejected(t *testing.T) {
	d := setupFileDB(t)
	accountID := insertTestAccount(t, d, "expired-user")
	token := "expired-claim-token-" + uuid.NewString()
	if err := d.CreateUploadToken(accountID, token, "avatar", -time.Hour); err != nil {
		t.Fatalf("CreateUploadToken: %v", err)
	}
	if _, err := d.ClaimUploadToken(token, time.Minute); !errors.Is(err, ErrUploadTokenInvalid) {
		t.Fatalf("expected ErrUploadTokenInvalid for expired token, got %v", err)
	}
}
