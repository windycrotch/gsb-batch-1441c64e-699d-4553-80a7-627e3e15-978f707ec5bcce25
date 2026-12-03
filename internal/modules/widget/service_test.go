package widget

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/y0f/gophling/v2/internal/auth"
	db "github.com/y0f/gophling/v2/internal/gen/db"
	"github.com/y0f/gophling/v2/internal/idempotency"
)

type fakeRepo struct {
	createCalled bool
	updateCalled bool
	deleteCalled bool
}

func (f *fakeRepo) Create(_ context.Context, in Input) (db.Widget, error) {
	f.createCalled = true
	return db.Widget{ID: uuid.New(), Name: in.Name, Status: in.Status}, nil
}

func (f *fakeRepo) Get(_ context.Context, id uuid.UUID) (db.Widget, error) {
	return db.Widget{ID: id}, nil
}

func (f *fakeRepo) List(_ context.Context, _, _ int32) ([]db.Widget, int64, error) {
	return []db.Widget{{}}, 1, nil
}

func (f *fakeRepo) Update(_ context.Context, id uuid.UUID, in Input) (db.Widget, error) {
	f.updateCalled = true
	return db.Widget{ID: id, Name: in.Name}, nil
}

func (f *fakeRepo) UpdateIdempotent(_ context.Context, id uuid.UUID, in Input, _ idempotency.Claim) (db.Widget, error) {
	f.updateCalled = true
	return db.Widget{ID: id, Name: in.Name}, nil
}

func (f *fakeRepo) Delete(_ context.Context, _ uuid.UUID) error {
	f.deleteCalled = true
	return nil
}

func (f *fakeRepo) DeleteIdempotent(_ context.Context, _ uuid.UUID, _ idempotency.Claim) error {
	f.deleteCalled = true
	return nil
}

func TestCreateRequiresWritePermission(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	_, err := svc.Create(context.Background(), auth.Principal{Roles: []string{"viewer"}}, Input{Name: "x"})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v, want ErrForbidden", err)
	}
	if repo.createCalled {
		t.Error("repository Create should not run when forbidden")
	}
}

func TestCreateAllowedForAdmin(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	got, err := svc.Create(context.Background(), auth.Principal{Roles: []string{"admin"}}, Input{Name: "x", Status: "active"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got.Name != "x" {
		t.Errorf("name = %q, want x", got.Name)
	}
	if !repo.createCalled {
		t.Error("repository Create should run for admin")
	}
}

func TestUpdateRequiresPermission(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	if _, err := svc.Update(context.Background(), auth.Principal{}, uuid.New(), Input{Name: "x"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v, want ErrForbidden", err)
	}
	if repo.updateCalled {
		t.Error("repository Update should not run when forbidden")
	}
}

func TestDeleteRequiresPermission(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	if err := svc.Delete(context.Background(), auth.Principal{}, uuid.New()); !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v, want ErrForbidden", err)
	}
	if repo.deleteCalled {
		t.Error("repository Delete should not run when forbidden")
	}
}

func TestServiceRejectsInvalidNames(t *testing.T) {
	svc := NewService(&fakeRepo{})
	actor := auth.Principal{Scopes: []string{PermissionWrite}}
	for _, name := range []string{"", "   ", strings.Repeat("a", 201)} {
		if _, err := svc.Create(context.Background(), actor, Input{Name: name}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("name length %d: %v", len(name), err)
		}
	}
}
