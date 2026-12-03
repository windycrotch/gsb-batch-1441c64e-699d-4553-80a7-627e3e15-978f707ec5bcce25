-- +goose Up
-- +goose StatementBegin
-- A key is claimed (pending) before the guarded write runs and finished in the
-- same transaction once the response is known. Finished rows keep the stored
-- response; a pending row has NULL response columns. A pending row that outlives
-- its request (a crash before rollback) is reclaimed by the TTL purge.
ALTER TABLE idempotency_keys
    ALTER COLUMN response_status DROP NOT NULL,
    ALTER COLUMN response_body DROP NOT NULL;

ALTER TABLE idempotency_keys
    ADD COLUMN pending BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE idempotency_keys
    ADD CONSTRAINT idempotency_keys_response_chk
    -- A finished row always carries a status; a pending row has no response yet.
    CHECK (pending OR response_status IS NOT NULL);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE idempotency_keys DROP CONSTRAINT idempotency_keys_response_chk;
ALTER TABLE idempotency_keys DROP COLUMN pending;
ALTER TABLE idempotency_keys
    ALTER COLUMN response_status SET NOT NULL,
    ALTER COLUMN response_body SET NOT NULL;
-- +goose StatementEnd
