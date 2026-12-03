package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	trdredis "github.com/pojol/braid/3rd/redis"
	"github.com/pojol/braid/core"
	"github.com/pojol/braid/core/addressbook"
	"github.com/pojol/braid/core/node"
	"github.com/pojol/braid/def"
	"github.com/pojol/braid/router/msg"
	"github.com/pojol/braid/tests/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildShutdownNode builds a node that listens on its own free port so another
// node can route into it remotely. Only actors of the given ids are registered
// (the default loader assignment is skipped).
func buildShutdownNode(t *testing.T, id string, loader core.IActorLoader, factory core.IActorFactory, opts ...core.NodeOption) core.INode {
	t.Helper()

	port, err := getFreePort()
	require.NoError(t, err)

	base := []core.NodeOption{
		core.NodeWithID(id),
		core.NodeWithPort(port),
		core.NodeWithIP("127.0.0.1"),
		core.NodeWithLoader(loader),
		core.NodeWithFactory(factory),
	}
	nod := node.BuildProcessWithOption(append(base, opts...)...)
	return nod
}

func TestGracefulShutdownRejectsNewRemoteCalls(t *testing.T) {
	atomic.StoreInt64(&mock.SlowCallStartedCount, 0)
	atomic.StoreInt64(&mock.SlowCallCompletedCount, 0)

	servingFactory := mock.BuildActorFactory()
	servingLoader := mock.BuildDefaultActorLoader(servingFactory)

	serverNod := buildShutdownNode(t, "shutdown-server-1", servingLoader, servingFactory,
		core.NodeWithDrainTimeout(3*time.Second))

	_, err := serverNod.System().Loader("mockb").WithID("mockb").Register(context.TODO())
	require.NoError(t, err)

	serverNod.Init()

	// A caller node (no listening port) that routes into the server via the
	// address book.
	callerFactory := mock.BuildActorFactory()
	callerLoader := mock.BuildDefaultActorLoader(callerFactory)
	callerNod := node.BuildProcessWithOption(
		core.NodeWithID("shutdown-caller-1"),
		core.NodeWithLoader(callerLoader),
		core.NodeWithFactory(callerFactory),
	)
	callerNod.Init()

	defer func() {
		var wg sync.WaitGroup
		callerNod.System().Exit(&wg)
		wg.Wait()
	}()

	// Warm the path once: a normal remote Call must succeed before shutdown.
	m := msg.NewBuilder(context.TODO()).
		WithReqCustomFields(msg.Attr{Key: "calculateVal", Value: 2}).
		Build()
	require.NoError(t, callerNod.System().Call("mockb", "mockb", "clac", m))
	assert.Equal(t, 4, msg.GetResCustomField[int](m, "calculateVal"))

	// Start an in-flight slow call (2s) that entered while the node was
	// running. It must be allowed to finish during the drain window.
	slow := msg.NewBuilder(context.TODO()).
		WithReqCustomFields(msg.Attr{Key: "delay_ms", Value: int64(2000)}).
		Build()
	errCh := make(chan error, 1)
	go func() {
		errCh <- callerNod.System().Call("mockb", "mockb", "slow", slow)
	}()

	// Give the slow call time to be accepted and start executing.
	deadline := time.After(2 * time.Second)
	for atomic.LoadInt64(&mock.SlowCallStartedCount) == 0 {
		select {
		case <-deadline:
			t.Fatalf("slow call never started on the server")
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Trigger graceful shutdown while the slow call is still in flight.
	var exitWg sync.WaitGroup
	shutdownDone := make(chan struct{})
	go func() {
		serverNod.System().Exit(&exitWg)
		exitWg.Wait()
		close(shutdownDone)
	}()

	// Wait for the node to enter the exiting state.
	for serverNod.System().State() != core.NodeStateExiting {
		select {
		case <-shutdownDone:
			t.Fatalf("node exited before entering the exiting state")
		case <-time.After(5 * time.Millisecond):
		}
	}

	// Every remote call that arrives while the node is still in the exiting
	// state must be rejected with the recognizable ErrNodeExiting; once the
	// node has fully exited the record is gone and the call fails because the
	// actor no longer exists. Neither outcome may be a silent success or a bare
	// transport error.
	exiting, gone := 0, 0
	for i := 0; i < 200; i++ {
		req := msg.NewBuilder(context.TODO()).Build()
		err := callerNod.System().Call("mockb", "mockb", "clac", req)
		if err == nil {
			// Only possible for a call that raced in before the state flip.
			require.NotEqual(t, core.NodeStateExiting, serverNod.System().State(),
				"exiting node let a new remote call succeed")
			continue
		}

		switch {
		case errors.Is(err, core.ErrNodeExiting):
			require.Equal(t, core.NodeStateExiting, serverNod.System().State(),
				"ErrNodeExiting returned while the node was not in the exiting state")
			exiting++
		case errors.Is(err, addressbook.ErrUnknownActor):
			// The node finished shutting down and removed its address book
			// record; the actor is gone, which is exactly the intended end state.
			gone++
		default:
			t.Fatalf("unexpected call error: %v", err)
		}
	}
	require.Greater(t, exiting, 0, "exiting node never returned ErrNodeExiting")
	t.Logf("rejections during drain: %d ErrNodeExiting, %d already-gone", exiting, gone)

	// The in-flight slow call must complete successfully.
	select {
	case err := <-errCh:
		assert.NoError(t, err, "in-flight call should have completed during the drain")
		assert.Equal(t, "done", msg.GetResCustomField[string](slow, "slow"))
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call did not complete during the drain window")
	}

	// The shutdown must finish on its own, without needing the drain timeout.
	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not finish after the in-flight call completed")
	}

	assert.Equal(t, core.NodeStateExited, serverNod.System().State())
	assert.False(t, serverNod.System().Status().DrainTimedOut,
		"shutdown hit the drain deadline although every in-flight call finished")

	// The address book must no longer point at the closed node.
	assertNodeGoneFromAddressBook(t, "shutdown-server-1", "mockb")
}

func TestGracefulShutdownDrainTimeout(t *testing.T) {
	atomic.StoreInt64(&mock.SlowCallStartedCount, 0)
	atomic.StoreInt64(&mock.SlowCallCompletedCount, 0)

	servingFactory := mock.BuildActorFactory()
	servingLoader := mock.BuildDefaultActorLoader(servingFactory)

	const drain = 500 * time.Millisecond
	serverNod := buildShutdownNode(t, "shutdown-server-2", servingLoader, servingFactory,
		core.NodeWithDrainTimeout(drain))
	serverNod.Init()

	_, err := serverNod.System().Loader("mockb").WithID("mockb").Register(context.TODO())
	require.NoError(t, err)

	callerFactory := mock.BuildActorFactory()
	callerLoader := mock.BuildDefaultActorLoader(callerFactory)
	callerNod := node.BuildProcessWithOption(
		core.NodeWithID("shutdown-caller-2"),
		core.NodeWithLoader(callerLoader),
		core.NodeWithFactory(callerFactory),
	)
	callerNod.Init()

	defer func() {
		var wg sync.WaitGroup
		callerNod.System().Exit(&wg)
		wg.Wait()
	}()

	// A call that outlives the drain window: 3s of work against a 500ms
	// budget.
	slow := msg.NewBuilder(context.TODO()).
		WithReqCustomFields(msg.Attr{Key: "delay_ms", Value: int64(3000)}).
		Build()
	errCh := make(chan error, 1)
	go func() {
		errCh <- callerNod.System().Call("mockb", "mockb", "slow", slow)
	}()

	deadline := time.After(2 * time.Second)
	for atomic.LoadInt64(&mock.SlowCallStartedCount) == 0 {
		select {
		case <-deadline:
			t.Fatalf("slow call never started on the server")
		case <-time.After(10 * time.Millisecond):
		}
	}

	var exitWg sync.WaitGroup
	shutdownStartedAt := time.Now()
	shutdownDone := make(chan struct{})
	go func() {
		serverNod.System().Exit(&exitWg)
		exitWg.Wait()
		close(shutdownDone)
	}()

	// The in-flight caller must fail with the drain-timeout error, not hang.
	select {
	case err := <-errCh:
		require.Error(t, err)
		require.True(t, errors.Is(err, core.ErrNodeDrainTimeout),
			"expected ErrNodeDrainTimeout, got: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call hung past the drain timeout")
	}

	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not finish after the drain timeout")
	}

	status := serverNod.System().Status()
	assert.True(t, status.DrainTimedOut, "status should report the drain timeout")
	assert.Equal(t, core.NodeStateExited, status.State)
	assert.False(t, status.AddressBookCleanPending, "address book cleanup should have succeeded")
	assert.Less(t, int64(time.Since(shutdownStartedAt)), int64(5*time.Second),
		"shutdown should not wait for the whole slow call after the drain timeout")

	assertNodeGoneFromAddressBook(t, "shutdown-server-2", "mockb")
}

