package widget

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/y0f/gophling/v2/internal/auth"
	db "github.com/y0f/gophling/v2/internal/gen/db"
	"github.com/y0f/gophling/v2/internal/idempotency"
)

func TestReplayChecksPermissionBeforeAccessingStore(t *testing.T) {
	h := NewHandler(NewService(&fakeRepo{}))
	// No idempotency store: denied requests must not reach it.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/widgets", nil)
	h.createIdempotent(w, r, auth.Principal{Subject: "alice"}, Input{Name: "x"}, []byte(`{"name":"x"}`), "existing-key")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	if w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatal("denied request was replayed")
	}
}

func TestUpdateReplayChecksPermissionBeforeAccessingStore(t *testing.T) {
	h := NewHandler(NewService(&fakeRepo{}))
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPut, "/v1/widgets/"+uuid.NewString(), nil)
	h.updateIdempotent(w, r, uuid.New(), auth.Principal{Subject: "alice"}, Input{Name: "x"}, []byte(`{"name":"x"}`), "existing-key")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	if w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatal("denied request was replayed")
	}
}

func TestDeleteReplayChecksPermissionBeforeAccessingStore(t *testing.T) {
	h := NewHandler(NewService(&fakeRepo{}))
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/v1/widgets/"+uuid.NewString(), nil)
	h.deleteIdempotent(w, r, uuid.New(), auth.Principal{Subject: "alice"}, "existing-key")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	if w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatal("denied request was replayed")
	}
}

func (f *fakeRepo) CreateIdempotent(_ context.Context, in Input, _ idempotency.Claim) (db.Widget, error) {
	f.createCalled = true
	return db.Widget{ID: uuid.New(), Name: in.Name, Status: in.Status}, nil
}

func TestServiceCreateIdempotentRequiresPermission(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	_, err := svc.CreateIdempotent(context.Background(), auth.Principal{}, Input{Name: "x"}, idempotency.Claim{Key: "k"})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v, want ErrForbidden", err)
	}
	if repo.createCalled {
		t.Error("repository CreateIdempotent should not run when forbidden")
	}
}

func TestServiceIdempotentWritesRequirePermission(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	id := uuid.New()
	claim := idempotency.Claim{Key: "k"}
	if _, err := svc.UpdateIdempotent(context.Background(), auth.Principal{}, id, Input{Name: "x"}, claim); !errors.Is(err, ErrForbidden) {
		t.Fatalf("update got %v, want ErrForbidden", err)
	}
	if err := svc.DeleteIdempotent(context.Background(), auth.Principal{}, id, claim); !errors.Is(err, ErrForbidden) {
		t.Fatalf("delete got %v, want ErrForbidden", err)
	}
	if repo.updateCalled || repo.deleteCalled {
		t.Error("idempotent repository writes should not run when forbidden")
	}
}
