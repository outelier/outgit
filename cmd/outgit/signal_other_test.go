//go:build !unix

package main

import "os"

func terminateWithSignal() {
	os.Exit(1)
}