func TestGracefulShutdownConcurrentExitAndCalls(t *testing.T) {
	atomic.StoreInt64(&mock.SlowCallStartedCount, 0)
	atomic.StoreInt64(&mock.SlowCallCompletedCount, 0)

	servingFactory := mock.BuildActorFactory()
	servingLoader := mock.BuildDefaultActorLoader(servingFactory)

	serverNod := buildShutdownNode(t, "shutdown-server-3", servingLoader, servingFactory,
		core.NodeWithDrainTimeout(2*time.Second))
	serverNod.Init()

	_, err := serverNod.System().Loader("mockb").WithID("mockb").Register(context.TODO())
	require.NoError(t, err)

	callerFactory := mock.BuildActorFactory()
	callerLoader := mock.BuildDefaultActorLoader(callerFactory)
	callerNod := node.BuildProcessWithOption(
		core.NodeWithID("shutdown-caller-3"),
		core.NodeWithLoader(callerLoader),
		core.NodeWithFactory(callerFactory),
	)
	callerNod.Init()

	defer func() {
		var wg sync.WaitGroup
		callerNod.System().Exit(&wg)
		wg.Wait()
	}()

	// Hold one slow call in flight so the exiting window stays open for the
	// whole burst below. This makes the test about "exit signal and new remote
	// calls arrive together", not about calls racing the final teardown.
	hold := msg.NewBuilder(context.TODO()).
		WithReqCustomFields(msg.Attr{Key: "delay_ms", Value: int64(1500)}).
		Build()
	holdDone := make(chan error, 1)
	go func() {
		holdDone <- callerNod.System().Call("mockb", "mockb", "slow", hold)
	}()
	deadline := time.After(2 * time.Second)
	for atomic.LoadInt64(&mock.SlowCallStartedCount) == 0 {
		select {
		case <-deadline:
			t.Fatalf("hold call never started on the server")
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Fire the exit signal and a burst of remote calls at the same instant.
	// Each call must produce exactly one result: success or ErrNodeExiting -
	// never "neither returned" (a hang).
	const n = 50
	var wg sync.WaitGroup
	wg.Add(n)
	errs := make([]error, n)
	go func() {
		var exitWg sync.WaitGroup
		serverNod.System().Exit(&exitWg)
		exitWg.Wait()
	}()

	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			m := msg.NewBuilder(context.TODO()).Build()
			errs[i] = callerNod.System().Call("mockb", "mockb", "clac", m)
		}(i)
	}

	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()

	select {
	case <-allDone:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent calls hung: some call returned neither success nor an exit error")
	}

	// The hold call must still finish cleanly as well.
	select {
	case err := <-holdDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight hold call hung")
	}

	succ, exiting := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			succ++
		case errors.Is(err, core.ErrNodeExiting):
			exiting++
		default:
			t.Fatalf("unexpected call error: %v", err)
		}
	}
	t.Logf("concurrent exit/call result: %d succeeded, %d rejected with ErrNodeExiting", succ, exiting)
	require.Equal(t, n, succ+exiting)
}

