package runonstaged

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

const (
	recoveryHelperEnv = "OUTGIT_RUN_ON_STAGED_RECOVERY_HELPER"
	recoveryModeEnv   = "OUTGIT_RUN_ON_STAGED_RECOVERY_MODE"
	recoveryGitDirEnv = "OUTGIT_RUN_ON_STAGED_RECOVERY_GIT_DIR"
	recoveryRootEnv   = "OUTGIT_RUN_ON_STAGED_RECOVERY_ROOT"
)

// TestRecoveryFlowHelperProcess is a re-executed child used as a task. It is an
// ordinary passing test unless the recovery helper environment is present. Each
// mode crosses exactly one real boundary after the transaction is running.
func TestRecoveryFlowHelperProcess(t *testing.T) {
	if os.Getenv(recoveryHelperEnv) != "1" {
		return
	}
	files := helperFiles()
	switch os.Getenv(recoveryModeEnv) {
	case "fail-strip-private":
		// Fail after replacing the staged output and removing the exact raw
		// originals so Rollback can no longer prove a restore.
		replaceFiles(files, "corrupt output\n")
		stripPrivateObjects()
		os.Exit(7)
	case "delete-strip-private":
		// Remove a partially staged path (a pre-restage conflict) and remove the
		// private originals so the conflict cleanup rollback is refused.
		removeFiles(files)
		stripPrivateObjects()
		os.Exit(0)
	case "format-lock-root":
		// Produce valid output, then make the worktree root non-writable so
		// RestoreUnstaged cannot publish its prepared postimage.
		formatFiles(files)
		chmodPath(os.Getenv(recoveryRootEnv), 0o555)
		os.Exit(0)
	case "format-lock-base":
		// Produce valid output, then make the transaction-private staged base
		// non-writable so Commit's verified cleanup cannot remove the directory.
		formatFiles(files)
		lockTransactionBase()
		os.Exit(0)
	}
	os.Exit(0)
}

func replaceFiles(files []string, content string) {
	for _, name := range files {
		_ = os.WriteFile(name, []byte(content), 0o644)
	}
}

func removeFiles(files []string) {
	for _, name := range files {
		_ = os.Remove(name)
	}
}

func formatFiles(files []string) {
	for _, name := range files {
		data, err := os.ReadFile(name)
		if err != nil {
			os.Exit(2)
		}
		lines := strings.SplitAfter(string(data), "\n")
		if len(lines) > 0 && lines[0] != "" {
			lines[0] = "formatted " + lines[0]
		}
		if err := os.WriteFile(name, []byte(strings.Join(lines, "")), 0o644); err != nil {
			os.Exit(2)
		}
	}
}

// stripPrivateObjects removes the transaction-only object store. The
// reconciliation code recreates the directory and then fails closed because the
// raw evidence it must prove available is gone.
func stripPrivateObjects() {
	gitDir := os.Getenv(recoveryGitDirEnv)
	matches, _ := filepath.Glob(filepath.Join(gitDir, "outgit", "run-on-staged", "txn", "*", "reconcile", "objects"))
	for _, match := range matches {
		_ = os.RemoveAll(match)
	}
}

func lockTransactionBase() {
	gitDir := os.Getenv(recoveryGitDirEnv)
	matches, _ := filepath.Glob(filepath.Join(gitDir, "outgit", "run-on-staged", "txn", "*", "reconcile", "base"))
	for _, match := range matches {
		chmodPath(match, 0o555)
	}
}

func chmodPath(path string, perm os.FileMode) {
	if path == "" {
		return
	}
	_ = os.Chmod(path, perm)
}

func recoveryConfig(repo gitx.Repository, mode string, include []string) config.Config {
	return config.Config{
		Version: 1,
		RunOnStaged: config.RunOnStaged{
			Concurrency: 4,
			Tasks: []config.RunOnStagedTask{{
				Name:    "recovery",
				Include: include,
				Env: map[string]string{
					recoveryHelperEnv: "1",
					recoveryModeEnv:   mode,
					recoveryGitDirEnv: repo.GitDir,
					recoveryRootEnv:   repo.Root,
				},
				Commands: [][]string{{os.Args[0], "-test.run=TestRecoveryFlowHelperProcess", "--", "{files}"}},
			}},
		},
	}
}

func stagePartialFile(t *testing.T, root string, repo gitx.Repository, name, staged, unstaged string) {
	t.Helper()
	writeStagedFile(t, root, name, staged)
	stagePaths(t, repo, name)
	writeStagedFile(t, root, name, unstaged)
}

