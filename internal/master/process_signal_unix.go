//go:build !windows

// process_signal_unix.go implements graceful termination of child processes on
// Unix-like systems: a direct SIGTERM to the child process, followed (by the
// caller) by SIGKILL if the GracefulTimeout deadline expires. It also configures
// the child's process attributes with sensible defaults.
package master

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// configureChildProcess applies platform-specific process attributes to a
// spawned instance command. On Unix the child is signalled directly by PID,
// so no process-group setup is required.
func configureChildProcess(cmd *exec.Cmd) {
	// Keep the default process group: StopInstance signals the exact child PID
	// that exec started, which is the nodepass instance process itself.
	cmd.SysProcAttr = &syscall.SysProcAttr{}
}

// sendGracefulSignal requests graceful shutdown of the child process by
// sending SIGTERM. The caller is responsible for waiting for exit and for
// escalating to Kill after GracefulTimeout. A process that has already exited
// is treated as success.
func sendGracefulSignal(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	return nil
}
