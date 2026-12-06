package app

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

const pathLimitedHelperArg = "outgit-path-limited-helper"

// The installed Git wrappers still run normally; only the configured fixture
// commands re-execute the native test binary so they do not need sh on PATH.
func runPathLimitedHelper(mode string, files []string) int {
	if mode == "reject" {
		fmt.Fprintln(os.Stderr, "rejected-message")
		return 7
	}
	if len(files) == 0 {
		return 2
	}
	content := "formatted\n"
	if mode == "format-observed" {
		observed := os.Getenv("GIT_INDEX_FILE") + "\n" + strings.Join(files, "\n") + "\n"
		if err := os.WriteFile("hook-observed", []byte(observed), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		content = "formatted a\n"
	}
	if err := os.WriteFile(files[0], []byte(content), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func pathLimitedHelperCommand(t *testing.T, mode string, args ...string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{executable, pathLimitedHelperArg, mode}, args...)
	encoded, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
