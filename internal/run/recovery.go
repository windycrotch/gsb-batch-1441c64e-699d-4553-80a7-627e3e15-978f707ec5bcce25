// Copyright 2026 Benjamin Touchard (Kolapsis)
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

// recoveryGate coordinates the finalization of runs a Palier process left
// running. A whole Recover pass is serialized, each interrupted run is claimed
// once through a per-run lock and a status re-check, and every stack touched by
// a pass stays excluded from Begin until the pass — the cleanup sweep included —
// is over.
//
// The interrupted run keeps status running until its outcome is recorded by
// finish. That is what keeps Begin's conditional insert (one running row per
// stack) rejecting new runs for the whole recovery; the in-process gate makes
// the same boundary explicit inside one Engine and survives repeated or
// concurrent triggers of Recover.
type recoveryGate struct {
	call    sync.Mutex            // serializes whole Recover passes
	runMu   sync.Mutex            // guards runs
	runs    map[int64]*sync.Mutex // one rollback lock per run id
	stackMu sync.Mutex            // guards stacks
	stacks  map[string]struct{}   // stacks with a recovery pass in flight
}

func (e *Engine) recoveryGate() *recoveryGate {
	e.gateMu.Lock()
	defer e.gateMu.Unlock()
	if e.recGate == nil {
		e.recGate = &recoveryGate{
			runs:   map[int64]*sync.Mutex{},
			stacks: map[string]struct{}{},
		}
	}
	return e.recGate
}

// recoveryActive reports whether a recovery pass is currently handling stack.
func (e *Engine) recoveryActive(stack string) bool {
	g := e.recoveryGate()
	g.stackMu.Lock()
	defer g.stackMu.Unlock()
	_, ok := g.stacks[stack]
	return ok
}

// pendingRun is a run left in status running by a Palier process that exited
// mid-step.
type pendingRun struct {
	id         int64
	stack      string
	modified   bool
	checkpoint string
}

// Recover gives every run a stopped Palier left running a deterministic ending
// after a restart: a run that never entered the modification phase is abandoned
// with the reason recorded; a run that modified the stack is rolled back from
// its saved checkpoint, ending rolled_back on success or failed (scene kept) on
// rollback failure; a checkpoint that cannot be parsed ends failed with the
// parse reason instead of being dropped. The volume-copy sweep runs once after
// the pass. Repeated or concurrent calls converge: each run is finalized at
// most once and no stack accepts a new run before the pass releases it.
func (e *Engine) Recover(ctx context.Context) error {
	g := e.recoveryGate()
	g.call.Lock()
	defer g.call.Unlock()

	rows, err := e.DB.QueryContext(ctx, `SELECT id, stack, modified, checkpoint FROM runs WHERE status = ? ORDER BY id`, Running)
	if err != nil {
		return err
	}
	var list []pendingRun
	for rows.Next() {
		var p pendingRun
		if err := rows.Scan(&p.id, &p.stack, &p.modified, &p.checkpoint); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Hold the per-stack exclusion for the entire pass, including the sweep
	// that runs just before the markers are released (defers run LIFO).
	g.stackMu.Lock()
	for _, p := range list {
		g.stacks[p.stack] = struct{}{}
	}
	g.stackMu.Unlock()
	defer func() {
		g.stackMu.Lock()
		for _, p := range list {
			delete(g.stacks, p.stack)
		}
		g.stackMu.Unlock()
	}()

	// Remove the leftover copies of runs now ended; failed and still-running
	// runs keep their copies.
	defer e.sweep(ctx)

	for _, p := range list {
		e.recoverRun(ctx, p)
	}
	return nil
}

// RecoverRun finalizes one interrupted run by id. It is the per-run entry
// point used by Recover and is safe to trigger repeatedly for the same run: a
// run already in a terminal status is left untouched and its rollback side
// effects happen at most once.
func (e *Engine) RecoverRun(ctx context.Context, id int64) error {
	var p pendingRun
	if err := e.DB.QueryRowContext(ctx,
		`SELECT id, stack, modified, checkpoint FROM runs WHERE id = ?`, id).
		Scan(&p.id, &p.stack, &p.modified, &p.checkpoint); err != nil {
		return err
	}
	g := e.recoveryGate()
	g.stackMu.Lock()
	g.stacks[p.stack] = struct{}{}
	g.stackMu.Unlock()
	defer func() {
		g.stackMu.Lock()
		delete(g.stacks, p.stack)
		g.stackMu.Unlock()
	}()
	e.recoverRun(ctx, p)
	return nil
}

// recoverRun finalizes one pending run exactly once within this Engine. The
// per-run lock serializes triggers that both listed the row, and re-reading the
// status lets a later trigger observe the outcome an earlier one recorded
// instead of rolling the stack back a second time.
func (e *Engine) recoverRun(ctx context.Context, p pendingRun) {
	g := e.recoveryGate()
	g.runMu.Lock()
	mu := g.runs[p.id]
	if mu == nil {
		mu = &sync.Mutex{}
		g.runs[p.id] = mu
	}
	g.runMu.Unlock()
	mu.Lock()
	defer mu.Unlock()

	var status string
	if err := e.DB.QueryRowContext(ctx, `SELECT status FROM runs WHERE id = ?`, p.id).Scan(&status); err != nil {
		slog.Error("recovery: cannot read the run status", "run", p.id, "err", err)
		return
	}
	if status != Running {
		return
	}

	cause := errors.New("Palier stopped during the run")
	if !p.modified {
		// The checkpoint was saved but modified is set only after the backup
		// phase, immediately before the stack is first changed: the stack is
		// untouched, so there is nothing to roll back.
		e.event(p.id, "recovery at startup: no changes made")
		e.finish(p.id, Abandoned, fmt.Errorf("%s before the run modified the stack", cause))
		return
	}

	var cp Checkpoint
	if err := json.Unmarshal([]byte(p.checkpoint), &cp); err != nil {
		// Never silently drop an unreadable restore point: the run ends failed
		// with the parse reason so a person can inspect the database and the
		// scene instead of the run staying running forever.
		e.event(p.id, "recovery at startup: checkpoint cannot be parsed: %v", err)
		e.finish(p.id, Failed, fmt.Errorf("%s; unreadable checkpoint: %w", cause, err))
		return
	}
	e.event(p.id, "recovery at startup: the stack had been modified")
	// rollback records rolled_back when restore and verification pass, and
	// failed (scene and copy volumes kept) otherwise.
	e.rollback(ctx, p.id, &cp, cause)
}
