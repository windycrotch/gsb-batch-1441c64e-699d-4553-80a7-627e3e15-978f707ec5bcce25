// Package idempotency stores and replays responses to write requests keyed by
// a client-supplied Idempotency-Key, so retries do not duplicate side effects.
// A key is claimed in its own transaction before the guarded write runs and
// finished with the response in the write's transaction, which makes concurrent
// retries safe as well as sequential ones. This package owns lookup, hashing,
// the time-to-live, and the HTTP side a resource's writes share (claim.go):
// claiming a key, waiting on an in-flight claim, replaying, and finishing.
package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/y0f/gophling/v2/internal/gen/db"
)

// ErrConflict is returned when a key is reused with a different request body,
// which the caller should surface as HTTP 409.
var ErrConflict = errors.New("idempotency key reused with a different request")

// ErrPending means the key is held by a request that has not stored its
// response yet. A same-request retry waits for it; a different request is a
// conflict.
var ErrPending = errors.New("idempotency key claimed by an in-flight request")

// Record is a previously stored response.
type Record struct {
	Status int
	Body   []byte
}

type Store struct {
	pool *pgxpool.Pool
	ttl  time.Duration
}

func NewStore(pool *pgxpool.Pool, ttl time.Duration) *Store {
	return &Store{pool: pool, ttl: ttl}
}

// Hash derives the request fingerprint compared across retries of a key. Each
// part is length-prefixed so that part boundaries cannot alias.
func Hash(parts ...[]byte) string {
	h := sha256.New()
	var length [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(length[:], uint64(len(p)))
		h.Write(length[:])
		h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Lookup returns the stored response for key. If the key exists but was stored
// for a different request fingerprint, it returns ErrConflict. If the key is
// claimed by a request still in flight, it returns ErrPending.
func (s *Store) Lookup(ctx context.Context, key, requestHash string) (*Record, error) {
	row, err := db.New(s.pool).GetIdempotencyKey(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup idempotency key: %w", err)
	}
	if row.RequestHash != requestHash {
		return nil, ErrConflict
	}
	if row.Pending {
		return nil, ErrPending
	}
	if row.ResponseStatus == nil {
		return nil, fmt.Errorf("finished idempotency key %q has no stored response", key)
	}
	return &Record{Status: int(*row.ResponseStatus), Body: row.ResponseBody}, nil
}

// PurgeExpired deletes keys whose TTL has passed and returns how many were
// removed. Run it periodically so the table does not grow without bound. It
// also reclaims a pending row whose request never finished, so its key becomes
// available again once the TTL passes.
func (s *Store) PurgeExpired(ctx context.Context) (int64, error) {
	n, err := db.New(s.pool).PurgeExpiredIdempotencyKeys(ctx)
	if err != nil {
		return 0, fmt.Errorf("purge expired idempotency keys: %w", err)
	}
	return n, nil
}
