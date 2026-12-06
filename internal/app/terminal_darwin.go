//go:build darwin

package app

import (
	"syscall"
	"unsafe"
)

// stdinIsTerminal reports whether fd is a terminal by querying termios.
// Character devices such as /dev/null are not terminals.
func stdinIsTerminal(fd uintptr) bool {
	var termios syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, syscall.TIOCGETA, uintptr(unsafe.Pointer(&termios)), 0, 0, 0)
	return errno == 0
}