func TestActorRejectedMessageDoesNotLeakWaitCount(t *testing.T) {
	// Directly exercise the wait-count invariant: a message rejected by a
	// closed actor must not increment the caller's wait group, otherwise a
	// caller that waited on that group would block forever.
	actorFactory := mock.BuildActorFactory()
	actorLoader := mock.BuildDefaultActorLoader(actorFactory)

	nod := node.BuildProcessWithOption(
		core.NodeWithID("shutdown-waitcount-1"),
		core.NodeWithLoader(actorLoader),
		core.NodeWithFactory(actorFactory),
	)
	nod.Init()

	act, err := nod.System().Loader("mockb").WithID("mockb").Register(context.TODO())
	require.NoError(t, err)

	// Close the actor, then keep sending to it. Each rejected send must fail
	// and must leave the wrapper's wait count at zero.
	var wg sync.WaitGroup
	nod.System().Exit(&wg)
	wg.Wait()

	for i := 0; i < 20; i++ {
		m := msg.NewBuilder(context.TODO()).Build()
		err := act.Received(m)
		require.Error(t, err, "a closed actor must reject messages")
		require.True(t, errors.Is(err, core.ErrActorClosed), "expected ErrActorClosed, got %v", err)
		require.Equal(t, int32(0), m.GetWg().Count(),
			"rejected message must not leave a pending wait count")
	}

	// A wait on the (untouched) group must return immediately.
	done := make(chan struct{})
	go func() {
		m := msg.NewBuilder(context.TODO()).Build()
		m.GetWg().Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waiting on a group that should be empty blocked forever")
	}
}

