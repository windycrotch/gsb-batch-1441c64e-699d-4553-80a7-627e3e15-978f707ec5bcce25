-- name: GetIdempotencyKey :one
SELECT * FROM idempotency_keys
WHERE key = $1 AND expires_at > now();

-- ClaimIdempotencyKey reserves key for an in-flight request. A live finished
-- row means the key is already taken (0 rows); a live pending row blocks until
-- the in-flight transaction ends, then fails here so the caller replays its
-- result. An expired row is reclaimed in place, pending again.
-- name: ClaimIdempotencyKey :execrows
INSERT INTO idempotency_keys (key, request_hash, response_status, response_body, expires_at, pending)
VALUES ($1, $2, NULL, NULL, $3, TRUE)
ON CONFLICT (key) DO UPDATE
SET request_hash  = EXCLUDED.request_hash,
    response_status = NULL,
    response_body   = NULL,
    expires_at      = EXCLUDED.expires_at,
    pending         = TRUE
WHERE idempotency_keys.expires_at <= now();

-- FinishIdempotencyKey stores the response of the request that holds key. It
-- only touches the pending row of this transaction, so a finished replay row can
-- never be overwritten.
-- name: FinishIdempotencyKey :execrows
UPDATE idempotency_keys
SET response_status = $2,
    response_body   = $3,
    pending         = FALSE
WHERE key = $1 AND pending = TRUE;

-- name: PurgeExpiredIdempotencyKeys :execrows
DELETE FROM idempotency_keys
WHERE expires_at <= now();
