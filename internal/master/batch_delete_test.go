// batch_delete_test.go covers the batch-delete HTTP contract and the shared
// DeleteInstance semantic: request validation (empty / over-100 / malformed),
// per-id outcomes (deleted / not_found / forbidden), in-batch de-duplication,
// registry removal, and synchronous GOB persistence. These tests use only
// stopped in-memory instances, so no child processes are spawned.
package master

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NodePassProject/nodepass/internal/common"
)

// newBatchTestMaster builds a Master with a temporary state file and the
// coordination channels/maps the delete paths rely on.
func newBatchTestMaster(t *testing.T) *Master {
	t.Helper()
	m := &Master{
		Common:        common.NewCommon(common.NewLogger(common.None, false), nil),
		StatePath:     filepath.Join(t.TempDir(), "gob", "nodepass.gob"),
		NotifyChannel: make(chan *InstanceEvent, 16),
		TCPingSem:     make(chan struct{}, PingSemLimit),
		PeriodicDone:  make(chan struct{}),
		deleteLocks:   make(map[string]*sync.Mutex),
	}
	return m
}

func seedStoppedInstance(m *Master, id string) *Instance {
	inst := &Instance{
		ID:      id,
		Alias:   "test-" + id,
		Type:    "client",
		Status:  "stopped",
		URL:     "client://127.0.0.1:0/127.0.0.1:1",
		Config:  "client://127.0.0.1:0/127.0.0.1:1",
		Restart: false,
		Meta:    Meta{Tags: map[string]string{}},
		stopped: make(chan struct{}),
	}
	m.Instances.Store(id, inst)
	return inst
}

func serveBatch(m *Master, body string, method string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/instances/batch-delete", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	m.HandleBatchDeleteInstances(rec, req)
	return rec
}

func TestBatchDeleteValidation(t *testing.T) {
	m := newBatchTestMaster(t)

	// Empty ids list -> 400, and nothing is deleted (registry stays empty).
	rec := serveBatch(m, `{"ids":[]}`, http.MethodPost)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty ids: expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "error") {
		t.Fatalf("empty ids: expected explanatory error body, got %s", rec.Body.String())
	}

	// More than 100 ids -> 400. Build a JSON array with 101 distinct entries.
	ids := make([]string, 101)
	for i := range ids {
		ids[i] = "bulk" + string(rune('a'+i%26)) + string(rune('0'+i%10)) + string(rune('a'+(i/26)%26))
	}
	payload, _ := json.Marshal(BatchDeleteRequest{IDs: ids})
	rec = serveBatch(m, string(payload), http.MethodPost)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("101 ids: expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "100") {
		t.Fatalf("101 ids: expected message mentioning limit 100, got %s", rec.Body.String())
	}

	// Malformed JSON -> 400.
	rec = serveBatch(m, `{not json`, http.MethodPost)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed json: expected 400, got %d", rec.Code)
	}

	// Wrong method -> 405.
	rec = serveBatch(m, `{"ids":["x"]}`, http.MethodGet)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: expected 405, got %d", rec.Code)
	}

	// Validation must not touch the registry.
	count := 0
	m.Instances.Range(func(_, _ any) bool { count++; return true })
	if count != 0 {
		t.Fatalf("validation requests must not create/delete registry entries, found %d", count)
	}
}

