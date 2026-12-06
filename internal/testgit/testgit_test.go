package testgit

import (
	"os"
	"testing"
)

func unsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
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
