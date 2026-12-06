package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestCIWorkflowUsesStableMajorWorkflowAliasAndExactCoreModulePin(t *testing.T) {
	root := filepath.Join("..", "..")
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	const ref = "outelier/core/.github/workflows/reusable-go-ci.yml@v0"
	uses := regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*(\S+)[ \t]*$`)
	matches := uses.FindAllStringSubmatch(read(".github/workflows/ci.yml"), -1)
	if len(matches) != 1 || matches[0][1] != ref {
		t.Fatalf("caller uses = %v, want one job-level %s", matches, ref)
	}
	ci := read(".github/workflows/ci.yml")
	for _, line := range []string{`go-version: "1.27.4"`, "core-ref: v0.1.0", "contents: read"} {
		if !strings.Contains(ci, line) {
			t.Errorf("caller is missing %q", line)
		}
	}
	major := regexp.MustCompile(`@v(0|[1-9][0-9]*)$`)
	for _, match := range uses.FindAllStringSubmatch(read(".github/workflows/check-commits.yml"), -1) {
		if !major.MatchString(match[1]) {
			t.Errorf("action does not use a stable major: %s", match[1])
		}
	}
	for _, file := range []string{".github/workflows/publish.yaml", "go.work"} {
		if _, err := os.Stat(filepath.Join(root, file)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("expected %s absent, stat error = %v", file, err)
		}
	}
	mod := read("go.mod")
	if !regexp.MustCompile(`(?m)^(?:require[ \t]+|[ \t]+)github\.com/outelier/core[ \t]+v0\.1\.0[ \t]*$`).MatchString(mod) || regexp.MustCompile(`(?m)^\s*replace\b`).MatchString(mod) {
		t.Fatalf("go.mod must pin github.com/outelier/core v0.1.0 without replace: %s", mod)
	}
}
