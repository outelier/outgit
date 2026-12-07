//go:build unix

package hooks

import (
	"os"
	"syscall"
)

// processExitCode maps a signal-terminated child to the shell/Git convention
// while leaving ordinary exit codes intact. On Unix, os reports a child's
// system status as a syscall.WaitStatus.
func processExitCode(state *os.ProcessState) int {
	status := state.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return state.ExitCode()
}
