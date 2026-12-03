// Copyright (c) 2017 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uber/storagetapper/state"
	"github.com/uber/storagetapper/types"
)

// This file verifies the cluster lifecycle convergence (registration
// idempotency/conflict, reference-checked deletion, 404 position queries and
// delete/query race safety) through the REAL HTTP entry point: a full
// http.Server serving the default mux with /cluster and /table handlers, backed
// by the local MySQL state database.

const (
	lifecycleTestHost = "127.0.0.1"
)

type lifecycleHTTPResult struct {
	Status int
	Body   string
	Err    error
}

func lifecycleFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", lifecycleTestHost+":0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

// startLifecycleHTTPServer starts the production HTTP server on a random free
// port and waits for /health to serve the unchanged "OK" semantics.
func startLifecycleHTTPServer(t *testing.T) string {
	t.Helper()
	port := lifecycleFreePort(t)
	go StartHTTPServer(port)

	base := fmt.Sprintf("http://%s:%d", lifecycleTestHost, port)
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(15 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := client.Get(base + "/health")
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr == nil && resp.StatusCode == http.StatusOK && string(body) == "OK" {
				return base
			}
			lastErr = fmt.Errorf("health response status=%d body=%q err=%v", resp.StatusCode, string(body), readErr)
		} else {
			lastErr = err
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("lifecycle HTTP server did not become ready at %s: %v", base, lastErr)
	return ""
}

func lifecycleJSON(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func lifecycleMustJSON(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("failed to marshal lifecycle request: %v", err))
	}
	return string(b)
}

