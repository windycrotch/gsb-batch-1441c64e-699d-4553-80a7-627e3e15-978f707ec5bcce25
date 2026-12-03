//go:build windows

// process_signal_windows.go implements graceful termination of child processes
// on Windows. os.Process.Signal(os.Interrupt) is not implemented by the Go
// runtime on Windows (it returns EWINDOWS), so instances are spawned in their
// own process group (CREATE_NEW_PROCESS_GROUP) and stopped by delivering a
// CTRL_BREAK_EVENT to that group. The Go runtime maps CTRL_BREAK to SIGINT,
// which nodepass client/server/master processes handle via
// signal.NotifyContext for graceful shutdown. If the event cannot be
// delivered (e.g. the master has no attached console), StopInstance falls
// back to waiting the GracefulTimeout window and then TerminateProcess.
package master

import (
	"os/exec"
	"syscall"
)

// createNewProcessGroup is the Windows creation flag that starts the child in a
// new process group whose leader PID equals the child PID. CTRL_C_EVENT is
// disabled for such groups, but CTRL_BREAK_EVENT can be sent explicitly.
const createNewProcessGroup = 0x00000200 // syscall.CREATE_NEW_PROCESS_GROUP

// configureChildProcess places the instance child in its own process group so
// that a console control event can be targeted at it without signalling other
// processes sharing the master's console.
func configureChildProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNewProcessGroup,
	}
}

// sendGracefulSignal delivers CTRL_BREAK_EVENT to the child's process group.
// Returns nil when the event was generated successfully; the child is expected
// to begin graceful shutdown. The caller still waits for exit and escalates to
// Process.Kill after GracefulTimeout.
func sendGracefulSignal(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}

	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GenerateConsoleCtrlEvent")

	// CTRL_BREAK_EVENT = 1; dwProcessGroupId is the group leader PID, which is
	// the child PID because the child was created with CREATE_NEW_PROCESS_GROUP.
	r1, _, err := proc.Call(uintptr(1) /* CTRL_BREAK_EVENT */, uintptr(cmd.Process.Pid))
	if r1 == 0 {
		// A zero return means failure; err carries the Windows error. A child
		// that already exited yields ERROR_INVALID_PARAMETER here, which is
		// harmless because the exit wait returns immediately.
		if err != nil {
			return err
		}
		return syscall.EINVAL
	}
	return nil
}
