package recover

import (
	"fmt"
	"os"
	"testing"

	"github.com/outelier/outgit/internal/testgit"
)

func TestMain(m *testing.M) {
	if err := testgit.IsolateHookEnvironment(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}
