//go:build unix

package hooks

import (
	"os"
	"syscall"
)

func terminateHelper() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
}
