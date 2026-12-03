package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kushal1o1/bunker/internal/backup"
	"github.com/kushal1o1/bunker/internal/config"
)

// setupRetention writes a config with policy daily 1 (weekly and monthly 1
// too, since 0 means "use the default") and four snapshots on two days in
// one week and month, plus one folder without a manifest.
func setupRetention(t *testing.T) (cfgPath, storage string) {
	t.Helper()
	dir := t.TempDir()
	storage = filepath.Join(dir, "store")
	cfgPath = filepath.Join(dir, "bunker.yaml")
	cfg := `servers:
  web:
    host: 127.0.0.1
    backup:
      paths: [/srv/data]
storage:
  dir: ` + storage + `
retention:
  daily: 1
  weekly: 1
  monthly: 1
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"2026-10-17T18-00-00", "2026-10-17T06-00-00", "2026-10-16T09-00-00", "2026-10-15T09-00-00"} {
		d := backup.SnapshotDir(storage, "web", id)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		m := &backup.Manifest{
			Server: "web", Snapshot: id, Recipient: "age1test",
			Artifacts: []backup.ArtifactEntry{{ID: "files/srv/data", File: "files/srv-data.tar.zst.age", Size: 10, SHA256: "abc"}},
		}
		if err := backup.WriteManifest(backup.ManifestPath(d), m); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(backup.SnapshotDir(storage, "web", "2026-10-01T09-00-00"), 0o755); err != nil {
		t.Fatal(err)
	}
	return cfgPath, storage
}

func snapshotIDs(t *testing.T, storage string) []string {
	t.Helper()
	snaps, err := backup.ListSnapshots(storage, "web")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range snaps {
		ids = append(ids, s.ID)
	}
	return ids
}

func TestRetentionApplyPreviewDeletesNothing(t *testing.T) {
	cfgPath, storage := setupRetention(t)
	before := snapshotIDs(t, storage)

	if err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply"}); err != nil {
		t.Fatal(err)
	}
	if after := snapshotIDs(t, storage); !reflect.DeepEqual(after, before) {
		t.Fatalf("preview changed storage: %v -> %v", before, after)
	}
}

func TestRetentionApplyYesDeletesOnlyPruned(t *testing.T) {
	cfgPath, storage := setupRetention(t)

	if err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply", "--yes"}); err != nil {
		t.Fatal(err)
	}
	// Kept: the newest snapshot (daily 1, weekly 1, monthly 1). The old
	// folder without a manifest is an abandoned run and is deleted too.
	want := []string{"2026-10-17T18-00-00"}
	if got := snapshotIDs(t, storage); !reflect.DeepEqual(got, want) {
		t.Fatalf("after --yes = %v, want %v", got, want)
	}
}

// A folder without a manifest from the last day may still be uploading, and
// a corrupt manifest needs a human: retention leaves both alone.
func TestRetentionKeepsRecentIncompleteAndBadManifest(t *testing.T) {
	cfgPath, storage := setupRetention(t)
	recent := backup.NewSnapshotID(time.Now().Add(-time.Hour))
	if err := os.MkdirAll(backup.SnapshotDir(storage, "web", recent), 0o755); err != nil {
		t.Fatal(err)
	}
	bad := backup.SnapshotDir(storage, "web", "2026-10-02T09-00-00")
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup.ManifestPath(bad), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply", "--yes"}); err != nil {
		t.Fatal(err)
	}
	want := []string{recent, "2026-10-17T18-00-00", "2026-10-02T09-00-00"}
	if got := snapshotIDs(t, storage); !reflect.DeepEqual(got, want) {
		t.Fatalf("after --yes = %v, want %v", got, want)
	}
}

func TestRetentionApplyUnknownServer(t *testing.T) {
	cfgPath, _ := setupRetention(t)
	if err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply", "nope"}); err == nil {
		t.Fatal("want error for unknown server")
	}
}

// A snapshot whose run is still in progress must never be pruned, even though
// it already has a manifest locally (the S3 upload happens afterwards).
func TestRetentionSkipsSnapshotInUse(t *testing.T) {
	cfgPath, storage := setupRetention(t)
	remote := newMemStore()
	withBothStores(t, storage, remote)

	// Hold the in-flight slot for the second-newest snapshot: the policy
	// would delete it, but a run is writing it.
	inUse := "2026-10-17T06-00-00"
	lease, err := backup.Acquire(&backup.Stores{Local: &backup.LocalStore{Dir: storage}, Remote: remote}, "web", inUse)
	if err != nil {
		t.Fatalf("hold in-flight slot: %v", err)
	}
	defer lease.Release()

	if err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if got := snapshotIDs(t, storage); !reflect.DeepEqual(got, []string{"2026-10-17T18-00-00", inUse}) {
		t.Fatalf("after --yes = %v, want the newest plus the in-use snapshot", got)
	}
}

// failingLocalStore refuses to delete for one server only, standing in for a
// disk or permission problem while another server must still be pruned.
type failingLocalStore struct {
	*backup.LocalStore
	failServer string
}

func (s failingLocalStore) Delete(ctx context.Context, server, snapshot string) error {
	if server == s.failServer {
		return fmt.Errorf("simulated failure deleting %s/%s", server, snapshot)
	}
	return s.LocalStore.Delete(ctx, server, snapshot)
}

// setupTwoServers writes one complete old snapshot for web and db each, then
// makes the local store fail deletes for web.
func setupTwoServers(t *testing.T) (cfgPath, storage string) {
	t.Helper()
	dir := t.TempDir()
	storage = filepath.Join(dir, "store")
	cfgPath = filepath.Join(dir, "bunker.yaml")
	cfg := `servers:
  web:
    host: 127.0.0.1
    backup:
      paths: [/srv/data]
  db:
    host: 127.0.0.1
    backup:
      paths: [/srv/db]
storage:
  dir: ` + storage + `
retention:
  daily: 1
  weekly: 1
  monthly: 1
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, server := range []string{"web", "db"} {
		for _, id := range []string{"2026-10-15T09-00-00", "2026-10-17T18-00-00"} {
			d := backup.SnapshotDir(storage, server, id)
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
			m := &backup.Manifest{
				Server: server, Snapshot: id, Recipient: "age1test",
				Artifacts: []backup.ArtifactEntry{{ID: "files/srv/data", File: "files/srv-data.tar.zst.age", Size: 10, SHA256: "abc"}},
			}
			if err := backup.WriteManifest(backup.ManifestPath(d), m); err != nil {
				t.Fatal(err)
			}
		}
	}
	return cfgPath, storage
}

