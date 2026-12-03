//go:build !windows

package main

import (
	"os/exec"
	"syscall"
	"testing"
)

// acceptanceSysProcAttr returns nil on Unix; the child inherits the test's
// process group and we signal it directly by PID.
func acceptanceSysProcAttr() *syscall.SysProcAttr {
	return nil
}

// sendAcceptanceSignal delivers SIGTERM, which the standalone command maps to
// its graceful shutdown path.
func sendAcceptanceSignal(_ *testing.T, cmd *exec.Cmd) error {
	return cmd.Process.Signal(syscall.SIGTERM)
}
