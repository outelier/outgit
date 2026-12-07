package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/config"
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
	if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), names, appHookBinary(t), false); err != nil {
		t.Fatal(err)
	}
}

func installAppCleanup(t *testing.T, repo gitx.Repository) {
	t.Helper()
	if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
		t.Fatal(err)
	}
}

func writeForeignPostCommit(t *testing.T, repo gitx.Repository) {
	t.Helper()
	dir := filepath.Join(repo.GitDir, "hooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, hooks.PostCommitHook), []byte("foreign\n"), 0o755); err != nil {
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

	t.Run("foreign post-commit fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		writeForeignPostCommit(t, repo)
		installAppHooks(t, repo, "pre-commit")
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "owned pre-commit and post-commit") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("owned configured-only post-commit fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppHooks(t, repo, "pre-commit", hooks.PostCommitHook)
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "owned pre-commit and post-commit") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("dual-owned hooks succeed", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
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

func TestVerifyPostCommitCleanupOwnership(t *testing.T) {
	app := New("devel").(*App)

	t.Run("unreadable registry", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		writeBrokenHookRegistry(t, repo)
		store := hooks.Store{Repo: &repo}
		if err := app.verifyPostCommitCleanup(t.Context(), store); err == nil {
			t.Fatal("verify accepted an unreadable registry")
		}
	})

	t.Run("ownership changed after handoff", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
		if err := os.Remove(filepath.Join(repo.GitDir, "hooks", hooks.PostCommitHook)); err != nil {
			t.Fatal(err)
		}
		store := hooks.Store{Repo: &repo}
		if err := app.verifyPostCommitCleanup(t.Context(), store); err == nil || !strings.Contains(err.Error(), "ownership changed") {
			t.Fatalf("error = %v, want the ownership-change refusal", err)
		}
	})

	t.Run("configured-only wrapper is not cleanup-authorized", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppHooks(t, repo, hooks.PostCommitHook)
		store := hooks.Store{Repo: &repo}
		if err := app.verifyPostCommitCleanup(t.Context(), store); err == nil || !strings.Contains(err.Error(), "ownership changed") {
			t.Fatalf("error = %v, want the ownership-change refusal", err)
		}
	})

	t.Run("owned internal wrapper", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
		store := hooks.Store{Repo: &repo}
		if err := app.verifyPostCommitCleanup(t.Context(), store); err != nil {
			t.Fatalf("error = %v", err)
		}
	})
}

