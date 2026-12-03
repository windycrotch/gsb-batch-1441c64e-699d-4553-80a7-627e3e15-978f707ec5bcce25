package idempotency

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	db "github.com/y0f/gophling/v2/internal/gen/db"
	"github.com/y0f/gophling/v2/internal/platform/problem"
)

// Claim ties a write to a client-supplied Idempotency-Key. The key is claimed
// before the write runs and finished with its response inside the write's
// transaction, so a concurrent retry that loses the race waits for the winner
// and replays its response rather than performing the write twice.
type Claim struct {
	Key  string
	Hash string
	TTL  time.Duration
}

// ErrReserved means another request already holds the key (or has finished it);
// the caller should replay the stored response, waiting if it is still in
// flight.
var ErrReserved = errors.New("idempotency key already reserved")

// replayWait bounds how long a same-request retry waits for an in-flight claim
// to finish before giving up with a conflict.
const replayWait = 30 * time.Second

// replayPoll is the lookup interval while a claim is in flight.
const replayPoll = 25 * time.Millisecond

// maxKeyLen bounds the header, which is stored as the row key.
const maxKeyLen = 255

// subjectEscaper removes ':' from the subject, so the first ':' in a row key
// always ends the subject: subject "a" with key "b:c" and subject "a:b" with
// key "c" do not share the row key "a:b:c". Subjects without ':' or '%' keep
// the row key they had before the escaping was added.
var subjectEscaper = strings.NewReplacer("%", "%25", ":", "%3A")

// RowKey is the stored key for a caller's Idempotency-Key. The stored key is a
// global primary key, so it is scoped to the caller: two principals picking
// the same Idempotency-Key value must not be served each other's response.
func RowKey(subject, key string) string {
	return subjectEscaper.Replace(subject) + ":" + key
}

// NewClaim validates key and subject and builds the claim. On failure it has
// written a 400 and returns false. Every token without a "sub" claim would
// share one namespace, so such a token is refused rather than mixed up.
func (s *Store) NewClaim(w http.ResponseWriter, r *http.Request, subject, key string, body []byte) (Claim, bool) {
	if len(key) > maxKeyLen {
		problem.Status(w, r, http.StatusBadRequest, "Idempotency-Key exceeds 255 characters")
		return Claim{}, false
	}
	if subject == "" {
		problem.Status(w, r, http.StatusBadRequest, "Idempotency-Key requires a token with a subject (sub) claim")
		return Claim{}, false
	}
	return Claim{
		Key:  RowKey(subject, key),
		Hash: Hash([]byte(subject), []byte(r.URL.Path), body),
		TTL:  s.ttl,
	}, true
}

// Replay writes the stored response for the claim when one exists. Location is
// locationPrefix plus the stored body's JSON "id" field, and is omitted when
// the body has none. It returns true when it has written a response (a replay,
// a 409, or a 500 on lookup failure). When the key is held by an in-flight
// request with the same fingerprint, it waits for that request to finish and
// then replays its response.
func (s *Store) Replay(w http.ResponseWriter, r *http.Request, claim Claim, locationPrefix string) bool {
	record, err := s.lookupForReplay(r.Context(), claim)
	switch {
	case errors.Is(err, ErrConflict):
		problem.Status(w, r, http.StatusConflict, "idempotency key already used for a different request")
		return true
	case errors.Is(err, ErrPending):
		// The in-flight request outlasted the wait rather than finishing or
		// releasing the key. Surface a conflict so the client retries later
		// instead of performing the write twice.
		problem.Status(w, r, http.StatusConflict, "a request with this Idempotency-Key is still being processed")
		return true
	case err != nil:
		slog.ErrorContext(r.Context(), "idempotency lookup", slog.Any("error", err))
		problem.Status(w, r, http.StatusInternalServerError, "internal server error")
		return true
	case record != nil:
		writeRecord(w, record, locationPrefix)
		return true
	default:
		return false
	}
}

// lookupForReplay resolves a claim to a finished record, waiting while the key
// is claimed by a same-request in-flight operation.
func (s *Store) lookupForReplay(ctx context.Context, claim Claim) (*Record, error) {
	deadline := time.Now().Add(replayWait)
	for {
		record, err := s.Lookup(ctx, claim.Key, claim.Hash)
		switch {
		case err == nil:
			return record, nil
		case !errors.Is(err, ErrPending):
			return nil, err
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, ErrPending
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(replayPoll):
		}
	}
}

func writeRecord(w http.ResponseWriter, record *Record, locationPrefix string) {
	if len(record.Body) > 0 {
		var probe struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(record.Body, &probe) == nil && probe.ID != "" {
			w.Header().Set("Location", locationPrefix+probe.ID)
		}
		w.Header().Set("Content-Type", "application/json")
	}
	w.Header().Set("Idempotency-Replayed", "true")
	w.WriteHeader(record.Status)
	if len(record.Body) > 0 {
		// A previously stored JSON response, served back as application/json.
		_, _ = w.Write(record.Body) //#nosec G705
	}
}

// ClaimKey reserves the key inside tx before the guarded write runs. A live
// finished or pending row blocks the insert, so only one request per key can
// proceed; an expired row is reclaimed. The claim rolls back with tx if the
// guarded write fails, so a failed request never permanently occupies the key.
func ClaimKey(ctx context.Context, tx pgx.Tx, claim Claim) error {
	rows, err := db.New(tx).ClaimIdempotencyKey(ctx, claim.Key, claim.Hash, time.Now().Add(claim.TTL))
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrReserved
	}
	return nil
}

// Finish stores the response of the request holding claim inside tx. A nil
// response body represents a bodyless response (HTTP 204). It only ever
// updates this transaction's pending row, so a finished replay row cannot be
// overwritten.
func Finish(ctx context.Context, tx pgx.Tx, claim Claim, status int, response any) error {
	var body []byte
	if response != nil {
		marshalled, err := json.Marshal(response)
		if err != nil {
			return err
		}
		body = marshalled
	}
	responseStatus := int32(status) //#nosec G115 -- an HTTP status fits in int32
	rows, err := db.New(tx).FinishIdempotencyKey(ctx, claim.Key, &responseStatus, body)
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrReserved
	}
	return nil
}