func TestBatchDeleteOutcomesDedupAndPersistence(t *testing.T) {
	m := newBatchTestMaster(t)
	seedStoppedInstance(m, "aaaa0001")
	seedStoppedInstance(m, "bbbb0002")
	// The protected API-key record must survive and be reported forbidden.
	apiKey := &Instance{ID: APIKeyID, URL: "0123456789abcdef0123456789abcdef",
		Meta: Meta{Tags: map[string]string{}}}
	m.Instances.Store(APIKeyID, apiKey)

	payload := `{"ids":["aaaa0001","bbbb0002","aaaa0001","********","missing-id"]}`
	rec := serveBatch(m, payload, http.MethodPost)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	var results []BatchDeleteResult
	if err := json.Unmarshal(rec.Body.Bytes(), &results); err != nil {
		t.Fatalf("response is not a JSON array of results: %v body=%s", err, rec.Body.String())
	}
	want := []BatchDeleteResult{
		{ID: "aaaa0001", Status: DeleteResultDeleted},
		{ID: "bbbb0002", Status: DeleteResultDeleted},
		{ID: "aaaa0001", Status: DeleteResultDeleted}, // duplicate in batch, processed once
		{ID: APIKeyID, Status: DeleteResultForbidden},
		{ID: "missing-id", Status: DeleteResultNotFound},
	}
	if len(results) != len(want) {
		t.Fatalf("expected %d results, got %d: %s", len(want), len(results), rec.Body.String())
	}
	for i := range want {
		if results[i] != want[i] {
			t.Fatalf("result[%d]=%+v want %+v (full=%s)", i, results[i], want[i], rec.Body.String())
		}
	}

	// Registry: real ids removed, API key retained.
	if _, ok := m.FindInstance("aaaa0001"); ok {
		t.Fatal("aaaa0001 still in registry after batch delete")
	}
	if _, ok := m.FindInstance("bbbb0002"); ok {
		t.Fatal("bbbb0002 still in registry after batch delete")
	}
	if _, ok := m.FindInstance(APIKeyID); !ok {
		t.Fatal("APIKeyID must remain in registry")
	}

	// State file was synchronously persisted without the deleted ids.
	data, err := os.ReadFile(m.StatePath)
	if err != nil {
		t.Fatalf("state file not written: %v", err)
	}
	for _, id := range []string{"aaaa0001", "bbbb0002"} {
		if bytes.Contains(data, []byte(id)) {
			t.Fatalf("state file still contains deleted id %s", id)
		}
	}
	if !bytes.Contains(data, []byte(APIKeyID)) {
		t.Fatal("state file lost the APIKey record")
	}

	// The shared core reports not_found on a repeat delete and forbids the key.
	if got := m.DeleteInstance("aaaa0001"); got != DeleteResultNotFound {
		t.Fatalf("repeat delete expected not_found, got %q", got)
	}
	if got := m.DeleteInstance(APIKeyID); got != DeleteResultForbidden {
		t.Fatalf("API key delete expected forbidden, got %q", got)
	}
}

func TestBatchDeleteDuplicateOnlyProcessedOnce(t *testing.T) {
	m := newBatchTestMaster(t)
	seedStoppedInstance(m, "dup00001")

	rec := serveBatch(m, `{"ids":["dup00001","dup00001","dup00001"]}`, http.MethodPost)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var results []BatchDeleteResult
	if err := json.Unmarshal(rec.Body.Bytes(), &results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("one result per request id expected, got %d", len(results))
	}
	for _, r := range results {
		if r.Status != DeleteResultDeleted {
			t.Fatalf("duplicated id result should be deleted, got %+v", r)
		}
	}
	if _, ok := m.FindInstance("dup00001"); ok {
		t.Fatal("duplicated id should be removed after the batch")
	}
}

func TestDeleteInstanceCoreStates(t *testing.T) {
	m := newBatchTestMaster(t)

	if got := m.DeleteInstance(APIKeyID); got != DeleteResultForbidden {
		t.Fatalf("APIKeyID -> forbidden, got %q", got)
	}
	if got := m.DeleteInstance("ghost-id"); got != DeleteResultNotFound {
		t.Fatalf("missing id -> not_found, got %q", got)
	}

	inst := seedStoppedInstance(m, "core0001")
	if got := m.DeleteInstance("core0001"); got != DeleteResultDeleted {
		t.Fatalf("existing stopped id -> deleted, got %q", got)
	}
	if inst.deleted != true {
		t.Fatal("instance should carry the deleted marker")
	}
	if _, ok := m.FindInstance("core0001"); ok {
		t.Fatal("deleted instance must be removed from registry")
	}
}