func writeBrokenHookRegistry(t *testing.T, repo gitx.Repository) {
	t.Helper()
	dir := filepath.Join(repo.GitDir, "outgit")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runNativePostCommitHook(t *testing.T, dir string) (int, string, string) {
	t.Helper()
	t.Chdir(dir)
	t.Setenv("OUTGIT_SKIP_HOOKS", "0")
	var out, errOut bytes.Buffer
	code := New("devel").(*App).runInstalledHook(t.Context(), hooks.PostCommitHook, nil, cli.Streams{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errOut,
	})
	return code, out.String(), errOut.String()
}

func runCustomNativePostCommitHook(t *testing.T, dir string, configure func(*App)) (int, string, string) {
	t.Helper()
	t.Chdir(dir)
	t.Setenv("OUTGIT_SKIP_HOOKS", "0")
	a := New("devel").(*App)
	if configure != nil {
		configure(a)
	}
	var out, errOut bytes.Buffer
	code := a.runInstalledHook(t.Context(), hooks.PostCommitHook, nil, cli.Streams{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errOut,
	})
	return code, out.String(), errOut.String()
}

func configuredPostCommitRepository(t *testing.T, dir string) gitx.Repository {
	t.Helper()
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OUTGIT_POST_MARKER", filepath.Join(t.TempDir(), "configured-post-commit"))
	writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", markerCommand(t)))
	installAppHooks(t, repo, hooks.PostCommitHook)
	return repo
}

func TestNativePostCommitGuards(t *testing.T) {
	t.Run("unowned hook refuses cleanup", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, "outgit", "run-on-staged", "journal.json")
		before := mustRead(t, journal)

		code, out, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitError {
			t.Fatalf("exit = %d, want %d (%s)", code, cli.ExitError, errOut)
		}
		if !strings.Contains(errOut, "not owned by outgit") {
			t.Fatalf("stderr = %q", errOut)
		}
		if out != "" {
			t.Fatalf("stdout = %q", out)
		}
		assertUnchanged(t, journal, before, true)
	})

	t.Run("configured-only post-commit does not reconcile", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		marker := filepath.Join(t.TempDir(), "configured-post-commit")
		t.Setenv("OUTGIT_POST_MARKER", marker)
		writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", markerCommand(t)))
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"post-commit"}, appHookBinary(t), false); err != nil {
			t.Fatal(err)
		}
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, "outgit", "run-on-staged", "journal.json")
		before := mustRead(t, journal)

		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut)
		}
		assertUnchanged(t, journal, before, true)
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("configured command did not run: %v", err)
		}
	})

	t.Run("owned cleanup refuses an unsafe journal with recovery", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, "outgit", "run-on-staged", "journal.json")
		before := mustRead(t, journal)

		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d (%s)", code, cli.ExitRecovery, errOut)
		}
		assertUnchanged(t, journal, before, true)
	})

	t.Run("cleanup failure without a stderr stream", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		writePostCommitJournal(t, repo)
		t.Chdir(dir)
		t.Setenv("OUTGIT_SKIP_HOOKS", "0")
		code := New("devel").(*App).runInstalledHook(t.Context(), hooks.PostCommitHook, nil, cli.Streams{})
		if code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d", code, cli.ExitRecovery)
		}
	})

	t.Run("internal-only post-commit is quiet without a handoff", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitOK || out != "" || errOut != "" {
			t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
		}
	})

	t.Run("inspection failure is operational", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writeBrokenHookRegistry(t, repo)
		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitError || errOut == "" {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("held registry lease is recovery", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
			t.Fatal(err)
		}
		lease, err := lockx.Acquire(filepath.Join(repo.GitDir, "outgit", "hooks.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lease.Close() }()
		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d (%s)", code, cli.ExitRecovery, errOut)
		}
	})

	t.Run("unloadable configuration is usage", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		writeConfig(t, dir, "not: [valid\n")
		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitUsage || !strings.Contains(errOut, "configuration error") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("missing configured hook is usage", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		writeConfig(t, dir, "version: 1\nhooks: {}\n")
		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitUsage || !strings.Contains(errOut, "not configured") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("self binary failure is operational", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writeConfig(t, dir, "version: 1\nhooks:\n  post-commit:\n    - [outgit, run-on-staged]\n")
		installAppHooks(t, repo, hooks.PostCommitHook)
		failure := errors.New("executable unavailable")
		code, _, errOut := runCustomNativePostCommitHook(t, dir, func(a *App) {
			a.executable = func() (string, error) { return "", failure }
		})
		if code != cli.ExitError || !strings.Contains(errOut, "requires the running binary") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("nil native dispatcher uses the shared dispatcher", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		code, _, errOut := runCustomNativePostCommitHook(t, dir, func(a *App) { a.nativeDispatch = nil })
		if code != cli.ExitOK {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
		if _, err := os.Stat(os.Getenv("OUTGIT_POST_MARKER")); err != nil {
			t.Fatalf("configured command did not run: %v", err)
		}
	})

	t.Run("dispatch usage error is usage", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		code, _, errOut := runCustomNativePostCommitHook(t, dir, func(a *App) {
			a.nativeDispatch = func(context.Context, config.Config, string, []string, string, cli.Streams) (int, error) {
				return 0, &cli.UsageError{Err: errors.New("bad protocol")}
			}
		})
		if code != cli.ExitUsage || !strings.Contains(errOut, "bad protocol") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("dispatch operational error is failure", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		code, _, errOut := runCustomNativePostCommitHook(t, dir, func(a *App) {
			a.nativeDispatch = func(context.Context, config.Config, string, []string, string, cli.Streams) (int, error) {
				return 0, errors.New("launch failed")
			}
		})
		if code != cli.ExitError || !strings.Contains(errOut, "launch failed") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})
}
