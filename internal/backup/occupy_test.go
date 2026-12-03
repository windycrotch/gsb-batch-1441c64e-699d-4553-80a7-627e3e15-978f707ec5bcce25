package backup_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/kushal1o1/bunker/internal/backup"
)

func localStores(dir string) *backup.Stores {
	return &backup.Stores{Local: &backup.LocalStore{Dir: dir}}
}

func TestAcquireSecondRunForSameServerFails(t *testing.T) {
	stores := localStores("/tmp/store")
	l, err := backup.Acquire(stores, "web", "2026-10-17T09-00-00")
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	defer l.Release()

	if _, err := backup.Acquire(stores, "web", "2026-10-17T09-00-01"); err == nil {
		t.Fatal("second Acquire for the same server succeeded, want BusyError")
	} else if !backup.IsServerBusy(err) {
		t.Fatalf("second Acquire err = %v, want a BusyError", err)
	}

	// A different server into the same storage is still allowed.
	other, err := backup.Acquire(stores, "db", "2026-10-17T09-00-00")
	if err != nil {
		t.Fatalf("Acquire for another server: %v", err)
	}
	other.Release()

	if backup.InUse(stores, "web", "2026-10-17T09-00-00") != true {
		t.Error("InUse = false while the lease is held")
	}
	if backup.InUse(stores, "web", "2026-10-17T09-00-01") != false {
		t.Error("InUse = true for a snapshot nobody is writing")
	}

	l.Release()
	l.Release() // idempotent
	if backup.InUse(stores, "web", "2026-10-17T09-00-00") {
		t.Error("InUse = true after Release")
	}
	l2, err := backup.Acquire(stores, "web", "2026-10-17T09-00-01")
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	l2.Release()
}

func TestBusySnapshotNamesTheRunningSnapshot(t *testing.T) {
	stores := localStores("/tmp/store")
	l, err := backup.Acquire(stores, "web", "2026-10-17T09-00-00")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	if snap, busy := backup.BusySnapshot(stores, "web"); !busy || snap != "2026-10-17T09-00-00" {
		t.Fatalf("BusySnapshot = %q, %v; want the held snapshot", snap, busy)
	}
	if _, busy := backup.BusySnapshot(stores, "db"); busy {
		t.Error("BusySnapshot reports an unrelated server busy")
	}
}

// The lease is keyed by storage location, not by the Store value, so a run
// that writes both local and S3 conflicts with a run configured for either
// side alone at the same place.
func TestAcquireConflictsAcrossStoreCombinations(t *testing.T) {
	both := &backup.Stores{
		Local:  &backup.LocalStore{Dir: "/tmp/store"},
		Remote: &fakeStore{name: "s3", where: "s3://bucket/prefix"},
	}
	l, err := backup.Acquire(both, "web", "2026-10-17T09-00-00")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	if _, err := backup.Acquire(localStores("/tmp/store"), "web", "x"); !backup.IsServerBusy(err) {
		t.Fatalf("local-only Acquire = %v, want BusyError", err)
	}
	remoteOnly := &backup.Stores{Remote: &fakeStore{name: "s3", where: "s3://bucket/prefix"}}
	if _, err := backup.Acquire(remoteOnly, "web", "x"); !backup.IsServerBusy(err) {
		t.Fatalf("s3-only Acquire = %v, want BusyError", err)
	}
}

// fakeStore is only used to give Stores a Name/Where for lock-key tests; its
// data methods are never called.
type fakeStore struct {
	name, where string
}

func (f *fakeStore) Name() string  { return f.name }
func (f *fakeStore) Where() string { return f.where }
func (f *fakeStore) Create(_ context.Context, _, _, _ string) (backup.ArtifactWriter, error) {
	return nil, errors.New("unused")
}
func (f *fakeStore) PutManifest(_ context.Context, _ *backup.Manifest) error { return nil }
func (f *fakeStore) Manifest(_ context.Context, _, _ string) (*backup.Manifest, error) {
	return nil, errors.New("unused")
}
func (f *fakeStore) Open(_ context.Context, _, _, _ string) (io.ReadCloser, error) {
	return nil, errors.New("unused")
}
func (f *fakeStore) List(_ context.Context, _ string) ([]backup.SnapshotInfo, error) {
	return nil, nil
}
func (f *fakeStore) SnapshotIDs(_ context.Context, _ string) ([]string, error) { return nil, nil }
func (f *fakeStore) Delete(_ context.Context, _, _ string) error               { return nil }