// TestRunRollbackRefusalRetainsRecoveryData makes the verified rollback fail
// after every child has joined by removing the transaction-private originals.
// The index is unchanged, so the refusal is the only safe outcome.
func TestRunRollbackRefusalRetainsRecoveryData(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "base\n")
	stagePaths(t, repo, "a.txt")
	before := indexOIDAt(t, repo, repo.IndexPath, "a.txt")

	cfg := recoveryConfig(repo, "fail-strip-private", []string{"a.txt"})
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
	}
	if summary.RolledBack {
		t.Fatalf("RolledBack = true, want refusal; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusFailed {
		t.Fatalf("task summary = %#v, want one failed task", summary.Tasks)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != before {
		t.Fatalf("index changed: %q -> %q", before, got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "corrupt output\n" {
		t.Fatalf("worktree = %q, want the unrolled task output", got)
	}
	if _, err := os.Lstat(gitPathOf(t, repo, "outgit/run-on-staged/journal.json")); err != nil {
		t.Fatalf("journal was removed: %v", err)
	}
	if entries := transactionEntries(t, repo); len(entries) != 1 {
		t.Fatalf("transaction entries = %v, want one retained directory", entries)
	}
}

// TestRunRestoreConflictCleanupRefusal covers a pre-restage conflict whose
// cleanup rollback is itself refused because the private originals are gone.
func TestRunRestoreConflictCleanupRefusal(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	stagePartialFile(t, root, repo, "a.txt", "base\n", "base\nunstaged\n")
	before := indexOIDAt(t, repo, repo.IndexPath, "a.txt")

	cfg := recoveryConfig(repo, "delete-strip-private", []string{"a.txt"})
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
	}
	if summary.RolledBack {
		t.Fatalf("RolledBack = true, want refusal; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusPassed {
		t.Fatalf("task summary = %#v, want one passed task", summary.Tasks)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != before {
		t.Fatalf("index changed before restage: %q -> %q", before, got)
	}
	mustNotExist(t, filepath.Join(root, "a.txt"))
	if _, err := os.Lstat(gitPathOf(t, repo, "outgit/run-on-staged/journal.json")); err != nil {
		t.Fatalf("journal was removed: %v", err)
	}
	if entries := transactionEntries(t, repo); len(entries) != 1 {
		t.Fatalf("transaction entries = %v, want one retained directory", entries)
	}
}

// TestRunRestoreUnstagedFailureRetainsRecoveryData makes the prepared postimage
// impossible to publish by making the worktree root non-writable during the
// task. Restage succeeds; RestoreUnstaged fails closed.
func TestRunRestoreUnstagedFailureRetainsRecoveryData(t *testing.T) {
	requireWritableDirectory(t)
	root, repo := runOnStagedRepository(t)
	stagePartialFile(t, root, repo, "a.txt", "alpha\nbeta\ngamma\n", "alpha\nbeta\ngamma\nunstaged\n")
	t.Cleanup(func() { chmodPath(root, 0o755) })

	cfg := recoveryConfig(repo, "format-lock-root", []string{"a.txt"})
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if err == nil || errors.Is(err, txn.ErrRestoreConflict) {
		t.Fatalf("Run error = %v, want a restore publication failure", err)
	}
	if !errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
	}
	if summary.RolledBack {
		t.Fatalf("RolledBack = true, want retention; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusPassed {
		t.Fatalf("task summary = %#v, want one passed task", summary.Tasks)
	}
	if len(summary.Restaged) != 0 {
		t.Fatalf("Restaged = %q, want the pre-restore summary", summary.Restaged)
	}
	if _, err := os.Lstat(gitPathOf(t, repo, "outgit/run-on-staged/journal.json")); err != nil {
		t.Fatalf("journal was removed: %v", err)
	}
	if entries := transactionEntries(t, repo); len(entries) != 1 {
		t.Fatalf("transaction entries = %v, want one retained directory", entries)
	}
}

// TestRunCommitCleanupFailureRetainsRecoveryData covers a verified transaction
// whose durable directory cannot be removed. Commit fails after the journal
// reaches the committed phase, so recovery data stays for a later recover.
func TestRunCommitCleanupFailureRetainsRecoveryData(t *testing.T) {
	requireWritableDirectory(t)
	root, repo := runOnStagedRepository(t)
	stagePartialFile(t, root, repo, "a.txt", "alpha\nbeta\ngamma\n", "alpha\nbeta\ngamma\nunstaged\n")
	t.Cleanup(func() { unlockTransactionBase(t, repo) })

	cfg := recoveryConfig(repo, "format-lock-base", []string{"a.txt"})
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if err == nil {
		t.Fatalf("Run error = nil, want commit cleanup failure; summary = %#v", summary)
	}
	if summary.RolledBack {
		t.Fatalf("RolledBack = true, want committed retention; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusPassed {
		t.Fatalf("task summary = %#v, want one passed task", summary.Tasks)
	}
	if len(summary.Restaged) != 1 || summary.Restaged[0] != "a.txt" {
		t.Fatalf("Restaged = %q, want [a.txt]", summary.Restaged)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != "formatted alpha\nbeta\ngamma\n" {
		t.Fatalf("index content = %q, want the verified restage", got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "formatted alpha\nbeta\ngamma\nunstaged\n" {
		t.Fatalf("worktree = %q, want the restored unstaged suffix", got)
	}
	if _, err := os.Lstat(gitPathOf(t, repo, "outgit/run-on-staged/journal.json")); err != nil {
		t.Fatalf("journal was removed: %v", err)
	}
	if entries := transactionEntries(t, repo); len(entries) != 1 {
		t.Fatalf("transaction entries = %v, want one retained directory", entries)
	}
}

func unlockTransactionBase(t *testing.T, repo gitx.Repository) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(gitPathOf(t, repo, "outgit/run-on-staged/txn"), "*", "reconcile", "base"))
	for _, match := range matches {
		chmodPath(match, 0o755)
	}
}

func requireWritableDirectory(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose Unix directory write bits")
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root ignores directory write bits")
	}
}
