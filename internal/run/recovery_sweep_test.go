// Copyright 2026 Benjamin Touchard (Kolapsis)
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kolapsis/palier/internal/docker"
	"github.com/kolapsis/palier/internal/store"
)

// TestPalierSweepVolumeBoundary covers A6 through the real sweep entry point and
// the real docker.Client over HTTP: only copies of ended runs are deleted; the
// copies of running and failed runs are kept, and throwaway helper containers
// are removed.
func TestPalierSweepVolumeBoundary(t *testing.T) {
	var mu sync.Mutex
	var deletedVolumes []string
	var deletedContainers []string

	volumes := []struct {
		Name   string            `json:"Name"`
		Labels map[string]string `json:"Labels"`
	}{
		{Name: "copy-running", Labels: map[string]string{"palier.run": "20"}},
		{Name: "copy-failed", Labels: map[string]string{"palier.run": "21"}},
		{Name: "copy-rolled-back", Labels: map[string]string{"palier.run": "22"}},
		{Name: "copy-done", Labels: map[string]string{"palier.run": "23"}},
		{Name: "copy-abandoned", Labels: map[string]string{"palier.run": "24"}},
		{Name: "copy-stopped", Labels: map[string]string{"palier.run": "25"}},
		{Name: "copy-orphan", Labels: map[string]string{"palier.run": "99"}},
	}
	helpers := []struct {
		ID     string            `json:"Id"`
		Labels map[string]string `json:"Labels"`
	}{
		{ID: "palier-helper-copy-0001", Labels: map[string]string{"palier.helper": "copy"}},
		{ID: "palier-helper-backup-0002", Labels: map[string]string{"palier.helper": "backup"}},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(helpers)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
			id := strings.TrimPrefix(r.URL.Path, "/containers/")
			deletedContainers = append(deletedContainers, id)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/volumes":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": volumes})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/volumes/"):
			name := strings.TrimPrefix(r.URL.Path, "/volumes/")
			deletedVolumes = append(deletedVolumes, name)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	dc, err := docker.New("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	rows := []struct {
		id     int64
		status string
	}{
		{20, Running},
		{21, Failed},
		{22, RolledBack},
		{23, Done},
		{24, Abandoned},
		{25, Stopped},
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO runs (id, stack, status, dry_run, author, plan, started) VALUES (?, 'sweep', ?, 0, 'test', '{}', '2026-12-04T00:00:00Z')`, r.id, r.status); err != nil {
			t.Fatal(err)
		}
	}

	(&Engine{DB: db, Docker: dc}).sweep(context.Background())

	mu.Lock()
	defer mu.Unlock()
	wantDeletedVolumes := map[string]bool{
		"copy-rolled-back": true,
		"copy-done":        true,
		"copy-abandoned":   true,
		"copy-stopped":     true,
		"copy-orphan":      true,
	}
	gotDeleted := map[string]bool{}
	for _, v := range deletedVolumes {
		gotDeleted[v] = true
	}
	for name := range wantDeletedVolumes {
		if !gotDeleted[name] {
			t.Errorf("volume copy of an ended/unknown run %q was not deleted; deleted=%v", name, deletedVolumes)
		}
	}
	for _, kept := range []string{"copy-running", "copy-failed"} {
		if gotDeleted[kept] {
			t.Errorf("volume copy of a running/failed run %q must be kept, but it was deleted", kept)
		}
	}
	if len(deletedContainers) != 2 {
		t.Errorf("helper containers deleted = %v, want both throwaway helpers", deletedContainers)
	}
}

func TestPalierVolumeCopyKeptClassifier(t *testing.T) {
	for status, want := range map[string]bool{
		Running:    true,
		Failed:     true,
		RolledBack: false,
		Done:       false,
		Abandoned:  false,
		Stopped:    false,
		"":         false,
	} {
		if got := volumeCopyKept(status); got != want {
			t.Errorf("volumeCopyKept(%q) = %v, want %v", status, got, want)
		}
	}
}
