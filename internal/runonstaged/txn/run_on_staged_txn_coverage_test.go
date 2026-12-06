package txn

// Coverage for the reachable admission, preparation, phase, rollback, and
// cleanup refusals in the effective-index transaction. Every fixture is a
// disposable Git repository; these tests never touch the real repository, Git
// hooks, or live CLI wiring. Filesystem fault injection only removes write or
// read permission from a private directory/file or obstructs a private
// destination with a directory, and skips when the process still has access
// instead of pretending a refusal happened.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// requireRecovery asserts a recovery-required refusal and an optional cause.
func requireRecovery(t *testing.T, err error, cause string) {
	t.Helper()
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want ErrRecoveryRequired", err)
	}
	if cause != "" && !strings.Contains(err.Error(), cause) {
		t.Fatalf("error = %v, want %q", err, cause)
	}
}

// requirePlainFailure asserts an operation failed for its underlying cause
// rather than being turned into a recovery refusal.
func requirePlainFailure(t *testing.T, err error, cause string) {
	t.Helper()
	if err == nil {
		t.Fatal("operation succeeded, want an underlying failure")
	}
	if errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want the underlying failure, not recovery", err)
	}
	if cause != "" && !strings.Contains(err.Error(), cause) {
		t.Fatalf("error = %v, want %q", err, cause)
	}
}

// requireJournalPhase proves the in-memory and durable phase agree.
func requireJournalPhase(t *testing.T, tx *Transaction, want string) {
	t.Helper()
	if tx.phase != want {
		t.Fatalf("phase = %q, want %q", tx.phase, want)
	}
	journal := mustReadJournal(t, journalPath(t, *tx.Repo))
	if journal.Phase != want {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, want)
	}
}

// requireUnwritableDirectory proves the process actually loses write access
// before a refusal test relies on it.
func requireUnwritableDirectory(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce POSIX directory permissions")
	}
	probe := filepath.Join(dir, ".coverage-write-probe")
	if err := os.WriteFile(probe, []byte("probe\n"), 0o600); err == nil {
		_ = os.Remove(probe)
		t.Skip("process can still write; directory permissions are not enforced")
	}
}

// requireUnreadableFile proves the process actually lost read access before a
// refusal test relies on it.
func requireUnreadableFile(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce POSIX file permissions")
	}
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("process can still read the file; permissions are not enforced")
	}
}

// blockTransactionCleanup obstructs RemoveAll of the transaction directory with
// a permission-restricted child so cleanup fails only at the removal step.
func blockTransactionCleanup(t *testing.T, dir string) {
	t.Helper()
	obstructed := filepath.Join(dir, "coverage-obstructed")
	if err := os.MkdirAll(obstructed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obstructed, "keep"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(obstructed, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(obstructed, 0o755) })
	requireUnwritableDirectory(t, obstructed)
}

const (
	partialBase      = "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	partialFormatted = "formatted line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
)

// partialPrepared returns a prepared transaction whose only matched path has
// unstaged content appended on top of the staged base, so it carries a partial
// record.
func partialPrepared(t *testing.T, id string) (string, *Transaction) {
	t.Helper()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", partialBase)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", partialBase+"unstaged\n")

	tx, err := Begin(ctx, repo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if len(tx.partials) != 1 || tx.partials[0].Path != "a.txt" {
		t.Fatalf("partial records = %#v, want one for a.txt", tx.partials)
	}
	return root, tx
}

// runningTransaction returns a fresh prepared transaction that has started and
// observed its (empty) task set, so it can drive restage and restore refusals.
func runningTransaction(t *testing.T, id string) (string, *Transaction) {
	t.Helper()
	root, _, tx := phasePrepared(t, id)
	phaseStartRunning(t, tx)
	return root, tx
}

