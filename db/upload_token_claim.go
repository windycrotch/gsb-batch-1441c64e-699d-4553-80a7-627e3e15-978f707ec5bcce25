package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Upload token occupation states.
const (
	// UploadTokenStatusActive means the token exists, is not expired and no
	// submission currently owns it.
	UploadTokenStatusActive = "active"
	// UploadTokenStatusProcessing means a submission has atomically claimed
	// the token and is writing the file / updating the account.
	UploadTokenStatusProcessing = "processing"
)

// DefaultUploadClaimStaleAfter is how long a processing claim may be held
// before another submission is allowed to take it over. Normal request paths
// release their claim on every failure, so this only recovers claims left by
// a crashed or killed process. It is deliberately longer than any legitimate
// upload (the request body is capped at 2MB).
const DefaultUploadClaimStaleAfter = 5 * time.Minute

var (
	// ErrUploadTokenInvalid reports a token that is unknown or expired.
	ErrUploadTokenInvalid = errors.New("upload token is invalid or expired")
	// ErrUploadTokenBusy reports a token that another in-flight submission
	// currently owns.
	ErrUploadTokenBusy = errors.New("upload token is already being processed")
)

// UploadTokenClaim is the exclusive occupation of an upload token. The Nonce
// ties a release/completion to the exact claim that won the atomic update, so
// a stale claim that was taken over cannot release the new owner's claim.
type UploadTokenClaim struct {
	Token     string
	AccountID uuid.UUID
	TokenType string
	Nonce     string
	ClaimedAt time.Time
}

// UploadTokenInfo is the current persisted state of an upload token.
type UploadTokenInfo struct {
	AccountID uuid.UUID
	TokenType string
	Status    string
	ExpiresAt time.Time
}

// ReadUploadToken loads a token row and parses its expiry. sql.ErrNoRows is
// returned when the token does not exist.
func (db *DB) ReadUploadToken(token string) (*UploadTokenInfo, error) {
	var accountIDStr, tokenType, status, expiresAtStr string
	err := db.db.QueryRow(
		`SELECT account_id, token_type, status, expires_at FROM upload_tokens WHERE token = ?`,
		token,
	).Scan(&accountIDStr, &tokenType, &status, &expiresAtStr)
	if err != nil {
		return nil, err
	}

	expiresAt, err := time.Parse(time.RFC3339, expiresAtStr)
	if err != nil {
		return nil, fmt.Errorf("invalid expiry time: %w", err)
	}

	accountID, err := uuid.Parse(accountIDStr)
	if err != nil {
		return nil, err
	}

	if status == "" {
		status = UploadTokenStatusActive
	}

	return &UploadTokenInfo{
		AccountID: accountID,
		TokenType: tokenType,
		Status:    status,
		ExpiresAt: expiresAt,
	}, nil
}

