package controller

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// stopTestEnvProcesses stops the envtest control plane processes in a way that
// works on Windows. controller-runtime's envtest shutdown sends SIGTERM, which
// Windows does not support, so on Windows the processes are terminated by
// executable path (restricted to the envtest asset directory to avoid touching
// an unrelated cluster on the developer's machine). It blocks until the
// processes are gone so the subsequent envtest Stop() observes them as exited.
// On other platforms this is a no-op: envtest's own graceful shutdown is used.
func stopTestEnvProcesses(assetsDir string) {
	if runtime.GOOS != "windows" || assetsDir == "" {
		return
	}
	assets := strings.ReplaceAll(assetsDir, "'", "''")
	kill := fmt.Sprintf(`$assets = '%s'
Get-CimInstance Win32_Process -Filter "name='kube-apiserver.exe' OR name='etcd.exe'" |
  Where-Object { $_.ExecutablePath -and $_.ExecutablePath.StartsWith($assets) } |
  ForEach-Object { try { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue } catch {} }`, assets)

	if err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", kill).Run(); err != nil {
		return
	}

	// Wait for the terminations to complete; otherwise envtest's Stop() may
	// still attempt SIGTERM on a process that has not fully exited.
	remaining := fmt.Sprintf(`$assets = '%s'
@(Get-CimInstance Win32_Process -Filter "name='kube-apiserver.exe' OR name='etcd.exe'" |
  Where-Object { $_.ExecutablePath -and $_.ExecutablePath.StartsWith($assets) }).Count`, assets)

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", remaining).Output()
		if err != nil {
			return
		}
		if strings.TrimSpace(string(out)) == "0" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}
