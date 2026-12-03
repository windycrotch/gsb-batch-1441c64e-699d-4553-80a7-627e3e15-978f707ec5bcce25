// Copyright 2026 Benjamin Touchard (Kolapsis)
// SPDX-License-Identifier: Apache-2.0

package run_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kolapsis/palier/internal/compose"
	"github.com/kolapsis/palier/internal/docker"
	"github.com/kolapsis/palier/internal/inventory"
	"github.com/kolapsis/palier/internal/plan"
	"github.com/kolapsis/palier/internal/run"
	"github.com/kolapsis/palier/internal/store"
)

// These tests drive the real Engine entry points (Recover, Begin, Execute)
// against a temporary SQLite database and an httptest fake of the Docker API.
// The compose invocation is scripted through Engine.Compose so the scenarios
// stay deterministic and need no docker-compose binary. Helpers carry the
// palierRec prefix to avoid colliding with other test files in the package.

type palierRecVolume struct {
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

type palierRecContainer struct {
	ID     string            `json:"Id"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

// palierRecDocker is a minimal Docker engine fake recording the mutating calls
// the recovery and cleanup paths make.
type palierRecDocker struct {
	mu sync.Mutex

	deletedVolumes    []string
	deletedContainers []string
	tags              []string

	volumes  []palierRecVolume
	helpers  []palierRecContainer
	apps     []palierRecContainer
	detailOK bool // when false, /containers/{id}/json reports a stopped container

	volumeDeleteStatus map[string]int
}

func (d *palierRecDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()

	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == "/containers/json":
		filters := palierRecParseFilters(r.URL.Query().Get("filters"))
		var out []palierRecContainer
		if palierRecFilterHasKey(filters, "palier.helper") {
			out = d.helpers
		} else {
			out = d.apps
		}
		out = palierRecFilterContainers(out, filters)
		palierRecWriteJSON(w, http.StatusOK, out)

	case r.Method == http.MethodGet && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/json"):
		status, exitCode := "running", 0
		if !d.detailOK {
			status, exitCode = "exited", 1
		}
		palierRecWriteJSON(w, http.StatusOK, map[string]any{
			"Id":           "app-container-0001",
			"RestartCount": 0,
			"State":        map[string]any{"Status": status, "ExitCode": exitCode},
			"HostConfig":   map[string]any{"RestartPolicy": map[string]string{"Name": "always"}},
			"Config":       map[string]any{"Labels": map[string]string{}},
		})

	case r.Method == http.MethodGet && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/logs"):
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("fake container log line\n"))

	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/containers/"):
		id := strings.TrimPrefix(p, "/containers/")
		id = strings.Split(id, "/")[0]
		d.deletedContainers = append(d.deletedContainers, id)
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodGet && p == "/volumes":
		filters := palierRecParseFilters(r.URL.Query().Get("filters"))
		palierRecWriteJSON(w, http.StatusOK, map[string]any{"Volumes": palierRecFilterVolumes(d.volumes, filters)})

	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/volumes/"):
		name, _ := url.PathUnescape(strings.TrimPrefix(p, "/volumes/"))
		d.deletedVolumes = append(d.deletedVolumes, name)
		if code, ok := d.volumeDeleteStatus[name]; ok {
			w.WriteHeader(code)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodPost && strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/tag"):
		d.tags = append(d.tags, p+"?"+r.URL.RawQuery)
		w.WriteHeader(http.StatusCreated)

	case r.Method == http.MethodPost && p == "/volumes/create":
		palierRecWriteJSON(w, http.StatusCreated, map[string]string{"Name": "created"})

	case r.Method == http.MethodPost && p == "/containers/create":
		palierRecWriteJSON(w, http.StatusCreated, map[string]string{"Id": "helperfake000001"})

	case r.Method == http.MethodPost && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/start"):
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusOK)
	}
}

func (d *palierRecDocker) snapshot() ([]string, []string, []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.deletedVolumes...), append([]string(nil), d.deletedContainers...), append([]string(nil), d.tags...)
}

func palierRecParseFilters(s string) map[string][]string {
	if s == "" {
		return nil
	}
	var f map[string][]string
	if err := json.Unmarshal([]byte(s), &f); err != nil {
		return nil
	}
	return f
}

func palierRecFilterHasKey(f map[string][]string, key string) bool {
	for _, entry := range f["label"] {
		if k, _, ok := strings.Cut(entry, "="); ok {
			if k == key {
				return true
			}
		} else if entry == key {
			return true
		}
	}
	return false
}

func palierRecLabelMatch(labels map[string]string, entries []string) bool {
	for _, entry := range entries {
		if k, v, ok := strings.Cut(entry, "="); ok {
			if labels[k] != v {
				return false
			}
		} else if _, ok := labels[entry]; !ok {
			return false
		}
	}
	return true
}

func palierRecFilterContainers(in []palierRecContainer, f map[string][]string) []palierRecContainer {
	labels := f["label"]
	if len(labels) == 0 {
		return in
	}
	var out []palierRecContainer
	for _, c := range in {
		if palierRecLabelMatch(c.Labels, labels) {
			out = append(out, c)
		}
	}
	return out
}

func palierRecFilterVolumes(in []palierRecVolume, f map[string][]string) []palierRecVolume {
	labels := f["label"]
	if len(labels) == 0 {
		return in
	}
	var out []palierRecVolume
	for _, v := range in {
		if palierRecLabelMatch(v.Labels, labels) {
			out = append(out, v)
		}
	}
	return out
}

func palierRecWriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// palierRecCompose records compose invocations and can block one "up" call or
// fail it, to exercise the recovery mutex and rollback failure paths.
type palierRecCompose struct {
	mu          sync.Mutex
	calls       []palierRecComposeCall
	upStarted   chan struct{}
	releaseUp   chan struct{}
	failUp      error
	startedOnce sync.Once
}

type palierRecComposeCall struct {
	project string
	args    []string
}

func (c *palierRecCompose) run(_ context.Context, p compose.Project, args ...string) (string, error) {
	c.mu.Lock()
	c.calls = append(c.calls, palierRecComposeCall{project: p.Name, args: append([]string(nil), args...)})
	isUp := len(args) > 0 && args[0] == "up"
	c.mu.Unlock()
	if isUp {
		if c.upStarted != nil {
			c.startedOnce.Do(func() { close(c.upStarted) })
		}
		if c.releaseUp != nil {
			select {
			case <-c.releaseUp:
			case <-context.Background().Done():
			}
		}
		if c.failUp != nil {
			return "", c.failUp
		}
	}
	return "", nil
}

func (c *palierRecCompose) snapshot() []palierRecComposeCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]palierRecComposeCall(nil), c.calls...)
}

func (c *palierRecCompose) count(pred func(palierRecComposeCall) bool) int {
	n := 0
	for _, call := range c.snapshot() {
		if pred(call) {
			n++
		}
	}
	return n
}

type palierRecEnv struct {
	t    *testing.T
	db   *sql.DB
	fx   *palierRecDocker
	srv  *httptest.Server
	dir  string
	eng  *run.Engine
	comp *palierRecCompose

	finMu    sync.Mutex
	finished []palierRecFinish
}

type palierRecFinish struct {
	stack  string
	id     int64
	status string
	cause  string
}

func palierRecNewEnv(t *testing.T, fx *palierRecDocker, comp *palierRecCompose) *palierRecEnv {
	t.Helper()
	if fx == nil {
		fx = &palierRecDocker{detailOK: true}
	}
	srv := httptest.NewServer(fx)
	t.Cleanup(srv.Close)
	dc, err := docker.New("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dir := t.TempDir()
	eng := &run.Engine{DB: db, Docker: dc, DockerHost: "tcp://127.0.0.1:2375", Stable: 0}
	env := &palierRecEnv{t: t, db: db, fx: fx, srv: srv, dir: dir, eng: eng, comp: comp}
	eng.Finished = func(stack string, id int64, status, cause string) {
		env.finMu.Lock()
		defer env.finMu.Unlock()
		env.finished = append(env.finished, palierRecFinish{stack: stack, id: id, status: status, cause: cause})
	}
	if comp != nil {
		eng.Compose = comp.run
	}
	return env
}

func (e *palierRecEnv) finishedStatus(id int64) (string, string) {
	e.finMu.Lock()
	defer e.finMu.Unlock()
	for _, f := range e.finished {
		if f.id == id {
			return f.status, f.cause
		}
	}
	return "", ""
}

func palierRecInsertRun(t *testing.T, db *sql.DB, id int64, stack, status string, modified bool, checkpoint string) {
	t.Helper()
	mod := 0
	if modified {
		mod = 1
	}
	_, err := db.Exec(`INSERT INTO runs (id, stack, status, dry_run, author, plan, checkpoint, modified, started)
		VALUES (?, ?, ?, 0, 'recovery-test', '{"steps":[]}', ?, ?, '2026-12-04T00:00:00Z')`,
		id, stack, status, checkpoint, mod)
	if err != nil {
		t.Fatalf("insert run %d: %v", id, err)
	}
}

func palierRecRunRow(t *testing.T, db *sql.DB, id int64) (string, string) {
	t.Helper()
	var status, msg string
	if err := db.QueryRow(`SELECT status, error FROM runs WHERE id = ?`, id).Scan(&status, &msg); err != nil {
		t.Fatalf("read run %d: %v", id, err)
	}
	return status, msg
}

func palierRecEvents(db *sql.DB, id int64) []string {
	rows, err := db.Query(`SELECT message FROM run_events WHERE run_id = ? ORDER BY rowid`, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var msg string
		if rows.Scan(&msg) == nil {
			out = append(out, msg)
		}
	}
	return out
}

func palierRecEventCount(db *sql.DB, id int64, contains string) int {
	n := 0
	for _, msg := range palierRecEvents(db, id) {
		if strings.Contains(msg, contains) {
			n++
		}
	}
	return n
}

func palierRecEventHas(events []string, contains string) bool {
	return palierRecSlicesContainsFunc(events, func(msg string) bool { return strings.Contains(msg, contains) })
}

func palierRecSlicesContainsFunc[S ~[]E, E any](s S, pred func(E) bool) bool {
	for _, x := range s {
		if pred(x) {
			return true
		}
	}
	return false
}

// palierRecCheckpointFile writes a Compose file whose on-disk content is the
// modified (new) image and returns a checkpoint holding the old content the
// rollback must restore, plus the file path and the expected restored data.
func (e *palierRecEnv) palierRecCheckpoint(stack string, id int64, mutate func(*run.Checkpoint)) (string, string, string) {
	e.t.Helper()
	file := filepath.Join(e.dir, "compose.yaml")
	modifiedData := "services:\n  app:\n    image: repo/app:2.0\n"
	if err := os.WriteFile(file, []byte(modifiedData), 0o644); err != nil {
		e.t.Fatalf("write compose: %v", err)
	}
	fs, err := compose.ReadState(file)
	if err != nil {
		e.t.Fatalf("read state: %v", err)
	}
	oldData := "services:\n  app:\n    image: repo/app:1.0\n"
	fs.Data = oldData
	cp := &run.Checkpoint{
		Step:    0,
		Project: compose.Project{Name: stack, WorkingDir: e.dir, ConfigFiles: []string{file}},
		Files:   []compose.FileState{fs},
		Services: []run.Saved{{
			Name: "app", Image: "repo/app", Tag: "1.0", ImageID: "img-old-" + fmt.Sprint(id),
		}},
		CreatedVolumes: []string{stack + "_created-volume"},
	}
	if mutate != nil {
		mutate(cp)
	}
	body, err := json.Marshal(cp)
	if err != nil {
		e.t.Fatalf("marshal checkpoint: %v", err)
	}
	return string(body), file, oldData
}

func palierRecAppContainer(stack string) palierRecContainer {
	return palierRecContainer{
		ID:     "app-container-0001",
		State:  "running",
		Labels: map[string]string{"com.docker.compose.project": stack, "com.docker.compose.service": "app"},
	}
}

// A1: a run that never entered the modification phase is abandoned with a reason.
func TestPalierRecAbandonsUnmodifiedRun(t *testing.T) {
	env := palierRecNewEnv(t, &palierRecDocker{detailOK: true}, &palierRecCompose{})
	palierRecInsertRun(t, env.db, 1, "stack-a1", run.Running, false, "")

	if err := env.eng.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	status, msg := palierRecRunRow(t, env.db, 1)
	if status != run.Abandoned {
		t.Fatalf("status = %q, want abandoned (error: %s)", status, msg)
	}
	if !strings.Contains(msg, "Palier stopped during the run") || !strings.Contains(msg, "modified") {
		t.Fatalf("abandon reason not recorded: %q", msg)
	}
	if got := palierRecEventCount(env.db, 1, "recovery at startup: no changes made"); got != 1 {
		t.Errorf("abandon recovery marker events = %d, want 1; events: %v", got, palierRecEvents(env.db, 1))
	}
	if got := palierRecEventCount(env.db, 1, "result: abandoned"); got != 1 {
		t.Errorf("result event count = %d, want 1", got)
	}
	if fStatus, fCause := env.finishedStatus(1); fStatus != run.Abandoned || !strings.Contains(fCause, "stopped") {
		t.Errorf("Finished callback = %q %q", fStatus, fCause)
	}
	if calls := env.comp.count(func(palierRecComposeCall) bool { return true }); calls != 0 {
		t.Errorf("an unmodified run must not run compose, got %d calls", calls)
	}
	if dv, _, _ := env.fx.snapshot(); len(dv) != 0 {
		t.Errorf("no volume deletion expected, got %v", dv)
	}
}

// A2: a modified run with a parseable checkpoint is rolled back successfully.
func TestPalierRecRollsBackModifiedRun(t *testing.T) {
	fx := &palierRecDocker{detailOK: true, apps: []palierRecContainer{palierRecAppContainer("stack-a2")}}
	comp := &palierRecCompose{}
	env := palierRecNewEnv(t, fx, comp)
	cpJSON, file, oldData := env.palierRecCheckpoint("stack-a2", 2, func(cp *run.Checkpoint) {
		cp.Snapshots = []run.Snapshot{{
			Service: "app",
			Mount:   inventory.Mount{Type: "volume", Source: "appdata", Destination: "/data"},
			Volume:  "palier-run2-step0-app-0",
		}}
	})
	palierRecInsertRun(t, env.db, 2, "stack-a2", run.Running, true, cpJSON)

	if err := env.eng.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	status, msg := palierRecRunRow(t, env.db, 2)
	if status != run.RolledBack {
		t.Fatalf("status = %q, want rolled_back (error: %s)", status, msg)
	}
	restored, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != oldData {
		t.Errorf("Compose file not restored:\n got %q\nwant %q", restored, oldData)
	}
	calls := comp.snapshot()
	var upCall *palierRecComposeCall
	for i := range calls {
		if calls[i].args[0] == "up" {
			upCall = &calls[i]
		}
	}
	if upCall == nil {
		t.Fatalf("restore did not run compose up: %+v", calls)
	}
	if upCall.project != "stack-a2" || !palierRecSlicesContains(upCall.args, "-d") || !palierRecSlicesContains(upCall.args, "--pull") || !palierRecSlicesContains(upCall.args, "missing") {
		t.Errorf("unexpected up call: project=%q args=%v", upCall.project, upCall.args)
	}
	dv, _, tags := fx.snapshot()
	if !palierRecSlicesContains(dv, "stack-a2_created-volume") {
		t.Errorf("created volume not deleted: %v", dv)
	}
	if !palierRecSlicesContains(dv, "palier-run2-step0-app-0") {
		t.Errorf("snapshot copy not dropped after rollback: %v", dv)
	}
	if len(tags) != 1 || !strings.HasPrefix(tags[0], "/images/img-old-2/tag?") || !strings.Contains(tags[0], "repo%2Fapp") || !strings.Contains(tags[0], "tag=1.0") {
		t.Errorf("original image not retagged: %v", tags)
	}
	events := palierRecEvents(env.db, 2)
	for _, want := range []string{"rolling back the whole stack to the checkpoint", file + " restored", "original images retagged", "result: rolled back"} {
		if !palierRecEventHas(events, want) {
			t.Errorf("event %q missing from %v", want, events)
		}
	}
	if fStatus, _ := env.finishedStatus(2); fStatus != run.RolledBack {
		t.Errorf("Finished callback status = %q", fStatus)
	}
}

func palierRecSlicesContains[S ~[]E, E comparable](s S, v E) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// A3: an unreadable checkpoint ends the run failed with the reason and is not
// silently dropped and never left running.
func TestPalierRecUnreadableCheckpointFails(t *testing.T) {
	for _, bad := range []string{"{not json", `{"step":"not-an-int"}`, ""} {
		t.Run("checkpoint="+bad, func(t *testing.T) {
			fx := &palierRecDocker{detailOK: true}
			comp := &palierRecCompose{}
			env := palierRecNewEnv(t, fx, comp)
			palierRecInsertRun(t, env.db, 3, "stack-a3", run.Running, true, bad)

			if err := env.eng.Recover(context.Background()); err != nil {
				t.Fatalf("Recover: %v", err)
			}
			status, msg := palierRecRunRow(t, env.db, 3)
			if status != run.Failed {
				t.Fatalf("status = %q, want failed; msg=%s", status, msg)
			}
			if !strings.Contains(msg, "unreadable checkpoint") {
				t.Errorf("failure reason does not explain the bad checkpoint: %q", msg)
			}
			if got := palierRecEventCount(env.db, 3, "checkpoint cannot be parsed"); got != 1 {
				t.Errorf("parse-failure events = %d, want 1: %v", got, palierRecEvents(env.db, 3))
			}
			if comp.count(func(palierRecComposeCall) bool { return true }) != 0 {
				t.Error("no rollback side effect must run for an unreadable checkpoint")
			}
			if dv, _, _ := fx.snapshot(); len(dv) != 0 {
				t.Errorf("no volume deletion expected, got %v", dv)
			}
			if fStatus, _ := env.finishedStatus(3); fStatus != run.Failed {
				t.Errorf("Finished callback = %q, want failed", fStatus)
			}
		})
	}
}

// A4: while recovery is rolling a stack back, a new Begin on the same stack is
// refused with ErrBusy; a Begin on another stack is allowed; once Recover
// returns the same stack accepts a new run.
func TestPalierRecMutexWithConcurrentBegin(t *testing.T) {
	fx := &palierRecDocker{detailOK: true, apps: []palierRecContainer{palierRecAppContainer("stack-a4")}}
	upStarted := make(chan struct{})
	releaseUp := make(chan struct{})
	comp := &palierRecCompose{upStarted: upStarted, releaseUp: releaseUp}
	env := palierRecNewEnv(t, fx, comp)
	cpJSON, _, _ := env.palierRecCheckpoint("stack-a4", 4, nil)
	palierRecInsertRun(t, env.db, 4, "stack-a4", run.Running, true, cpJSON)

	recDone := make(chan error, 1)
	go func() { recDone <- env.eng.Recover(context.Background()) }()
	select {
	case <-upStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("recovery never reached the rollback compose call")
	}

	plan := &plan.Plan{Steps: []plan.Step{{}}}
	if _, err := env.eng.Begin(context.Background(), "stack-a4", plan, "concurrent", false); !errors.Is(err, run.ErrBusy) {
		t.Fatalf("Begin on the recovering stack = %v, want ErrBusy", err)
	}
	otherID, err := env.eng.Begin(context.Background(), "stack-a4-other", plan, "concurrent", false)
	if err != nil {
		t.Fatalf("Begin on a different stack during recovery: %v", err)
	}
	if otherID == 4 {
		t.Fatalf("other stack got the interrupted run id %d", otherID)
	}

	close(releaseUp)
	select {
	case err := <-recDone:
		if err != nil {
			t.Fatalf("Recover: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Recover did not finish after releasing the rollback")
	}

	if status, msg := palierRecRunRow(t, env.db, 4); status != run.RolledBack {
		t.Fatalf("interrupted run = %q (%s), want rolled_back", status, msg)
	}
	newID, err := env.eng.Begin(context.Background(), "stack-a4", plan, "after-recovery", false)
	if err != nil {
		t.Fatalf("Begin on the released stack must succeed: %v", err)
	}
	if newID == 4 {
		t.Fatal("the new run reused the recovered run id")
	}
	if comp.count(func(c palierRecComposeCall) bool { return c.args[0] == "up" }) != 1 {
		t.Errorf("rollback up calls = %d, want exactly 1", comp.count(func(c palierRecComposeCall) bool { return c.args[0] == "up" }))
	}
}

// A5: triggering recovery repeatedly, sequentially and concurrently, finalizes
// the run once: restore side effects, volume deletions and the event trail are
// not duplicated.
func TestPalierRecRepeatedTriggersAreIdempotent(t *testing.T) {
	t.Run("sequential", func(t *testing.T) {
		fx := &palierRecDocker{detailOK: true, apps: []palierRecContainer{palierRecAppContainer("stack-a5s")}}
		comp := &palierRecCompose{}
		env := palierRecNewEnv(t, fx, comp)
		cpJSON, file, _ := env.palierRecCheckpoint("stack-a5s", 9, func(cp *run.Checkpoint) {
			cp.Snapshots = []run.Snapshot{{Service: "app", Mount: inventory.Mount{Type: "volume", Source: "data", Destination: "/data"}, Volume: "palier-run9-step0-app-0"}}
		})
		palierRecInsertRun(t, env.db, 9, "stack-a5s", run.Running, true, cpJSON)

		if err := env.eng.Recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if status, _ := palierRecRunRow(t, env.db, 9); status != run.RolledBack {
			t.Fatalf("first recovery status = %s", status)
		}
		upAfterFirst := comp.count(func(c palierRecComposeCall) bool { return c.args[0] == "up" })
		delAfterFirst := palierRecCountDelete(fx, "palier-run9-step0-app-0")
		markerAfterFirst := palierRecEventCount(env.db, 9, "recovery at startup: the stack had been modified")
		resultAfterFirst := palierRecEventCount(env.db, 9, "result: rolled back")
		if upAfterFirst != 1 || delAfterFirst != 1 || markerAfterFirst != 1 || resultAfterFirst != 1 {
			t.Fatalf("after first recovery: up=%d del=%d marker=%d result=%d", upAfterFirst, delAfterFirst, markerAfterFirst, resultAfterFirst)
		}

		// A second startup pass and a direct per-run re-trigger must be no-ops.
		if err := env.eng.Recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := env.eng.RecoverRun(context.Background(), 9); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if !after.ModTime().Equal(before.ModTime()) {
			t.Errorf("Compose file was rewritten by a repeated recovery: mtime %v -> %v", before.ModTime(), after.ModTime())
		}
		if up := comp.count(func(c palierRecComposeCall) bool { return c.args[0] == "up" }); up != 1 {
			t.Errorf("up calls after repeated recovery = %d, want 1", up)
		}
		if del := palierRecCountDelete(fx, "palier-run9-step0-app-0"); del != 1 {
			t.Errorf("snapshot volume deletes after repeated recovery = %d, want 1", del)
		}
		if m := palierRecEventCount(env.db, 9, "recovery at startup: the stack had been modified"); m != 1 {
			t.Errorf("recovery marker events = %d, want 1", m)
		}
		if r := palierRecEventCount(env.db, 9, "result: rolled back"); r != 1 {
			t.Errorf("result events = %d, want 1", r)
		}
	})

	t.Run("concurrent", func(t *testing.T) {
		fx := &palierRecDocker{detailOK: true, apps: []palierRecContainer{palierRecAppContainer("stack-a5c")}}
		comp := &palierRecCompose{}
		env := palierRecNewEnv(t, fx, comp)
		cpJSON, _, _ := env.palierRecCheckpoint("stack-a5c", 10, func(cp *run.Checkpoint) {
			cp.Snapshots = []run.Snapshot{{Service: "app", Mount: inventory.Mount{Type: "volume", Source: "data", Destination: "/data"}, Volume: "palier-run10-step0-app-0"}}
		})
		palierRecInsertRun(t, env.db, 10, "stack-a5c", run.Running, true, cpJSON)

		const n = 8
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- env.eng.Recover(context.Background())
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("concurrent Recover: %v", err)
			}
		}
		if status, msg := palierRecRunRow(t, env.db, 10); status != run.RolledBack {
			t.Fatalf("status = %q (%s), want rolled_back", status, msg)
		}
		if up := comp.count(func(c palierRecComposeCall) bool { return c.args[0] == "up" }); up != 1 {
			t.Errorf("concurrent recoveries ran rollback up %d times, want 1", up)
		}
		if del := palierRecCountDelete(fx, "palier-run10-step0-app-0"); del != 1 {
			t.Errorf("snapshot volume deleted %d times, want 1", del)
		}
		if m := palierRecEventCount(env.db, 10, "recovery at startup: the stack had been modified"); m != 1 {
			t.Errorf("recovery marker events = %d, want 1", m)
		}
		if r := palierRecEventCount(env.db, 10, "result: rolled back"); r != 1 {
			t.Errorf("result events = %d, want 1", r)
		}
	})
}

func palierRecCountDelete(fx *palierRecDocker, volume string) int {
	dv, _, _ := fx.snapshot()
	n := 0
	for _, v := range dv {
		if v == volume {
			n++
		}
	}
	return n
}

// A7: when the rollback itself fails (compose failure or failed verification),
// the run ends failed with the reason and the volume copies of the run are kept.
func TestPalierRecRollbackFailureFailsAndKeepsScene(t *testing.T) {
	t.Run("restore compose fails", func(t *testing.T) {
		fx := &palierRecDocker{
			detailOK: true,
			volumes:  []palierRecVolume{{Name: "palier-run3-step0-app-0", Labels: map[string]string{"palier.run": "3"}}},
		}
		comp := &palierRecCompose{failUp: errors.New("simulated compose up boom")}
		env := palierRecNewEnv(t, fx, comp)
		cpJSON, _, _ := env.palierRecCheckpoint("stack-a7", 3, nil)
		palierRecInsertRun(t, env.db, 3, "stack-a7", run.Running, true, cpJSON)

		if err := env.eng.Recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		status, msg := palierRecRunRow(t, env.db, 3)
		if status != run.Failed {
			t.Fatalf("status = %q, want failed; msg=%s", status, msg)
		}
		if !strings.Contains(msg, "rollback") || !strings.Contains(msg, "simulated compose up boom") {
			t.Errorf("failure reason does not explain the rollback failure: %q", msg)
		}
		if got := palierRecEventCount(env.db, 3, "rollback failed"); got != 1 {
			t.Errorf("rollback-failed events = %d", got)
		}
		if del := palierRecCountDelete(fx, "palier-run3-step0-app-0"); del != 0 {
			t.Errorf("the failed run copy must be kept, deleted %d times", del)
		}
		if fStatus, _ := env.finishedStatus(3); fStatus != run.Failed {
			t.Errorf("Finished callback = %q, want failed", fStatus)
		}
		// Recovery is complete and the exclusion is released even after a failed
		// rollback: a new run on the stack must be able to begin.
		newID, err := env.eng.Begin(context.Background(), "stack-a7", &plan.Plan{Steps: []plan.Step{{}}}, "after-failed", false)
		if err != nil {
			t.Fatalf("Begin after a failed recovery must succeed: %v", err)
		}
		if newID == 3 {
			t.Fatal("the new run reused the failed run id")
		}
	})

	t.Run("rollback verification fails", func(t *testing.T) {
		fx := &palierRecDocker{
			detailOK: false, // the restored container reports exited/1
			apps:     []palierRecContainer{palierRecAppContainer("stack-a7v")},
			volumes:  []palierRecVolume{{Name: "palier-run4-step0-app-0", Labels: map[string]string{"palier.run": "4"}}},
		}
		comp := &palierRecCompose{}
		env := palierRecNewEnv(t, fx, comp)
		cpJSON, _, _ := env.palierRecCheckpoint("stack-a7v", 4, nil)
		palierRecInsertRun(t, env.db, 4, "stack-a7v", run.Running, true, cpJSON)

		if err := env.eng.Recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		status, msg := palierRecRunRow(t, env.db, 4)
		if status != run.Failed {
			t.Fatalf("status = %q, want failed; msg=%s", status, msg)
		}
		if !strings.Contains(msg, "rollback") || !strings.Contains(msg, "stopped") {
			t.Errorf("expected a verification failure reason, got %q", msg)
		}
		if del := palierRecCountDelete(fx, "palier-run4-step0-app-0"); del != 0 {
			t.Errorf("the failed run copy must be kept after a verification failure")
		}
	})
}

// A8: a complete, successful plan still runs to done through Execute (baseline
// regression for the recovery refactor and the compose seam).
func TestPalierRecExecuteHappyPathBaseline(t *testing.T) {
	fx := &palierRecDocker{detailOK: true, apps: []palierRecContainer{palierRecAppContainer("stack-a8")}}
	comp := &palierRecCompose{}
	env := palierRecNewEnv(t, fx, comp)
	file := filepath.Join(env.dir, "compose.yaml")
	if err := os.WriteFile(file, []byte("services:\n  app:\n    image: repo/app:1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := &plan.Plan{Steps: []plan.Step{{
		Changes: []plan.Change{{Service: "app", From: "1.0", To: "2.0"}},
		Operations: []plan.Operation{
			{Op: "set_image", Service: "app", Image: "repo/app", Tag: "2.0"},
			{Op: "recreate", Services: []string{"app"}},
		},
	}}}
	id, err := env.eng.Begin(context.Background(), "stack-a8", p, "baseline", false)
	if err != nil {
		t.Fatal(err)
	}
	st := &inventory.Stack{
		Name:        "stack-a8",
		WorkingDir:  env.dir,
		ConfigFiles: []string{file},
		Services:    []*inventory.Service{{Name: "app", Image: "repo/app", Tag: "1.0", Version: "1.0", State: "running"}},
	}
	env.eng.Execute(context.Background(), id, st, p, false)

	status, msg := palierRecRunRow(t, env.db, id)
	if status != run.Done {
		t.Fatalf("Execute status = %q (%s), want done; events: %v", status, msg, palierRecEvents(env.db, id))
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "repo/app:2.0") {
		t.Errorf("image not upgraded in compose file:\n%s", data)
	}
	if got := palierRecEventCount(env.db, id, "result: completed"); got != 1 {
		t.Errorf("completed result events = %d, want 1", got)
	}
	if comp.count(func(c palierRecComposeCall) bool {
		return palierRecSlicesContains(c.args, "recreate") || (len(c.args) > 0 && c.args[0] == "up")
	}) != 1 {
		t.Errorf("expected one recreate/up compose call, got %+v", comp.snapshot())
	}
	if fStatus, _ := env.finishedStatus(id); fStatus != run.Done {
		t.Errorf("Finished callback = %q, want done", fStatus)
	}
}
