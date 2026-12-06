//go:build windows

package app

import "syscall"

// stdinIsTerminal reports whether fd is a console. GetConsoleMode fails for
// pipes, files, and the NUL device, which are not terminals.
func stdinIsTerminal(fd uintptr) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(fd), &mode) == nil
}