// observedTaskTransaction returns a running transaction whose matched bytes
// already contain the task output and whose durable phase is running.
func observedTaskTransaction(t *testing.T, id string) (*Transaction, func()) {
	t.Helper()
	ctx := context.Background()
	root, _, tx := phasePrepared(t, id)
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "task output\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if tx.phase != PhaseRunning {
		t.Fatalf("phase = %q, want %q", tx.phase, PhaseRunning)
	}
	indexBefore := fileSHA(t, tx.IndexPath)
	journalBefore := fileSHA(t, tx.journalPath)
	return tx, func() {
		t.Helper()
		if got := fileSHA(t, tx.IndexPath); got != indexBefore {
			t.Fatalf("live index changed: %s -> %s", indexBefore, got)
		}
		if got := fileSHA(t, tx.journalPath); got != journalBefore {
			t.Fatalf("journal changed: %s -> %s", journalBefore, got)
		}
		if got := readTestFile(t, root, "a.txt"); got != "task output\n" {
			t.Fatalf("task output = %q, want the observed task bytes", got)
		}
		requireJournalPhase(t, tx, PhaseRunning)
		if info, err := os.Lstat(tx.objectsDir()); err != nil || !info.IsDir() {
			t.Fatalf("private object directory = %v, %v", info, err)
		}
	}
}

func TestAdmissionReportsFilesystemRefusals(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)

	t.Run("missing git directory", func(t *testing.T) {
		broken := repo
		broken.GitDir = filepath.Join(t.TempDir(), "absent-git-dir")
		err := admitMetadataLayout(broken, filepath.Join(broken.GitDir, "outgit", "run-on-staged"))
		requireRecovery(t, err, "resolve physical Git metadata directory")
	})

	t.Run("empty component", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
			t.Fatal(err)
		}
		err := validatePhysicalDirectories(repo.GitDir, "outgit//run-on-staged")
		requireRecovery(t, err, "empty component")
	})

	t.Run("component inspection error", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not report an over-long component the same way")
		}
		err := validatePhysicalDirectories(repo.GitDir, strings.Repeat("a", 300))
		requireRecovery(t, err, "inspect directory")
	})

	t.Run("transaction root read failure", func(t *testing.T) {
		// A path containing a NUL byte is rejected by every platform, unlike a
		// regular file or an over-long component, whose error differs per platform.
		requireRecovery(t, refuseStrandedTransactions("outgit\x00run-on-staged"), "read transaction directory")
	})

	t.Run("transaction root empty", func(t *testing.T) {
		if err := refuseStrandedTransactions(t.TempDir()); err != nil {
			t.Fatalf("refuseStrandedTransactions(empty) = %v, want nil", err)
		}
	})
}

func TestBeginRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("unavailable git metadata revision", func(t *testing.T) {
		_, repo := testRepo(t)
		fake := t.TempDir()
		broken := repo
		broken.GitDir = fake
		if _, err := Begin(ctx, broken, "missing-metadata"); err == nil {
			t.Fatal("Begin accepted a Git metadata directory Git cannot resolve")
		}
		entries, err := os.ReadDir(fake)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("refused Begin wrote below the fake Git directory: %v", entries)
		}
		if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused Begin wrote the real journal: %v", err)
		}
	})

	t.Run("unwritable metadata root", func(t *testing.T) {
		_, repo := testRepo(t)
		outgit := filepath.Join(repo.GitDir, "outgit")
		if err := os.MkdirAll(outgit, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(outgit, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(outgit, 0o755) })
		requireUnwritableDirectory(t, outgit)

		if _, err := Begin(ctx, repo, "unwritable-root"); err == nil {
			t.Fatal("Begin created metadata below an unwritable outgit directory")
		}
		if _, err := os.Lstat(filepath.Join(outgit, "run-on-staged")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused Begin created run-on-staged: %v", err)
		}
	})

	t.Run("non-lock lease failure", func(t *testing.T) {
		_, repo := testRepo(t)
		runOnStagedRoot := filepath.Join(repo.GitDir, "outgit", "run-on-staged")
		if err := os.MkdirAll(filepath.Join(runOnStagedRoot, "lock"), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := Begin(ctx, repo, "directory-lock")
		requirePlainFailure(t, err, "")
		if _, err := os.Lstat(filepath.Join(runOnStagedRoot, "journal.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed lease acquisition wrote a journal: %v", err)
		}
	})

	t.Run("active index lock after lease", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		indexLock := repo.IndexPath + ".lock"
		if err := os.WriteFile(indexLock, []byte("held by Git\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Begin(ctx, repo, "locked-index")
		requireRecovery(t, err, "Git index lock")
		if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused Begin wrote a journal: %v", err)
		}
		if _, err := os.Lstat(indexLock); err != nil {
			t.Fatalf("refused Begin removed Git's index lock: %v", err)
		}
		if err := os.Remove(indexLock); err != nil {
			t.Fatal(err)
		}
		tx, err := Begin(ctx, repo, "locked-index-after")
		if err != nil {
			t.Fatalf("Begin after the index lock cleared = %v, want success", err)
		}
		t.Cleanup(func() { _ = tx.Close() })
	})

	t.Run("prepared journal write failure", func(t *testing.T) {
		_, repo := testRepo(t)
		runOnStagedRoot := filepath.Join(repo.GitDir, "outgit", "run-on-staged")
		if err := os.MkdirAll(runOnStagedRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runOnStagedRoot, "lock"), []byte("lease\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(runOnStagedRoot, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(runOnStagedRoot, 0o755) })
		requireUnwritableDirectory(t, runOnStagedRoot)

		_, err := Begin(ctx, repo, "blocked-journal")
		requirePlainFailure(t, err, "")
		if _, err := os.Lstat(filepath.Join(runOnStagedRoot, "journal.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed prepared journal write left a journal: %v", err)
		}
	})

	t.Run("backup failure after journal", func(t *testing.T) {
		_, repo := testRepo(t)
		runOnStagedRoot := filepath.Join(repo.GitDir, "outgit", "run-on-staged")
		txnRoot := filepath.Join(runOnStagedRoot, "txn")
		if err := os.MkdirAll(txnRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(txnRoot, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(txnRoot, 0o755) })
		requireUnwritableDirectory(t, txnRoot)

		_, err := Begin(ctx, repo, "blocked-backup")
		requirePlainFailure(t, err, "")
		if journal := mustReadJournal(t, filepath.Join(runOnStagedRoot, "journal.json")); journal.Phase != PhasePrepared {
			t.Fatalf("retained journal phase = %q, want %q", journal.Phase, PhasePrepared)
		}
		if _, err := os.Lstat(filepath.Join(txnRoot, "blocked-backup", "index.backup")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed backup write created index.backup: %v", err)
		}
	})

	t.Run("unreadable effective index", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		if err := os.Chmod(repo.IndexPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(repo.IndexPath, 0o644) })
		requireUnreadableFile(t, repo.IndexPath)
		if _, err := Begin(ctx, repo, "unreadable-index"); err == nil {
			t.Fatal("Begin accepted an unreadable effective index")
		}
		if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed Begin wrote a journal: %v", err)
		}
	})

	t.Run("unreadable merge metadata", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		if err := os.Mkdir(filepath.Join(repo.GitDir, "MERGE_HEAD"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Begin(ctx, repo, "unreadable-merge"); err == nil {
			t.Fatal("Begin accepted a non-file MERGE_HEAD")
		}
		if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed Begin wrote a journal: %v", err)
		}
	})
}

func TestBeginSupportsDetachedHead(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	runGit(t, repo, "checkout", "--detach")

	tx, err := Begin(context.Background(), repo, "detached-head")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if tx.Branch != "" {
		t.Fatalf("Branch = %q, want empty on a detached HEAD", tx.Branch)
	}
	requireJournalPhase(t, tx, PhasePrepared)
}

func TestPrepareRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("invalid matched path", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx, err := Begin(ctx, repo, "invalid-matched")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })

		if err := tx.Prepare(ctx, []string{"../escape"}); err == nil {
			t.Fatal("Prepare accepted an escaping matched path")
		}
		if !tx.aborted {
			t.Fatal("failed Prepare did not mark the transaction aborted")
		}
		if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("aborted preparation left a journal: %v", err)
		}
		if _, err := os.Lstat(tx.Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("aborted preparation left its directory: %v", err)
		}
	})

	t.Run("active index lock", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx, err := Begin(ctx, repo, "prepare-index-lock")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		if err := os.WriteFile(repo.IndexPath+".lock", []byte("held\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.Prepare(ctx, []string{"a.txt"}), "Git index lock")
		if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("aborted preparation left a journal: %v", err)
		}
	})

	t.Run("wrong phase", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx, err := Begin(ctx, repo, "prepare-wrong-phase")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		if err := tx.Prepare(ctx, []string{"a.txt"}); err != nil {
			t.Fatal(err)
		}
		if err := tx.IsolateUnstaged(ctx, []string{"a.txt"}); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.Prepare(ctx, []string{"a.txt"}), PhaseIsolating)
	})

	t.Run("partial materialization failure", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "base\n")
		stage(t, repo, "a.txt")
		writeTestFile(t, root, "a.txt", "base\nunstaged\n")
		tx, err := Begin(ctx, repo, "obstructed-partial")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		if err := os.MkdirAll(tx.reconcileDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		basePath := filepath.Join(tx.reconcileDir(), "base")
		if err := os.WriteFile(basePath, []byte("blocked\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		indexBefore := fileSHA(t, repo.IndexPath)
		if err := tx.Prepare(ctx, []string{"a.txt"}); err == nil {
			t.Fatal("Prepare accepted an obstructed partial base directory")
		}
		if _, err := os.Lstat(basePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("aborted preparation retained private base evidence: %v", err)
		}
		if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("aborted preparation left a journal: %v", err)
		}
		if got := readTestFile(t, root, "a.txt"); got != "base\nunstaged\n" {
			t.Fatalf("aborted preparation changed the worktree: %q", got)
		}
		if got := fileSHA(t, repo.IndexPath); got != indexBefore {
			t.Fatalf("aborted preparation changed the index: %s -> %s", indexBefore, got)
		}
	})

	t.Run("object store obstruction", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx, err := Begin(ctx, repo, "obstructed-objects")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		if err := os.MkdirAll(tx.reconcileDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tx.objectsDir(), []byte("blocked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := tx.Prepare(ctx, []string{"a.txt"}); err == nil {
			t.Fatal("Prepare accepted an obstructed private object directory")
		}
		if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("aborted preparation left a journal: %v", err)
		}
	})

	t.Run("cleanup failure retains journal", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx, err := Begin(ctx, repo, "prepare-cleanup-failure")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		blockTransactionCleanup(t, tx.Dir)
		if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
			t.Fatal(err)
		}

		err = tx.Prepare(ctx, []string{"a.txt"})
		if err == nil || !strings.Contains(err.Error(), "cleanup of unmutated preparation failed") {
			t.Fatalf("Prepare error = %v, want the cleanup failure to be wrapped", err)
		}
		if journal := mustReadJournal(t, journalPath(t, repo)); journal.Phase != PhasePrepared {
			t.Fatalf("retained journal phase = %q, want %q", journal.Phase, PhasePrepared)
		}
	})
}

func TestIsolateUnstagedRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("index drift", func(t *testing.T) {
		root, tx := partialPrepared(t, "isolate-index-drift")
		writeTestFile(t, root, "b.txt", "foreign\n")
		stage(t, *tx.Repo, "b.txt")
		requireRecovery(t, tx.IsolateUnstaged(ctx, []string{"a.txt"}), "effective index changed")
		if tx.phase != PhasePrepared {
			t.Fatalf("phase = %q, want %q", tx.phase, PhasePrepared)
		}
	})

	t.Run("worktree drift", func(t *testing.T) {
		root, tx := partialPrepared(t, "isolate-worktree-drift")
		writeTestFile(t, root, "a.txt", "drifted\n")
		requireRecovery(t, tx.IsolateUnstaged(ctx, []string{"a.txt"}), "content changed")
	})

	t.Run("journal write failure", func(t *testing.T) {
		_, tx := partialPrepared(t, "isolate-journal-write")
		restore := phaseBlockJournal(t, tx)
		defer restore()
		requirePlainFailure(t, tx.IsolateUnstaged(ctx, []string{"a.txt"}), "")
		if tx.phase != PhasePrepared {
			t.Fatalf("phase = %q, want %q", tx.phase, PhasePrepared)
		}
	})

	t.Run("missing recorded permission", func(t *testing.T) {
		_, tx := partialPrepared(t, "isolate-missing-perm")
		// A nil permission map skips the pre-isolation permission comparison and
		// reaches the permFor refusal that guards publication.
		tx.Original.Perms = nil
		requireRecovery(t, tx.IsolateUnstaged(ctx, []string{"a.txt"}), "no recorded permission")
		requireJournalPhase(t, tx, PhaseIsolating)
	})

	t.Run("unavailable staged base", func(t *testing.T) {
		_, tx := partialPrepared(t, "isolate-missing-base")
		tx.partials[0].BaseOID = strings.Repeat("0", 40)
		requireRecovery(t, tx.IsolateUnstaged(ctx, []string{"a.txt"}), "preserved")
		requireJournalPhase(t, tx, PhaseIsolating)
	})

	t.Run("wrong phase", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "isolate-wrong-phase")
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.IsolateUnstaged(ctx, phaseMatched), PhaseRunning)
	})
}

func TestStartTasksRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("phase", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "start-wrong-phase")
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.StartTasks(ctx), "does not allow this operation")
	})

	t.Run("worktree drift", func(t *testing.T) {
		root, _, tx := phasePrepared(t, "start-worktree-drift")
		writeTestFile(t, root, "a.txt", "drifted\n")
		requireRecovery(t, tx.StartTasks(ctx), "content changed")
		if tx.phase != PhasePrepared {
			t.Fatalf("phase = %q, want %q", tx.phase, PhasePrepared)
		}
	})
}

func TestRestageRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("protected drift", func(t *testing.T) {
		root, tx := runningTransaction(t, "restage-protected-drift")
		writeTestFile(t, root, "b.txt", "foreign\n")
		stage(t, *tx.Repo, "b.txt")
		requireRecovery(t, tx.Restage(ctx, phaseMatched), "effective index changed")
		if tx.phase != PhaseRunning {
			t.Fatalf("phase = %q, want %q", tx.phase, PhaseRunning)
		}
	})

	t.Run("worktree drift", func(t *testing.T) {
		root, tx := runningTransaction(t, "restage-worktree-drift")
		writeTestFile(t, root, "a.txt", "drifted\n")
		requireRecovery(t, tx.Restage(ctx, phaseMatched), "content changed")
	})

	t.Run("index mode mismatch", func(t *testing.T) {
		requireFileMode(t)
		root, _, tx := phasePrepared(t, "restage-index-mode")
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, root, "a.txt", "task output\n")
		if err := os.Chmod(filepath.Join(root, "a.txt"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := tx.ObserveTasks(ctx); err != nil {
			t.Fatal(err)
		}
		// The transaction still expects the executable mode it observed, but Git
		// now ignores core.filemode and records 100644 while restaging.
		runGit(t, *tx.Repo, "config", "core.filemode", "false")
		backupBefore := fileSHA(t, tx.backupPath)

		requireRecovery(t, tx.Restage(ctx, phaseMatched), `index mode for "a.txt" is 100644, want 100755`)
		requireJournalPhase(t, tx, PhaseRestaging)
		if got := fileSHA(t, tx.backupPath); got != backupBefore {
			t.Fatalf("mode refusal changed the index backup: %s -> %s", backupBefore, got)
		}
	})

	t.Run("journal write failure", func(t *testing.T) {
		_, tx := runningTransaction(t, "restage-journal-write")
		restore := phaseBlockJournal(t, tx)
		defer restore()
		requirePlainFailure(t, tx.Restage(ctx, phaseMatched), "")
		if tx.phase != PhaseRunning {
			t.Fatalf("phase = %q, want %q", tx.phase, PhaseRunning)
		}
	})

	t.Run("non-regular backup", func(t *testing.T) {
		tx, requireUnchanged := observedTaskTransaction(t, "restage-backup-nonregular")
		if err := os.Remove(tx.backupPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(tx.backupPath, 0o700); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.Restage(ctx, phaseMatched), "is not a regular file")
		requireUnchanged()
		if info, err := os.Lstat(tx.backupPath); err != nil || !info.IsDir() {
			t.Fatalf("backup evidence = %v, %v; want the obstructing directory", info, err)
		}
	})

	t.Run("backup symlink to the original index", func(t *testing.T) {
		requireSymlinks(t)
		tx, requireUnchanged := observedTaskTransaction(t, "restage-backup-symlink")
		if err := os.Remove(tx.backupPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tx.IndexPath, tx.backupPath); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.Restage(ctx, phaseMatched), "is not a regular file")
		requireUnchanged()
		if got, err := os.Readlink(tx.backupPath); err != nil || got != tx.IndexPath {
			t.Fatalf("backup link = %q, %v; want %q", got, err, tx.IndexPath)
		}
	})

	t.Run("modified backup", func(t *testing.T) {
		tx, requireUnchanged := observedTaskTransaction(t, "restage-backup-modified")
		if err := os.WriteFile(tx.backupPath, []byte("damaged backup\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		damaged := fileSHA(t, tx.backupPath)
		requireRecovery(t, tx.Restage(ctx, phaseMatched), "does not match the original index")
		requireUnchanged()
		if got := fileSHA(t, tx.backupPath); got != damaged {
			t.Fatalf("refusal changed the damaged backup: %s -> %s", damaged, got)
		}
	})

	t.Run("unreadable backup", func(t *testing.T) {
		tx, requireUnchanged := observedTaskTransaction(t, "restage-backup-unreadable")
		if err := os.Chmod(tx.backupPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(tx.backupPath, 0o600) })
		requireUnreadableFile(t, tx.backupPath)
		requireRecovery(t, tx.Restage(ctx, phaseMatched), "cannot be read")
		requireUnchanged()
	})

	t.Run("missing backup", func(t *testing.T) {
		tx, requireUnchanged := observedTaskTransaction(t, "restage-backup-missing")
		if err := os.Remove(tx.backupPath); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.Restage(ctx, phaseMatched), "is missing")
		requireUnchanged()
		if _, err := os.Lstat(tx.backupPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing backup evidence was recreated: %v", err)
		}
	})
}

