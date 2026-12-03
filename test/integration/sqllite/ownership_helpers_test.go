package sqllite

import (
	"database/sql"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/internal/engine"
	"github.com/RealZimboGuy/gopherflow/internal/migrations"
	"github.com/RealZimboGuy/gopherflow/internal/repository"
	"github.com/RealZimboGuy/gopherflow/internal/util"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/core"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
	migrate "github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "modernc.org/sqlite"
)

// openTestDB opens the integration test's SQLite database on a second connection,
// the way an operator script or a second node would.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("GFLOW_DATABASE_SQLLITE_FILE_NAME") + "?_busy_timeout=10000&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// migrateTestDB applies the shipped SQLite schema to the test database. The
// standalone-manager tests do not start a full App (which migrates on setup), so
// they create the schema themselves.
func migrateTestDB(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("GFLOW_DATABASE_SQLLITE_FILE_NAME") + "?_busy_timeout=10000&_pragma=journal_mode(WAL)"
	sub, err := fs.Sub(migrations.FS, "sqllite3")
	if err != nil {
		t.Fatalf("migration fs: %v", err)
	}
	source, err := iofs.New(sub, ".")
	if err != nil {
		t.Fatalf("migration source: %v", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", source, util.SqliteMigrateURL(dsn))
	if err != nil {
		t.Fatalf("migration init: %v", err)
	}
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migration up: %v", err)
	}
	if se, de := m.Close(); se != nil || de != nil {
		t.Fatalf("migration close: %v / %v", se, de)
	}
}

// newManager builds a standalone engine manager over db with its own executor
// identity. Unlike a full App it registers no HTTP routes, so several of these
// can run in one process against one database — the in-process stand-in for
// several nodes sharing a database.
func newManager(t *testing.T, db *sql.DB, clock core.Clock, registry map[string]func() core.Workflow) *engine.WorkflowManager {
	t.Helper()
	wm := engine.NewWorkflowManager(
		repository.NewWorkflowRepository(db, clock),
		repository.NewWorkflowActionRepository(db, clock),
		repository.NewExecutorRepository(db, clock),
		repository.NewExecutorStatsRepository(db, clock),
		repository.NewWorkflowDefinitionRepository(db, clock),
		&registry,
		clock,
	)
	return wm
}

// registerExecutor gives a manager its own executor row without starting its
// poll and repair loops. The ownership tests drive claims directly, so they need
// distinct node identities but not a running engine that could race them.
func registerExecutor(t *testing.T, wm *engine.WorkflowManager, db *sql.DB, name string) int64 {
	t.Helper()
	now := time.Now().UTC()
	id, err := repository.NewExecutorRepository(db, core.NewRealClock()).Save(&domain.Executor{
		Name: name, Started: now, LastActive: now, Group: "default",
		WorkerCount: 1, QueueCapacity: 10,
	})
	if err != nil {
		t.Fatalf("register executor %s: %v", name, err)
	}
	wm.SetExecutorIDForTest(id)
	return id
}

// countActions returns how many workflow_actions rows of the given type exist.
func countActions(t *testing.T, db *sql.DB, workflowID int64, actionType string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM workflow_actions WHERE workflow_id = ? AND type = ?`,
		workflowID, actionType).Scan(&n); err != nil {
		t.Fatalf("count actions: %v", err)
	}
	return n
}

// getWorkflow reads the current row state.
func getWorkflow(t *testing.T, db *sql.DB, id int64) domain.Workflow {
	t.Helper()
	var wf domain.Workflow
	err := db.QueryRow(
		`SELECT id, status, execution_count, retry_count, created, modified, next_activation, started,
		        executor_id, executor_group, workflow_type, external_id, business_key, state, state_vars, parent_workflow_id
		 FROM workflow WHERE id = ?`, id).Scan(
		&wf.ID, &wf.Status, &wf.ExecutionCount, &wf.RetryCount, &wf.Created, &wf.Modified,
		&wf.NextActivation, &wf.Started, &wf.ExecutorID, &wf.ExecutorGroup, &wf.WorkflowType,
		&wf.ExternalID, &wf.BusinessKey, &wf.State, &wf.StateVars, &wf.ParentWorkflowID)
	if err != nil {
		t.Fatalf("load workflow %d: %v", id, err)
	}
	return wf
}