func TestGracefulShutdownCleanupIsRetryable(t *testing.T) {
	// A node with no listening port and no actors still owns a node entry in
	// the address book once it registers anything. Register one actor, then
	// verify cleanup removes it, and that a second cleanup call is harmless.
	fac := mock.BuildActorFactory()
	load := mock.BuildDefaultActorLoader(fac)
	nod := node.BuildProcessWithOption(
		core.NodeWithID("shutdown-server-4"),
		core.NodeWithLoader(load),
		core.NodeWithFactory(fac),
	)
	nod.Init()

	_, err := nod.System().Loader("mockb").WithID("mockb").Register(context.TODO())
	require.NoError(t, err)

	requireNoAddressBookRecord(t, "mockb", "shutdown-server-4")

	var wg sync.WaitGroup
	nod.System().Exit(&wg)
	wg.Wait()

	assert.Equal(t, core.NodeStateExited, nod.System().State())
	assert.False(t, nod.System().Status().AddressBookCleanPending)
	assertNodeGoneFromAddressBook(t, "shutdown-server-4", "mockb")

	// Retry path must be safe to invoke after a successful cleanup.
	require.NoError(t, nod.System().CleanupAddressBook(context.TODO()))
}

// ---- address book assertions ----

func requireNoAddressBookRecord(t *testing.T, actorID, nodeID string) {
	t.Helper()
	raw, err := trdredis.HGet(context.TODO(), def.RedisAddressbookIDField, actorID).Result()
	require.NoError(t, err)
	var info core.AddressInfo
	require.NoError(t, json.Unmarshal([]byte(raw), &info))
	require.Equal(t, nodeID, info.Node)
}

func assertNodeGoneFromAddressBook(t *testing.T, nodeID, actorType string) {
	t.Helper()

	ctx := context.TODO()

	// No per-id record may remain.
	raw, err := trdredis.HGet(ctx, def.RedisAddressbookIDField, actorType).Result()
	if err == nil {
		var info core.AddressInfo
		require.NoError(t, json.Unmarshal([]byte(raw), &info))
		assert.NotEqual(t, nodeID, info.Node, "address book still routes id %v to closed node %v", actorType, nodeID)
	}

	// No per-type set member may point at the node either.
	members, err := trdredis.SMembers(ctx, fmt.Sprintf(def.RedisAddressbookTyField+"%s", actorType)).Result()
	require.NoError(t, err)
	for _, m := range members {
		var info core.AddressInfo
		require.NoError(t, json.Unmarshal([]byte(m), &info))
		assert.NotEqual(t, nodeID, info.Node, "address book type set still points at closed node %v", nodeID)
	}

	// The node record and its weight key must be gone.
	nodeInfo, err := trdredis.HGet(ctx, def.RedisAddressbookNodesField, nodeID).Result()
	if err == nil {
		assert.Empty(t, nodeInfo, "node entry still present for closed node %v", nodeID)
	}
	exists, err := trdredis.Exists(ctx, makeNodeKey(nodeID)).Result()
	require.NoError(t, err)
	assert.Equal(t, int64(0), exists, "node weight key still present for closed node %v", nodeID)
}
