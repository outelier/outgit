//go:build unix

package main

import (
	"os"
	"syscall"
)

func terminateWithSignal() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
}