func lifecyclePostJSON(client *http.Client, base, path, payload string) lifecycleHTTPResult {
	req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(payload))
	if err != nil {
		return lifecycleHTTPResult{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return lifecycleHTTPResult{Err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return lifecycleHTTPResult{Status: resp.StatusCode, Err: err}
	}
	return lifecycleHTTPResult{Status: resp.StatusCode, Body: string(body)}
}

func lifecycleClusterAddPayload(name, host string, port int, user, pw string) string {
	return lifecycleMustJSON(map[string]interface{}{
		"cmd":  "add",
		"name": name,
		"host": host,
		"port": port,
		"user": user,
		"pw":   pw,
	})
}

func lifecycleClusterDelPayload(name string) string {
	return lifecycleMustJSON(map[string]interface{}{"cmd": "del", "name": name})
}

func lifecycleClusterPos(client *http.Client, base, name string) lifecycleHTTPResult {
	u := base + "/cluster?cmd=pos&name=" + url.QueryEscape(name)
	resp, err := client.Get(u)
	if err != nil {
		return lifecycleHTTPResult{Err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return lifecycleHTTPResult{Status: resp.StatusCode, Err: err}
	}
	return lifecycleHTTPResult{Status: resp.StatusCode, Body: string(body)}
}

func lifecycleClusterCount(t *testing.T, name string) int {
	t.Helper()
	var cnt int
	require.NoError(t, state.GetDB().QueryRow("SELECT COUNT(*) FROM clusters WHERE name=?", name).Scan(&cnt))
	return cnt
}

func lifecycleClusterStateCount(t *testing.T, name string) int {
	t.Helper()
	var cnt int
	require.NoError(t, state.GetDB().QueryRow("SELECT COUNT(*) FROM cluster_state WHERE cluster=?", name).Scan(&cnt))
	return cnt
}

// lifecyclePurgeCluster removes every state row belonging to the named cluster
// so tests are independent of each other and of pre-existing data.
func lifecyclePurgeCluster(t *testing.T, name string) {
	t.Helper()
	db := state.GetDB()
	_, _ = db.Exec("DELETE FROM registrations WHERE cluster=?", name)
	_, _ = db.Exec("DELETE FROM state WHERE cluster=?", name)
	_, _ = db.Exec("DELETE FROM cluster_state WHERE cluster=?", name)
	_, _ = db.Exec("DELETE FROM clusters WHERE name=?", name)
}

func lifecyclePurgePrefix(t *testing.T, prefix string) {
	t.Helper()
	db := state.GetDB()
	like := prefix + "%"
	_, _ = db.Exec("DELETE FROM registrations WHERE cluster LIKE ?", like)
	_, _ = db.Exec("DELETE FROM state WHERE cluster LIKE ?", like)
	_, _ = db.Exec("DELETE FROM cluster_state WHERE cluster LIKE ?", like)
	_, _ = db.Exec("DELETE FROM clusters WHERE name LIKE ?", like)
}

// TestClusterLifecycleHealthUnchanged verifies /health keeps its existing
// 200/OK plain-text contract on the real server used by the lifecycle tests.
func TestClusterLifecycleHealthUnchanged(t *testing.T) {
	base := startLifecycleHTTPServer(t)
	t.Cleanup(Shutdown)

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(base + "/health")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "OK", string(body))
	require.Contains(t, resp.Header.Get("Content-Type"), "text/plain")
}

// TestClusterLifecycleDuplicateRegistration covers requirement 1: identical
// re-registration is idempotent with unchanged record count, while any
// host/port/user difference yields a conflict and leaves the stored record
// untouched. All traffic goes through the real /cluster HTTP endpoint.
func TestClusterLifecycleDuplicateRegistration(t *testing.T) {
	base := startLifecycleHTTPServer(t)
	t.Cleanup(Shutdown)

	name := "lc_dup_cluster"
	lifecyclePurgeCluster(t, name)
	t.Cleanup(func() { lifecyclePurgeCluster(t, name) })

	client := &http.Client{Timeout: 15 * time.Second}
	payload := lifecycleClusterAddPayload(name, "lc-host.example", 3306, "lc_user", "lc_pw")

	res := lifecyclePostJSON(client, base, "/cluster", payload)
	require.Equal(t, http.StatusOK, res.Status, "initial add failed: %s", res.Body)

	res = lifecyclePostJSON(client, base, "/cluster", payload)
	require.Equal(t, http.StatusOK, res.Status, "identical re-add must be idempotent: %s", res.Body)
	require.Equal(t, 1, lifecycleClusterCount(t, name), "idempotent re-add must not add a row")

	conflicts := []string{
		lifecycleClusterAddPayload(name, "other-host.example", 3306, "lc_user", "lc_pw"),
		lifecycleClusterAddPayload(name, "lc-host.example", 3307, "lc_user", "lc_pw"),
		lifecycleClusterAddPayload(name, "lc-host.example", 3306, "other_user", "lc_pw"),
	}
	for i, conflict := range conflicts {
		res = lifecyclePostJSON(client, base, "/cluster", conflict)
		require.Equal(t, http.StatusConflict, res.Status, "conflict case %d: expected 409, body=%s", i, res.Body)
		require.Contains(t, strings.ToLower(res.Body), "conflict", "conflict error must be readable: %s", res.Body)
	}

	require.Equal(t, 1, lifecycleClusterCount(t, name), "conflicting writes must not create rows")
	var host, user string
	var port int
	require.NoError(t, state.GetDB().QueryRow(
		"SELECT host, port, user FROM clusters WHERE name=?", name).Scan(&host, &port, &user))
	require.Equal(t, "lc-host.example", host)
	require.Equal(t, 3306, port)
	require.Equal(t, "lc_user", user)

	// The form-encoded entry path must follow the same idempotent rule.
	form := url.Values{}
	form.Set("cmd", "add")
	form.Set("name", name)
	form.Set("host", "lc-host.example")
	form.Set("port", "3306")
	form.Set("user", "lc_user")
	form.Set("pw", "lc_pw")
	req, err := http.NewRequest(http.MethodPost, base+"/cluster", strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	require.NoError(t, err)
	formBody, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "form idempotent re-add failed: %s", string(formBody))
	require.Equal(t, 1, lifecycleClusterCount(t, name))

	// Position query for a cluster that was never registered is 404, not an
	// empty 200 body.
	missing := lifecycleClusterPos(client, base, "lc_never_registered_cluster")
	require.Equal(t, http.StatusNotFound, missing.Status)
	require.NotEmpty(t, strings.TrimSpace(missing.Body))

	// Clean deletion of the now-unreferenced cluster succeeds.
	res = lifecyclePostJSON(client, base, "/cluster", lifecycleClusterDelPayload(name))
	require.Equal(t, http.StatusOK, res.Status, "cleanup del failed: %s", res.Body)
	require.Equal(t, 0, lifecycleClusterCount(t, name))
}

// TestClusterLifecycleDeleteReferenced covers requirement 2 end to end through
// /table registration: a cluster referenced by an active table registration
// cannot be deleted (409 + readable error); after the table is deregistered
// the cluster can be deleted and its position query returns 404.
func TestClusterLifecycleDeleteReferenced(t *testing.T) {
	base := startLifecycleHTTPServer(t)
	t.Cleanup(Shutdown)

	name := "lc_ref_cluster"
	lifecyclePurgeCluster(t, name)
	t.Cleanup(func() { lifecyclePurgeCluster(t, name) })

	client := &http.Client{Timeout: 15 * time.Second}

	res := lifecyclePostJSON(client, base, "/cluster",
		lifecycleClusterAddPayload(name, "localhost", 3306, types.TestMySQLUser, types.TestMySQLPassword))
	require.Equal(t, http.StatusOK, res.Status, "cluster add failed: %s", res.Body)

	tableAdd := lifecycleJSON(t, map[string]interface{}{
		"cmd":          "add",
		"cluster":      name,
		"service":      "lc_ref_svc",
		"db":           "lc_ref_db",
		"table":        "lc_ref_tbl",
		"input":        types.InputMySQL,
		"output":       "kafka",
		"OutputFormat": "json",
	})
	res = lifecyclePostJSON(client, base, "/table", tableAdd)
	require.Equal(t, http.StatusOK, res.Status, "table registration failed: %s", res.Body)

	// The registration is visible through the real /table list endpoint.
	tableList := lifecycleJSON(t, map[string]interface{}{
		"cmd":     "list",
		"cluster": name,
		"service": "lc_ref_svc",
	})
	res = lifecyclePostJSON(client, base, "/table", tableList)
	require.Equal(t, http.StatusOK, res.Status, "table list failed: %s", res.Body)
	require.Contains(t, res.Body, "lc_ref_tbl")

	// Deleting the referenced cluster must be rejected with a readable error.
	res = lifecyclePostJSON(client, base, "/cluster", lifecycleClusterDelPayload(name))
	require.Equal(t, http.StatusConflict, res.Status, "referenced cluster deletion must be rejected: %s", res.Body)
	require.Contains(t, strings.ToLower(res.Body), "referenced", "error should explain the reference: %s", res.Body)
	require.Equal(t, 1, lifecycleClusterCount(t, name), "rejected deletion must keep the cluster record")
	require.Equal(t, 0, lifecycleClusterStateCount(t, name)) // no position row was seeded

	// Deregister the table through /table.
	tableDel := lifecycleJSON(t, map[string]interface{}{
		"cmd":     "del",
		"cluster": name,
		"service": "lc_ref_svc",
		"db":      "lc_ref_db",
		"table":   "lc_ref_tbl",
		"input":   types.InputMySQL,
		"output":  "kafka",
		"version": 0,
	})
	res = lifecyclePostJSON(client, base, "/table", tableDel)
	require.Equal(t, http.StatusOK, res.Status, "table deregistration failed: %s", res.Body)

	// Now the cluster has no active references and deletion fully applies.
	res = lifecyclePostJSON(client, base, "/cluster", lifecycleClusterDelPayload(name))
	require.Equal(t, http.StatusOK, res.Status, "cluster delete after table deregister failed: %s", res.Body)
	require.Equal(t, 0, lifecycleClusterCount(t, name))
	require.Equal(t, 0, lifecycleClusterStateCount(t, name))

	// Position query after deletion must be 404.
	pos := lifecycleClusterPos(client, base, name)
	require.Equal(t, http.StatusNotFound, pos.Status, "pos after delete must be 404, body=%q", pos.Body)
}

// TestClusterLifecycleConcurrentDelPos covers requirement 5: while deletion and
// position queries race on the same cluster, every query response is either
// the complete pre-delete position (exact GTID/seqno payload) or 404. An empty
// 200 body, a partial position or any other status is a failure. The scenario
// is repeated in rounds with freshly seeded state to widen the race window.
func TestClusterLifecycleConcurrentDelPos(t *testing.T) {
	base := startLifecycleHTTPServer(t)
	t.Cleanup(Shutdown)

	name := "lc_race_cluster"
	lifecyclePurgeCluster(t, name)
	t.Cleanup(func() { lifecyclePurgeCluster(t, name) })

	client := &http.Client{Timeout: 30 * time.Second}

	const (
		raceGTID  = "11111111-2222-3333-4444-555555555555:1-42"
		raceSeqno = int64(987654)
		rounds    = 20
		readers   = 16
	)
	expectedBody := lifecycleJSON(t, struct {
		SeqNo   int64 `json:"SeqNo"`
		GTIDSet string `json:"GTIDSet"`
	}{SeqNo: raceSeqno, GTIDSet: raceGTID})

	var sawComplete, sawNotFound int
	var violationMu sync.Mutex
	var violations []string

	for round := 0; round < rounds; round++ {
		lifecyclePurgeCluster(t, name)

		// Rebuild the complete pre-delete view through the real add entry and
		// a direct position seed (the position is normally written by the
		// binlog reader).
		res := lifecyclePostJSON(client, base, "/cluster",
			lifecycleClusterAddPayload(name, "localhost", 3306, types.TestMySQLUser, types.TestMySQLPassword))
		require.Equal(t, http.StatusOK, res.Status, "round %d add failed: %s", round, res.Body)
		_, err := state.GetDB().Exec(
			"INSERT INTO cluster_state(cluster, gtid, seqno) VALUES (?, ?, ?) "+
				"ON DUPLICATE KEY UPDATE gtid=VALUES(gtid), seqno=VALUES(seqno)",
			name, raceGTID, raceSeqno)
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make(chan lifecycleHTTPResult, readers)

		for i := 0; i < readers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results <- lifecycleClusterPos(client, base, name)
			}()
		}

		delDone := make(chan lifecycleHTTPResult, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			delDone <- lifecyclePostJSON(client, base, "/cluster", lifecycleClusterDelPayload(name))
		}()

		close(start)
		wg.Wait()
		close(results)

		delRes := <-delDone
		require.Equal(t, http.StatusOK, delRes.Status, "round %d del failed: %s", round, delRes.Body)

		for pos := range results {
			if pos.Err != nil {
				// The server stays up for the whole test; a transport error here
				// is itself unacceptable for the race contract.
				violationMu.Lock()
				violations = append(violations, fmt.Sprintf("round %d pos transport error: %v", round, pos.Err))
				violationMu.Unlock()
				continue
			}
			switch pos.Status {
			case http.StatusOK:
				if pos.Body == expectedBody {
					sawComplete++
				} else {
					violationMu.Lock()
					violations = append(violations, fmt.Sprintf("round %d: 200 with unexpected body %q (want %q)",
						round, pos.Body, expectedBody))
					violationMu.Unlock()
				}
			case http.StatusNotFound:
				sawNotFound++
			default:
				violationMu.Lock()
				violations = append(violations, fmt.Sprintf("round %d: unexpected pos status %d body %q",
					round, pos.Status, pos.Body))
				violationMu.Unlock()
			}
		}

		// After the deletion commits both tables must be consistently empty.
		require.Equal(t, 0, lifecycleClusterCount(t, name), "round %d: clusters row remains", round)
		require.Equal(t, 0, lifecycleClusterStateCount(t, name), "round %d: cluster_state row remains", round)
		pos := lifecycleClusterPos(client, base, name)
		require.Equal(t, http.StatusNotFound, pos.Status, "round %d: final pos must be 404", round)
	}

	t.Logf("race observed complete-position responses=%d, not-found responses=%d", sawComplete, sawNotFound)
	require.Empty(t, violations, "delete/pos race contract violations:\n%s", strings.Join(violations, "\n"))
	require.Greater(t, sawComplete+sawNotFound, 0)
}