// One server's delete failing must not stop the other server from being
// pruned, and the command must still report the failure at the end.
func TestRetentionDeleteFailureDoesNotStopOtherServers(t *testing.T) {
	cfgPath, storage := setupTwoServers(t)
	prev := storesFromConfig
	storesFromConfig = func(*config.Config) (*backup.Stores, error) {
		return &backup.Stores{Local: failingLocalStore{LocalStore: &backup.LocalStore{Dir: storage}, failServer: "web"}}, nil
	}
	t.Cleanup(func() { storesFromConfig = prev })

	err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply", "--yes"})
	if err == nil {
		t.Fatal("retention returned nil despite a delete failure")
	}
	// db's old snapshot was pruned although web's delete failed.
	ids, listErr := backup.ListSnapshots(storage, "db")
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(ids) != 1 || ids[0].ID != "2026-10-17T18-00-00" {
		t.Fatalf("db after failed web delete = %+v, want only the newest", ids)
	}
}

// The writing marker is what a separate `retention apply` process sees while
// a run is still writing a snapshot: its local manifest already exists, so
// age alone cannot protect it.
func TestRetentionSkipsSnapshotWithWritingMarker(t *testing.T) {
	cfgPath, storage := setupRetention(t)
	marker := backup.SnapshotDir(storage, "web", "2026-10-17T06-00-00")
	if err := os.WriteFile(filepath.Join(marker, backup.WritingMarker), []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply", "--yes"}); err != nil {
		t.Fatal(err)
	}
	got := snapshotIDs(t, storage)
	if !reflect.DeepEqual(got, []string{"2026-10-17T18-00-00", "2026-10-17T06-00-00"}) {
		t.Fatalf("after --yes = %v, want the newest plus the marked snapshot", got)
	}

	// Once the marker is gone (the run finished or crashed long ago) the
	// snapshot is prunable again.
	if err := os.Remove(filepath.Join(marker, backup.WritingMarker)); err != nil {
		t.Fatal(err)
	}
	if err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if got := snapshotIDs(t, storage); !reflect.DeepEqual(got, []string{"2026-10-17T18-00-00"}) {
		t.Fatalf("after marker removal = %v, want only the newest", got)
	}
}

// A marker left by a crashed run older than WritingStaleAfter must not protect
// a snapshot forever.
func TestRetentionIgnoresStaleWritingMarker(t *testing.T) {
	cfgPath, storage := setupRetention(t)
	marker := filepath.Join(backup.SnapshotDir(storage, "web", "2026-10-17T06-00-00"), backup.WritingMarker)
	stale := time.Now().UTC().Add(-backup.WritingStaleAfter - time.Hour).Format(time.RFC3339Nano)
	if err := os.WriteFile(marker, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ExecuteContext(context.Background(), []string{"-c", cfgPath, "retention", "apply", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if got := snapshotIDs(t, storage); !reflect.DeepEqual(got, []string{"2026-10-17T18-00-00"}) {
		t.Fatalf("after --yes = %v, want only the newest (stale marker ignored)", got)
	}
}
