//go:build !unix

package hooks

import "os"

// processExitCode keeps the native exit status, including Windows termination
// codes, without POSIX signal arithmetic.
func processExitCode(state *os.ProcessState) int {
	return state.ExitCode()
}