// TestClusterLifecycleShutdownAtomicWrites covers requirement 4: while a burst
// of add/del requests is in flight the server is shut down gracefully. When
// Shutdown returns every tracked request has reached its transactional outcome;
// the database must show only complete records or no records at all -- never a
// half-written cluster/cluster_state pair.
func TestClusterLifecycleShutdownAtomicWrites(t *testing.T) {
	base := startLifecycleHTTPServer(t)
	// The server is shut down explicitly below; the cleanup is a no-op once
	// Shutdown has run (it tolerates a nil server).
	t.Cleanup(Shutdown)

	const (
		prefix = "lc_shut_"
		addN   = 40
		delN   = 20
	)
	lifecyclePurgePrefix(t, prefix)
	t.Cleanup(func() { lifecyclePurgePrefix(t, prefix) })

	client := &http.Client{Timeout: 30 * time.Second}

	// Seed deletion targets with a complete clusters + cluster_state view.
	for i := 0; i < delN; i++ {
		name := fmt.Sprintf("%sdel_%02d", prefix, i)
		_, err := state.GetDB().Exec(
			"INSERT INTO clusters(name, host, port, user, password, type) VALUES (?, ?, ?, ?, ?, ?)",
			name, "localhost", 3306, types.TestMySQLUser, types.TestMySQLPassword, "slave")
		require.NoError(t, err)
		_, err = state.GetDB().Exec(
			"INSERT INTO cluster_state(cluster, gtid, seqno) VALUES (?, ?, ?)",
			name, fmt.Sprintf("gtid-%d", i), int64(1000+i))
		require.NoError(t, err)
	}

	var wg sync.WaitGroup
	var outcomeMu sync.Mutex
	outcomes := make([]string, 0, addN+delN)
	recordOutcome := func(kind, name string, res lifecycleHTTPResult) {
		outcomeMu.Lock()
		defer outcomeMu.Unlock()
		if res.Err != nil {
			outcomes = append(outcomes, fmt.Sprintf("%s %s transport-error: %v", kind, name, res.Err))
		} else {
			outcomes = append(outcomes, fmt.Sprintf("%s %s status=%d", kind, name, res.Status))
		}
	}

	for i := 0; i < addN; i++ {
		name := fmt.Sprintf("%sadd_%02d", prefix, i)
		payload := lifecycleClusterAddPayload(name, "lc-shut-host", 3300+i, "lc_shut_user", "pw")
		wg.Add(1)
		go func() {
			defer wg.Done()
			recordOutcome("add", name, lifecyclePostJSON(client, base, "/cluster", payload))
		}()
	}
	for i := 0; i < delN; i++ {
		name := fmt.Sprintf("%sdel_%02d", prefix, i)
		payload := lifecycleClusterDelPayload(name)
		wg.Add(1)
		go func() {
			defer wg.Done()
			recordOutcome("del", name, lifecyclePostJSON(client, base, "/cluster", payload))
		}()
	}

	// Let the burst reach the server, then stop the service while requests are
	// still being processed. Shutdown waits for the in-flight /cluster handlers.
	time.Sleep(5 * time.Millisecond)
	Shutdown()
	wg.Wait()

	t.Logf("shutdown burst outcomes:\n%s", strings.Join(outcomes, "\n"))

	// The listener must be closed after Shutdown.
	hostPort := strings.TrimPrefix(base, "http://")
	dialer := net.Dialer{Timeout: 200 * time.Millisecond}
	conn, dialErr := dialer.DialContext(context.Background(), "tcp", hostPort)
	if dialErr == nil {
		_ = conn.Close()
		t.Fatalf("server port %s still accepts connections after Shutdown", hostPort)
	}

	// Every added cluster is either absent or a single complete, correct row.
	for i := 0; i < addN; i++ {
		name := fmt.Sprintf("%sadd_%02d", prefix, i)
		cnt := lifecycleClusterCount(t, name)
		require.LessOrEqualf(t, cnt, 1, "add %s produced %d cluster rows (half-write/duplicate)", name, cnt)
		if cnt == 1 {
			var host, user string
			var port int
			require.NoError(t, state.GetDB().QueryRow(
				"SELECT host, port, user FROM clusters WHERE name=?", name).Scan(&host, &port, &user))
			require.Equal(t, "lc-shut-host", host)
			require.Equal(t, 3300+i, port)
			require.Equal(t, "lc_shut_user", user)
		}
	}

	// Every deletion target must show a coherent atomic outcome: the clusters
	// row and the cluster_state row are either both present with the original
	// complete position or both gone.
	for i := 0; i < delN; i++ {
		name := fmt.Sprintf("%sdel_%02d", prefix, i)
		clusterCnt := lifecycleClusterCount(t, name)
		stateCnt := lifecycleClusterStateCount(t, name)
		require.Equalf(t, clusterCnt, stateCnt,
			"non-atomic delete view for %s: clusters=%d cluster_state=%d", name, clusterCnt, stateCnt)
		if clusterCnt == 1 {
			var gtid string
			var seqno int64
			require.NoError(t, state.GetDB().QueryRow(
				"SELECT gtid, seqno FROM cluster_state WHERE cluster=?", name).Scan(&gtid, &seqno))
			require.Equal(t, fmt.Sprintf("gtid-%d", i), gtid)
			require.Equal(t, int64(1000+i), seqno)
		}
	}
}
