package app

import (
	"fmt"
	"os"
	"testing"

	"github.com/outelier/outgit/internal/testgit"
)

func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == pathLimitedHelperArg {
		os.Exit(runPathLimitedHelper(os.Args[2], os.Args[3:]))
	}
	if err := testgit.IsolateHookEnvironment(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}