// TestVerifyUnrelatedIndexRefusals exercises the guard directly with distinct
// expected and actual snapshots, so Restage's earlier backup validation does not
// hide these branches.
func TestVerifyUnrelatedIndexRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("unreadable backup", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "unrelated-unreadable-backup")
		if err := os.Remove(tx.backupPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(tx.backupPath, 0o700); err != nil {
			t.Fatal(err)
		}
		requirePlainFailure(t, tx.verifyUnrelatedIndex(ctx), "command exited with status")
	})

	t.Run("changed unrelated entry", func(t *testing.T) {
		root, _, tx := phasePrepared(t, "unrelated-changed-entry")
		writeTestFile(t, root, "b.txt", "changed elsewhere\n")
		runGitIndex(t, *tx.Repo, tx.IndexPath, "--literal-pathspecs", "add", "--", "b.txt")
		requireRecovery(t, tx.verifyUnrelatedIndex(ctx), "changed outside the matched set")
	})

	t.Run("gained unrelated entry", func(t *testing.T) {
		root, _, tx := phasePrepared(t, "unrelated-gained-entry")
		writeTestFile(t, root, "c.txt", "added elsewhere\n")
		runGitIndex(t, *tx.Repo, tx.IndexPath, "--literal-pathspecs", "add", "--", "c.txt")
		requireRecovery(t, tx.verifyUnrelatedIndex(ctx), `gained the unrelated entry "c.txt"`)
	})
}

func TestRestoreUnstagedRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("protected drift", func(t *testing.T) {
		root, tx := runningTransaction(t, "restore-protected-drift")
		if err := tx.Restage(ctx, phaseMatched); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, root, "c.txt", "foreign\n")
		stage(t, *tx.Repo, "c.txt")
		requireRecovery(t, tx.RestoreUnstaged(ctx), "effective index changed")
	})

	t.Run("journal write failure", func(t *testing.T) {
		_, tx := runningTransaction(t, "restore-journal-write")
		if err := tx.Restage(ctx, phaseMatched); err != nil {
			t.Fatal(err)
		}
		restore := phaseBlockJournal(t, tx)
		defer restore()
		requirePlainFailure(t, tx.RestoreUnstaged(ctx), "")
		if tx.phase != PhaseRestaging {
			t.Fatalf("phase = %q, want %q", tx.phase, PhaseRestaging)
		}
	})

	t.Run("missing recorded permission", func(t *testing.T) {
		root, tx := partialPrepared(t, "restore-missing-perm")
		if err := tx.IsolateUnstaged(ctx, []string{"a.txt"}); err != nil {
			t.Fatal(err)
		}
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, root, "a.txt", partialFormatted)
		if err := tx.ObserveTasks(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Restage(ctx, []string{"a.txt"}); err != nil {
			t.Fatal(err)
		}
		// A nil permission map skips the pre-restore permission comparison and
		// reaches the permFor refusal that guards publication.
		tx.Verified.Perms = nil
		requireRecovery(t, tx.RestoreUnstaged(ctx), "no recorded permission")
		requireJournalPhase(t, tx, PhaseRestoring)
	})
}

