package testgit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func unsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// TestInitConfiguresRepositoryLocalIdentity covers fixtures that commit: an
// empty ambient Git configuration, as on a fresh CI runner, must not leave the
// repository unable to record the fixture's own commits.
func TestInitConfiguresRepositoryLocalIdentity(t *testing.T) {
	dir := t.TempDir()
	if err := Init(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(filepath.Join(dir, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{fixtureIdentityName, fixtureIdentityEmail} {
		if !strings.Contains(string(config), want) {
			t.Fatalf("repository config lacks %q, want the fixture identity stored locally", want)
		}
	}

	empty := filepath.Join(t.TempDir(), "empty.gitconfig")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	commit := exec.Command("git", "-C", dir, "commit", "--allow-empty", "-m", "base")
	commit.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+empty, "GIT_CONFIG_SYSTEM="+empty)
	if out, err := commit.CombinedOutput(); err != nil {
		t.Fatalf("commit without ambient identity: %v\n%s", err, out)
	}
}

func TestInitReportsGitFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Init(t.Context(), file); err == nil {
		t.Fatal("initialized a repository at a regular file")
	}
}

func TestIsolateHookEnvironmentNoopOutsideHook(t *testing.T) {
	unsetEnv(t, hookMarkerEnv)
	unsetEnv(t, isolatedEnv)
	t.Setenv("GIT_INDEX_FILE", "/disposable/ignored-index")

	if err := IsolateHookEnvironment(); err != nil {
		t.Fatalf("IsolateHookEnvironment: %v", err)
	}
	if got := os.Getenv("GIT_INDEX_FILE"); got != "/disposable/ignored-index" {
		t.Fatalf("GIT_INDEX_FILE = %q, want it preserved outside the hook", got)
	}
	if _, ok := os.LookupEnv(isolatedEnv); ok {
		t.Fatal("isolated marker set outside the hook")
	}
}

func TestIsolateHookEnvironmentNoopForFixtureReexec(t *testing.T) {

	t.Setenv(hookMarkerEnv, "1")
	t.Setenv(isolatedEnv, "1")
	t.Setenv("GIT_INDEX_FILE", "/disposable/fixture-index")

	if err := IsolateHookEnvironment(); err != nil {
		t.Fatalf("IsolateHookEnvironment: %v", err)
	}
	if got := os.Getenv("GIT_INDEX_FILE"); got != "/disposable/fixture-index" {
		t.Fatalf("GIT_INDEX_FILE = %q, want fixture value preserved", got)
	}
	if got := os.Getenv(hookMarkerEnv); got != "1" {
		t.Fatalf("%s = %q, want fixture value preserved", hookMarkerEnv, got)
	}
}

func TestIsolateHookEnvironmentClearsLocalVariables(t *testing.T) {
	unsetEnv(t, isolatedEnv)
	t.Setenv(hookMarkerEnv, "1")
	t.Setenv("GIT_INDEX_FILE", "/disposable/next-index.lock")
	t.Setenv("GIT_DIR", "/disposable/repo/.git")
	t.Setenv("GIT_WORK_TREE", "/disposable/repo")

	if err := IsolateHookEnvironment(); err != nil {
		t.Fatalf("IsolateHookEnvironment: %v", err)
	}
	for _, name := range []string{"GIT_INDEX_FILE", "GIT_DIR", "GIT_WORK_TREE", hookMarkerEnv} {
		if _, ok := os.LookupEnv(name); ok {
			t.Fatalf("%s still set after isolation", name)
		}
	}
	if got := os.Getenv(isolatedEnv); got != "1" {
		t.Fatalf("%s = %q, want 1", isolatedEnv, got)
	}
}

func TestIsolateHookEnvironmentReportsProbeFailure(t *testing.T) {
	unsetEnv(t, isolatedEnv)
	t.Setenv(hookMarkerEnv, "1")
	t.Setenv("GIT_INDEX_FILE", "/disposable/next-index.lock")
	t.Setenv("PATH", "")

	err := IsolateHookEnvironment()
	if err == nil {
		t.Fatal("IsolateHookEnvironment ignored a missing git probe")
	}
	if got := os.Getenv("GIT_INDEX_FILE"); got != "/disposable/next-index.lock" {
		t.Fatalf("GIT_INDEX_FILE = %q, want it untouched after probe failure", got)
	}
	if got := os.Getenv(hookMarkerEnv); got != "1" {
		t.Fatalf("%s = %q, want it untouched after probe failure", hookMarkerEnv, got)
	}
}
