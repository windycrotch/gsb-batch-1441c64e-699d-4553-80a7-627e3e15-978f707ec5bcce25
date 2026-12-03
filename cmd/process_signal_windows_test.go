//go:build windows

package main

import (
	"os/exec"
	"syscall"
	"testing"
)

const createNewProcessGroup = 0x00000200

// acceptanceSysProcAttr puts the child in its own process group so a console
// control event can be addressed to it by PID.
func acceptanceSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}

// sendAcceptanceSignal delivers CTRL_BREAK_EVENT to the child's process group.
// The Go runtime maps CTRL_BREAK to SIGINT, which the standalone command
// handles with the same graceful shutdown sequence as SIGTERM. When the test
// process has no attached console the call fails and the caller skips the
// process-level check; the in-process supervisor tests cover the same chain.
func sendAcceptanceSignal(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()

	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	generateConsoleCtrlEvent := kernel32.NewProc("GenerateConsoleCtrlEvent")

	const ctrlBreakEvent = 1
	r1, _, callErr := generateConsoleCtrlEvent.Call(
		uintptr(ctrlBreakEvent),
		uintptr(cmd.Process.Pid),
	)
	if r1 == 0 {
		return callErr
	}
	return nil
}