func TestVerifyReportsWorktreeDrift(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, tx := runningTransaction(t, "verify-worktree-drift")
	if err := tx.Restage(ctx, phaseMatched); err != nil {
		t.Fatal(err)
	}
	if err := tx.RestoreUnstaged(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "drifted after restore\n")
	requireRecovery(t, tx.Verify(ctx, phaseMatched), "content changed")
	requireJournalPhase(t, tx, PhaseVerifying)
}

func TestCommitCleanupFailureRetainsEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, repo, tx := phaseVerified(t, "commit-cleanup-failure")
	blockTransactionCleanup(t, tx.Dir)

	requirePlainFailure(t, tx.Commit(ctx), "")
	if journal := mustReadJournal(t, journalPath(t, repo)); journal.Phase != PhaseCommitted {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, PhaseCommitted)
	}
	if _, err := os.Lstat(tx.Dir); err != nil {
		t.Fatalf("failed cleanup removed the transaction directory: %v", err)
	}
	// RemoveAll may already have removed individual files before it reached the
	// obstructed child; the journal outside the directory is the durable record.
	if _, err := os.Lstat(journalPath(t, repo)); err != nil {
		t.Fatalf("failed cleanup removed the journal: %v", err)
	}
}

func TestRollbackRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("worktree drift", func(t *testing.T) {
		root, _, tx := phasePrepared(t, "rollback-worktree-drift")
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, root, "a.txt", "drifted\n")
		requireRecovery(t, tx.Rollback(ctx, errors.New("task failed")), "content changed")
		if tx.phase != PhaseRunning {
			t.Fatalf("phase = %q, want %q", tx.phase, PhaseRunning)
		}
		if _, err := os.Lstat(tx.backupPath); err != nil {
			t.Fatalf("refused rollback removed the backup: %v", err)
		}
	})

	t.Run("cleanup failure", func(t *testing.T) {
		root, _, tx := phasePrepared(t, "rollback-cleanup-failure")
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, root, "a.txt", "task output\n")
		if err := tx.ObserveTasks(ctx); err != nil {
			t.Fatal(err)
		}
		blockTransactionCleanup(t, tx.Dir)
		requirePlainFailure(t, tx.Rollback(ctx, errors.New("task failed")), "")
		requireJournalPhase(t, tx, PhaseRestoring)
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("rollback worktree = %q, want the exact original", got)
		}
		if _, err := os.Lstat(tx.Dir); err != nil {
			t.Fatalf("failed cleanup removed the transaction directory: %v", err)
		}
	})

	t.Run("after commit", func(t *testing.T) {
		root, _, tx := phaseVerified(t, "rollback-after-commit")
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx, errors.New("late failure")); err != nil {
			t.Fatalf("Rollback after Commit = %v, want idempotent nil", err)
		}
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("finished rollback changed the worktree: %q", got)
		}
	})
}

func TestTransactionEvidenceFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("invalid matched set", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "evidence-invalid-matched")
		if err := tx.IsolateUnstaged(ctx, []string{"../escape"}); err == nil {
			t.Fatal("IsolateUnstaged accepted an escaping matched path")
		}
	})

	t.Run("canceled head and branch", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "evidence-canceled-head")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := tx.currentHead(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("currentHead(canceled) = %v, want context.Canceled", err)
		}
		if _, err := tx.currentBranch(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("currentBranch(canceled) = %v, want context.Canceled", err)
		}
	})

	t.Run("index evidence", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "evidence-index")
		tx.IndexSHA256 = strings.Repeat("0", 64)
		requireRecovery(t, tx.backupIndex(), "changed while preparing")
		tx.IndexPath = t.TempDir()
		if err := tx.backupIndex(); err == nil {
			t.Fatal("backupIndex accepted a directory as the effective index")
		}
		if err := tx.verifyUnrelatedIndex(ctx); err == nil {
			t.Fatal("verifyUnrelatedIndex accepted a directory as the effective index")
		}

		// A backup path that cannot be inspected at all is a recovery refusal. An
		// embedded NUL is rejected by Lstat on every platform, whereas a path below
		// a regular file is reported as not-existing on Windows (ENOTDIR maps to
		// ENOENT there), which would take the missing branch instead.
		original := tx.backupPath
		tx.backupPath = filepath.Join(t.TempDir(), "index\x00.backup")
		requireRecovery(t, tx.verifyIndexBackup(), "cannot be inspected")
		tx.backupPath = original
	})

	t.Run("worktree verification", func(t *testing.T) {
		root, _, tx := phasePrepared(t, "evidence-worktree")
		aPath := filepath.Join(root, "a.txt")
		if err := os.Rename(aPath, filepath.Join(root, "a.original")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(aPath, 0o700); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.verifyMatchedWorktree(ctx, tx.Verified), "not a regular file")
		if err := os.Remove(aPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(root, "a.original"), aPath); err != nil {
			t.Fatal(err)
		}

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := tx.verifyMatchedWorktree(canceled, tx.Verified); !errors.Is(err, context.Canceled) {
			t.Fatalf("verifyMatchedWorktree(canceled) = %v, want context.Canceled", err)
		}

		tx.modesOn = true
		modes := cloneCheckpoint(tx.Verified)
		modes.Modes["a.txt"] = "100755"
		requireRecovery(t, tx.verifyMatchedWorktree(ctx, modes), "mode changed")
		tx.modesOn = false

		perms := cloneCheckpoint(tx.Verified)
		perms.Perms["a.txt"] = "600"
		requireRecovery(t, tx.verifyMatchedWorktree(ctx, perms), "permissions changed")
	})

	t.Run("protected cancellation", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "evidence-protected-canceled")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := tx.checkProtected(canceled, tx.Original); !errors.Is(err, context.Canceled) {
			t.Fatalf("checkProtected(canceled) = %v, want context.Canceled", err)
		}
	})
}

func TestObserveTasksReportsUnreadableWorktree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, _, tx := phasePrepared(t, "observe-unreadable-worktree")
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	matched := filepath.Join(root, "a.txt")
	if err := os.Chmod(matched, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(matched, 0o644) })
	requireUnreadableFile(t, matched)
	requirePlainFailure(t, tx.ObserveTasks(ctx), "command exited with status")
	if tx.phase != PhaseRunning {
		t.Fatalf("phase = %q, want %q", tx.phase, PhaseRunning)
	}
}

func TestCheckProtectedReportsUnreadableEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("index", func(t *testing.T) {
		_, repo, tx := phasePrepared(t, "protected-unreadable-index")
		if err := os.Chmod(repo.IndexPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(repo.IndexPath, 0o644) })
		requireUnreadableFile(t, repo.IndexPath)
		if err := tx.checkProtected(ctx, tx.Original); err == nil {
			t.Fatal("checkProtected accepted an unreadable effective index")
		}
	})

	t.Run("merge metadata", func(t *testing.T) {
		_, repo, tx := phasePrepared(t, "protected-unreadable-merge")
		if err := os.Mkdir(filepath.Join(repo.GitDir, "MERGE_HEAD"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := tx.checkProtected(ctx, tx.Original); err == nil {
			t.Fatal("checkProtected accepted a non-file MERGE_HEAD")
		}
	})
}

func TestCleanupFailures(t *testing.T) {
	t.Parallel()
	t.Run("sync failure", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "cleanup-sync-failure")
		txnParent := filepath.Join(t.TempDir(), "txn")
		if err := os.MkdirAll(txnParent, 0o700); err != nil {
			t.Fatal(err)
		}
		tx.Dir = filepath.Join(txnParent, "unused")
		if err := os.Chmod(txnParent, 0o111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(txnParent, 0o755) })
		requireUnwritableDirectory(t, txnParent)
		if err := tx.cleanup(); err == nil {
			t.Fatal("cleanup succeeded when its transaction parent could not be opened")
		}
	})

	t.Run("journal removal failure", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "cleanup-journal-removal")
		if err := os.Remove(tx.journalPath); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(tx.journalPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tx.journalPath, "keep"), []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := tx.cleanup(); err == nil {
			t.Fatal("cleanup accepted a directory at the journal path")
		}
		if _, err := os.Lstat(tx.journalPath); err != nil {
			t.Fatalf("failed cleanup removed the obstructed journal path: %v", err)
		}
	})
}
