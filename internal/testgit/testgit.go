// Package testgit provides test fixtures that keep Git operations
// independent of an inherited pre-commit environment.
package testgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

const (
	// hookMarkerEnv names the environment variable the Outgit pre-commit
	// hook uses to mark a process that runs inside its staging environment.
	hookMarkerEnv = "OUTGIT_INTERNAL_PRE_COMMIT"

	// isolatedEnv marks a process whose Git environment has already been
	// isolated. Fixture re-execs inherit it, so a child never discards
	// variables the fixture set deliberately.
	isolatedEnv = "OUTGIT_TEST_GIT_ENVIRONMENT_ISOLATED"

	// fixtureIdentityName and fixtureIdentityEmail give every fixture
	// repository the commit identity a fresh CI runner does not provide.
	fixtureIdentityName  = "Outgit Test Fixture"
	fixtureIdentityEmail = "fixture@outgit.invalid"
)

// Init creates a disposable Git repository with a fixture commit identity and
// no automatic line-ending conversion.
func Init(ctx context.Context, path string) error {
	if err := exec.CommandContext(ctx, "git", "init", "--quiet", path).Run(); err != nil {
		return err
	}
	return errors.Join(
		setRepositoryConfig(ctx, path, "user.name", fixtureIdentityName),
		setRepositoryConfig(ctx, path, "user.email", fixtureIdentityEmail),
		setRepositoryConfig(ctx, path, "core.autocrlf", "false"),
	)
}

// setRepositoryConfig writes one repository-local Git setting.
func setRepositoryConfig(ctx context.Context, path, key, value string) error {
	return exec.CommandContext(ctx, "git", "-C", path, "config", "--local", key, value).Run()
}

// IsolateHookEnvironment removes Git's repository-local environment
// variables from the current process when the Outgit pre-commit hook invoked
// it. The hook exports variables such as GIT_INDEX_FILE that point at the
// hook's disposable staging index; tests that create their own repositories
// would otherwise operate on that index instead. Outside the hook this is a
// no-op, and a re-exec of an already isolated process is left untouched.
func IsolateHookEnvironment() error {
	if os.Getenv(hookMarkerEnv) != "1" {
		return nil
	}
	if _, ok := os.LookupEnv(isolatedEnv); ok {
		return nil
	}
	names, err := localEnvNames()
	if err != nil {
		return err
	}
	for _, name := range names {
		// Git only reports names that are valid environment variable names.
		_ = os.Unsetenv(name)
	}
	_ = os.Unsetenv(hookMarkerEnv)
	_ = os.Setenv(isolatedEnv, "1")
	return nil
}

// localEnvNames asks Git for the names of the variables that are local to a
// repository. The probe reads no repository and asks Git itself, so the list
// stays correct across Git versions.
func localEnvNames() ([]string, error) {
	out, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		return nil, fmt.Errorf("testgit: list local Git environment names: %w", err)
	}
	return strings.Fields(string(out)), nil
}