// ClaimUploadToken atomically occupies a valid token for one submission.
//
// The occupation is a single conditional UPDATE: SQLite serializes writers, so
// among concurrent claims exactly one matches an active (or stale-processing)
// row and receives RowsAffected == 1. Losers get ErrUploadTokenBusy while a
// live claim exists and ErrUploadTokenInvalid for unknown/expired tokens.
//
// Timestamps are stored as RFC3339 strings in the process local offset (the
// same convention as CreateUploadToken/CleanupExpiredUploadTokens); values
// written by this process share the offset, so lexicographic comparison is
// chronological.
func (db *DB) ClaimUploadToken(token string, staleAfter time.Duration) (*UploadTokenClaim, error) {
	if staleAfter <= 0 {
		staleAfter = DefaultUploadClaimStaleAfter
	}

	now := time.Now()
	nowRFC := now.Format(time.RFC3339)
	staleCutoffRFC := now.Add(-staleAfter).Format(time.RFC3339)
	nonce := uuid.NewString()

	result, err := db.db.Exec(`
		UPDATE upload_tokens
		SET status = ?, claimed_at = ?, claim_nonce = ?
		WHERE token = ?
		  AND expires_at > ?
		  AND (
			status = ?
			OR (status = ? AND claimed_at IS NOT NULL AND claimed_at < ?)
		  )`,
		UploadTokenStatusProcessing, nowRFC, nonce,
		token, nowRFC,
		UploadTokenStatusActive,
		UploadTokenStatusProcessing, staleCutoffRFC,
	)
	if err != nil {
		return nil, fmt.Errorf("claim upload token: %w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("claim upload token rows affected: %w", err)
	}

	if affected != 1 {
		// Classify the rejection so the HTTP layer can render the right result.
		info, readErr := db.ReadUploadToken(token)
		if readErr != nil {
			return nil, ErrUploadTokenInvalid
		}
		if now.After(info.ExpiresAt) {
			return nil, ErrUploadTokenInvalid
		}
		if info.Status == UploadTokenStatusProcessing {
			return nil, ErrUploadTokenBusy
		}
		return nil, ErrUploadTokenInvalid
	}

	info, err := db.ReadUploadToken(token)
	if err != nil {
		return nil, fmt.Errorf("read claimed upload token: %w", err)
	}

	return &UploadTokenClaim{
		Token:     token,
		AccountID: info.AccountID,
		TokenType: info.TokenType,
		Nonce:     nonce,
		ClaimedAt: now,
	}, nil
}

// ReleaseUploadToken returns a claimed token to the active state so the user
// can resubmit with the original link after a processing failure. The nonce
// guard ensures a claim that was taken over as stale is not touched.
func (db *DB) ReleaseUploadToken(claim *UploadTokenClaim) error {
	if claim == nil {
		return nil
	}
	return db.wrapTransaction(func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE upload_tokens
			SET status = ?, claimed_at = NULL, claim_nonce = NULL
			WHERE token = ? AND claim_nonce = ? AND status = ?`,
			UploadTokenStatusActive, claim.Token, claim.Nonce, UploadTokenStatusProcessing,
		)
		return err
	})
}

// CompleteAvatarUpload commits the avatar switch and permanently voids the
// token in a single transaction: the account's avatar_url points at the new
// file and the one-time token row is deleted together. Either both become
// visible or neither does. The claim nonce must still own the token.
func (db *DB) CompleteAvatarUpload(claim *UploadTokenClaim, accountID uuid.UUID, avatarURL string) error {
	if claim == nil {
		return errors.New("cannot complete avatar upload without a token claim")
	}

	ctx, cancel := context.WithTimeout(context.Background(), transactionTimeout)
	defer cancel()

	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin avatar commit: %w", err)
	}
	// Rollback is a no-op after a successful commit.
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`UPDATE accounts SET avatar_url = ? WHERE id = ?`, avatarURL, accountID.String())
	if err != nil {
		return fmt.Errorf("update account avatar: %w", err)
	}
	if affected, _ := res.RowsAffected(); affected != 1 {
		return fmt.Errorf("account %s not found while completing avatar upload", accountID)
	}

	res, err = tx.Exec(`
		DELETE FROM upload_tokens
		WHERE token = ? AND claim_nonce = ? AND status = ?`,
		claim.Token, claim.Nonce, UploadTokenStatusProcessing,
	)
	if err != nil {
		return fmt.Errorf("consume upload token: %w", err)
	}
	if affected, _ := res.RowsAffected(); affected != 1 {
		return errors.New("upload token claim is no longer valid")
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit avatar update: %w", err)
	}
	return nil
}

// ReadAvatarURLs returns every non-empty avatar URL currently referenced by an
// account. It drives avatar-directory garbage collection so no file that is
// not referenced by an account remains on disk.
func (db *DB) ReadAvatarURLs() ([]string, error) {
	rows, err := db.db.Query(`SELECT avatar_url FROM accounts WHERE avatar_url IS NOT NULL AND avatar_url != ''`)
	if err != nil {
		return nil, fmt.Errorf("read avatar urls: %w", err)
	}
	defer rows.Close()

	var urls []string
	for rows.Next() {
		var avatarURL string
		if err := rows.Scan(&avatarURL); err != nil {
			return nil, fmt.Errorf("scan avatar url: %w", err)
		}
		urls = append(urls, avatarURL)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate avatar urls: %w", err)
	}
	return urls, nil
}

// OpenFile opens a file-backed SQLite database using the production DSN and
// runs the full schema/migration setup. It is intended for tests and offline
// tooling that need an isolated database; request handlers keep using the
// process-wide singleton from GetDB.
func OpenFile(path string) (*DB, error) {
	sqlDB, err := sql.Open("sqlite", buildDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	sqlDB.SetMaxOpenConns(maxOpenConns)
	sqlDB.SetMaxIdleConns(4)
	sqlDB.SetConnMaxLifetime(time.Hour)

	if _, err := sqlDB.Exec("PRAGMA journal_mode=WAL"); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("set WAL mode: %w", err)
	}

	database := &DB{db: sqlDB}
	if err := database.CreateDB(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("create base schema: %w", err)
	}
	if err := database.RunMigrations(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	return database, nil
}

// Close releases the underlying database connection pool.
func (db *DB) Close() error {
	if db == nil || db.db == nil {
		return nil
	}
	return db.db.Close()
}

// InsertAccount inserts a minimal local account row with placeholder key
// columns (ReadAccById scans them into non-nullable strings). It is intended
// for tests and offline tooling; the normal sign-up path uses
// CreateAccount/CreateAccByUsername with a real SSH keypair.
func (db *DB) InsertAccount(id uuid.UUID, username string) error {
	return db.wrapTransaction(func(tx *sql.Tx) error {
		_, err := tx.Exec(
			`INSERT INTO accounts
				(id, username, publickey, created_at, first_time_login, web_public_key, web_private_key)
			 VALUES (?, ?, ?, datetime('now'), 0, 'test-web-pub', 'test-web-priv')`,
			id.String(), username, "test-pk-"+id.String(),
		)
		if err != nil {
			return fmt.Errorf("insert account %s: %w", username, err)
		}
		return nil
	})
}
