//go:build !unix

package hooks

import "os"

func terminateHelper() {
	os.Exit(1)
}
