package widget

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/y0f/gophling/v2/internal/auth"
	db "github.com/y0f/gophling/v2/internal/gen/db"
	"github.com/y0f/gophling/v2/internal/idempotency"
	"github.com/y0f/gophling/v2/internal/platform/database"
	"github.com/y0f/gophling/v2/internal/platform/httpjson"
)

// EnableIdempotency makes the write operations honour the Idempotency-Key
// header.
func (h *Handler) EnableIdempotency(store *idempotency.Store) {
	h.idempotency = store
}

// createIdempotent serves a create that carries an Idempotency-Key: replay the
// stored response if there is one, otherwise claim the key, create, and store
// the response in the same transaction.
func (h *Handler) createIdempotent(w http.ResponseWriter, r *http.Request, actor auth.Principal, in Input, body []byte, key string) {
	// A retry must satisfy today's policy, even when its response is cached.
	if err := h.service.authorizeWrite(actor); err != nil {
		h.writeError(w, r, err)
		return
	}
	claim, ok := h.idempotency.NewClaim(w, r, actor.Subject, key, body)
	if !ok || h.idempotency.Replay(w, r, claim, "/v1/widgets/") {
		return
	}
	created, err := h.service.CreateIdempotent(r.Context(), actor, in, claim)
	if errors.Is(err, idempotency.ErrReserved) && h.idempotency.Replay(w, r, claim, "/v1/widgets/") {
		return // A concurrent request claimed the key first.
	}
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeCreated(w, created)
}

// updateIdempotent serves a replace that carries an Idempotency-Key.
func (h *Handler) updateIdempotent(w http.ResponseWriter, r *http.Request, id uuid.UUID, actor auth.Principal, in Input, body []byte, key string) {
	if err := h.service.authorizeWrite(actor); err != nil {
		h.writeError(w, r, err)
		return
	}
	claim, ok := h.idempotency.NewClaim(w, r, actor.Subject, key, body)
	if !ok || h.idempotency.Replay(w, r, claim, "/v1/widgets/") {
		return
	}
	updated, err := h.service.UpdateIdempotent(r.Context(), actor, id, in, claim)
	if errors.Is(err, idempotency.ErrReserved) && h.idempotency.Replay(w, r, claim, "/v1/widgets/") {
		return // A concurrent request claimed the key first.
	}
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpjson.Write(w, http.StatusOK, toAPIWidget(updated))
}

// deleteIdempotent serves a delete that carries an Idempotency-Key. Replaying a
// completed delete returns its stored 204 even though the widget is gone.
func (h *Handler) deleteIdempotent(w http.ResponseWriter, r *http.Request, id uuid.UUID, actor auth.Principal, key string) {
	if err := h.service.authorizeWrite(actor); err != nil {
		h.writeError(w, r, err)
		return
	}
	claim, ok := h.idempotency.NewClaim(w, r, actor.Subject, key, nil)
	if !ok || h.idempotency.Replay(w, r, claim, "/v1/widgets/") {
		return
	}
	err := h.service.DeleteIdempotent(r.Context(), actor, id, claim)
	if errors.Is(err, idempotency.ErrReserved) && h.idempotency.Replay(w, r, claim, "/v1/widgets/") {
		return // A concurrent request claimed the key first.
	}
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) CreateIdempotent(ctx context.Context, actor auth.Principal, in Input, claim idempotency.Claim) (db.Widget, error) {
	if err := s.authorizeWrite(actor); err != nil {
		return db.Widget{}, err
	}
	if err := in.Validate(); err != nil {
		return db.Widget{}, err
	}
	return s.repo.CreateIdempotent(ctx, in, claim)
}

func (s *Service) UpdateIdempotent(ctx context.Context, actor auth.Principal, id uuid.UUID, in Input, claim idempotency.Claim) (db.Widget, error) {
	if err := s.authorizeWrite(actor); err != nil {
		return db.Widget{}, err
	}
	if err := in.Validate(); err != nil {
		return db.Widget{}, err
	}
	return s.repo.UpdateIdempotent(ctx, id, in, claim)
}

func (s *Service) DeleteIdempotent(ctx context.Context, actor auth.Principal, id uuid.UUID, claim idempotency.Claim) error {
	if err := s.authorizeWrite(actor); err != nil {
		return err
	}
	return s.repo.DeleteIdempotent(ctx, id, claim)
}

// CreateIdempotent claims the key, then persists the widget and its idempotency
// record in one transaction. If a concurrent request already holds the key the
// whole transaction rolls back and idempotency.ErrReserved is returned, so the
// caller replays the stored response instead of creating a duplicate. A failure
// before commit rolls the claim back too, so the key is not permanently taken.
func (r *pgRepository) CreateIdempotent(ctx context.Context, in Input, claim idempotency.Claim) (db.Widget, error) {
	var created db.Widget
	err := database.WithinTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := idempotency.ClaimKey(ctx, tx, claim); err != nil {
			return err
		}
		var txErr error
		if created, txErr = r.insert(ctx, tx, in); txErr != nil {
			return txErr
		}
		return idempotency.Finish(ctx, tx, claim, http.StatusCreated, toAPIWidget(created))
	})
	switch {
	case errors.Is(err, idempotency.ErrReserved):
		return db.Widget{}, idempotency.ErrReserved
	case err != nil:
		return db.Widget{}, fmt.Errorf("create widget: %w", err)
	}
	return created, nil
}

// UpdateIdempotent claims the key, then replaces the widget, records its event,
// and stores the response in one transaction. A concurrent claim rolls the
// whole transaction back so neither the row nor the outbox is touched twice.
func (r *pgRepository) UpdateIdempotent(ctx context.Context, id uuid.UUID, in Input, claim idempotency.Claim) (db.Widget, error) {
	var updated db.Widget
	err := database.WithinTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := idempotency.ClaimKey(ctx, tx, claim); err != nil {
			return err
		}
		if err := r.update(ctx, tx, id, in, &updated); err != nil {
			return err
		}
		return idempotency.Finish(ctx, tx, claim, http.StatusOK, toAPIWidget(updated))
	})
	switch {
	case errors.Is(err, idempotency.ErrReserved):
		return db.Widget{}, idempotency.ErrReserved
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, ErrNotFound):
		return db.Widget{}, ErrNotFound
	case err != nil:
		return db.Widget{}, fmt.Errorf("update widget: %w", err)
	}
	return updated, nil
}

// DeleteIdempotent claims the key, then removes the widget, records its event,
// and stores the 204 in one transaction. A missing widget rolls everything
// back, including the claim, so a retry with the same key fails again the same
// way instead of replaying a deletion that never happened.
func (r *pgRepository) DeleteIdempotent(ctx context.Context, id uuid.UUID, claim idempotency.Claim) error {
	err := database.WithinTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := idempotency.ClaimKey(ctx, tx, claim); err != nil {
			return err
		}
		if err := r.delete(ctx, tx, id); err != nil {
			return err
		}
		return idempotency.Finish(ctx, tx, claim, http.StatusNoContent, nil)
	})
	switch {
	case errors.Is(err, idempotency.ErrReserved):
		return idempotency.ErrReserved
	case errors.Is(err, ErrNotFound):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("delete widget: %w", err)
	}
	return nil
}
