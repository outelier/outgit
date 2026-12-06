package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/hooks"
)

// appHookBinary is an absolute path used only to render owned hook wrappers.
// The install path never executes it, so a disposable file is sufficient.
func appHookBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outgit")
	if err := os.WriteFile(path, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func installAppHooks(t *testing.T, repo gitx.Repository, names ...string) {
	t.Helper()
	if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), names, appHookBinary(t)); err != nil {
		t.Fatal(err)
	}
}

func installAppCompanion(t *testing.T, repo gitx.Repository) {
	t.Helper()
	if _, err := (hooks.Store{Repo: &repo}).InstallCompanion(t.Context(), hooks.CompanionPostCommit, appHookBinary(t)); err != nil {
		t.Fatal(err)
	}
}

func writeForeignCompanion(t *testing.T, repo gitx.Repository) {
	t.Helper()
	dir := filepath.Join(repo.GitDir, "hooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, string(hooks.CompanionPostCommit)), []byte("foreign\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// prepareTemporaryCommitIndex creates Git's effective temporary index and the
// owned pre-commit marker. Git writes a real, valid index at the .lock-spelled
// path, so read-only discovery can consume it.
func prepareTemporaryCommitIndex(t *testing.T, repo gitx.Repository) {
	t.Helper()
	path := filepath.Join(repo.GitDir, "next-index-1.lock")
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "1")
	t.Setenv("GIT_INDEX_FILE", path)
	cmd := exec.Command("git", "-C", repo.Root, "read-tree", "--empty")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create temporary commit index: %v\n%s", err, output)
	}
}

func writePostCommitJournal(t *testing.T, repo gitx.Repository) {
	t.Helper()
	dir := filepath.Join(repo.GitDir, "outgit", "run-on-staged")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "journal.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func recoveryRepository(t *testing.T) (string, gitx.Repository) {
	t.Helper()
	dir := initRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, repo
}

func TestRunOnStagedRejectsUnownedTemporaryCommitIndex(t *testing.T) {
	dir, repo := recoveryRepository(t)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\n")
	t.Setenv("GIT_INDEX_FILE", filepath.Join(repo.GitDir, "next-index-1.lock"))
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "")

	result := runCLI(t, dir, configPath, "run-on-staged")
	if result.code != cli.ExitRecovery {
		t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitRecovery, result.err)
	}
	if !strings.Contains(result.err, "temporary or lock file") {
		t.Fatalf("stderr = %q", result.err)
	}
}

func TestRunOnStagedDryRunSkipsPathLimitedHookCheck(t *testing.T) {
	dir, repo := recoveryRepository(t)
	prepareTemporaryCommitIndex(t, repo)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\n")

	result := runCLI(t, dir, configPath, "--dry-run", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if !strings.Contains(result.out, "files: 0") {
		t.Fatalf("stdout = %q", result.out)
	}
}

func TestRunOnStagedRequiresOwnedPathLimitedHooks(t *testing.T) {
	dir, repo := recoveryRepository(t)
	prepareTemporaryCommitIndex(t, repo)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\n")

	result := runCLI(t, dir, configPath, "run-on-staged")
	if result.code != cli.ExitRecovery {
		t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitRecovery, result.err)
	}
	if !strings.Contains(result.err, "owned pre-commit and post-commit") {
		t.Fatalf("stderr = %q", result.err)
	}
}

func TestRequirePathLimitedHooksDecisionCoverage(t *testing.T) {
	t.Run("no owned hooks fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil {
			t.Fatal("requirePathLimitedHooks accepted a repository without owned hooks")
		}
	})

	t.Run("owned pre-commit and pre-push without companion fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppHooks(t, repo, "pre-commit", "pre-push")
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "owned pre-commit and post-commit") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("foreign companion fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		writeForeignCompanion(t, repo)
		installAppHooks(t, repo, "pre-commit")
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "owned pre-commit and post-commit") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("dual-owned hooks succeed", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppHooks(t, repo, "pre-commit", "pre-push")
		installAppCompanion(t, repo)
		if err := requirePathLimitedHooks(t.Context(), repo); err != nil {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("held registry lease surfaces store error", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
			t.Fatal(err)
		}
		lease, err := lockx.Acquire(filepath.Join(repo.GitDir, "outgit", "hooks.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lease.Close() }()
		if err := requirePathLimitedHooks(t.Context(), repo); !errors.Is(err, lockx.ErrHeld) {
			t.Fatalf("error = %v, want lockx.ErrHeld", err)
		}
	})
}

func TestInternalCompanionRequiresOwnedWrapperEnvironment(t *testing.T) {
	t.Run("missing post-commit marker", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writePostCommitJournal(t, repo)
		t.Setenv("OUTGIT_INTERNAL_POST_COMMIT", "")

		result := runCLI(t, dir, "", "hooks", "run", "--internal", "post-commit")
		if result.code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitRecovery, result.err)
		}
		if !strings.Contains(result.err, "owned post-commit wrapper") {
			t.Fatalf("stderr = %q", result.err)
		}
	})

	t.Run("companion status failure", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writePostCommitJournal(t, repo)
		t.Setenv("OUTGIT_INTERNAL_POST_COMMIT", "1")
		if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
			t.Fatal(err)
		}
		lease, err := lockx.Acquire(filepath.Join(repo.GitDir, "outgit", "hooks.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lease.Close() }()

		result := runCLI(t, dir, "", "hooks", "run", "--internal", "post-commit")
		if result.code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitRecovery, result.err)
		}
	})

	t.Run("companion not owned", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writePostCommitJournal(t, repo)
		t.Setenv("OUTGIT_INTERNAL_POST_COMMIT", "1")

		result := runCLI(t, dir, "", "hooks", "run", "--internal", "post-commit")
		if result.code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitRecovery, result.err)
		}
		if !strings.Contains(result.err, "not owned by outgit") {
			t.Fatalf("stderr = %q", result.err)
		}
	})
}
