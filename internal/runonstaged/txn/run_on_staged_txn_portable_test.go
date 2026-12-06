package txn

// Portable deterministic coverage for the transaction lifecycle failure paths in
// run_on_staged_txn.go and the mode-respected empty-result proof in
// run_on_staged_empty.go. Each fixture is a disposable repository under
// t.TempDir. Real faulty input is preferred; where an operating-system refusal
// cannot be reproduced on every host the narrow production seam is replaced for
// a single call and restored. These tests stay sequential because they swap a
// package-level seam or environment variable for the duration of the call.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// replaceSeam swaps a package-level seam and returns the restore function.
func replaceSeam[T any](target *T, value T) func() {
	previous := *target
	*target = value
	return func() { *target = previous }
}

// TestBeginFilesystemSeamFailures drives every Begin failure that follows an
// otherwise valid metadata layout: root creation, the index digest, the
// write-ahead journal, and the index backup read.
func TestBeginFilesystemSeamFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("metadata root creation", func(t *testing.T) {
		_, repo := testRepo(t)
		defer replaceSeam(&mkdirAllFn, func(string, os.FileMode) error {
			return errors.New("injected metadata root failure")
		})()
		if _, err := Begin(ctx, repo, "seam-mkdir-root"); err == nil || !strings.Contains(err.Error(), "injected metadata root failure") {
			t.Fatalf("Begin = %v, want the injected metadata root failure", err)
		}
	})

	t.Run("index digest", func(t *testing.T) {
		_, repo := testRepo(t)
		defer replaceSeam(&hashFileFn, func(string) (string, error) {
			return "", errors.New("injected index digest failure")
		})()
		if _, err := Begin(ctx, repo, "seam-index-digest"); err == nil || !strings.Contains(err.Error(), "injected index digest failure") {
			t.Fatalf("Begin = %v, want the injected index digest failure", err)
		}
	})

	t.Run("prepared journal", func(t *testing.T) {
		_, repo := testRepo(t)
		defer replaceSeam(&persistJournalFn, func(string, Journal) error {
			return errors.New("injected prepared journal failure")
		})()
		if _, err := Begin(ctx, repo, "seam-prepared-journal"); err == nil || !strings.Contains(err.Error(), "injected prepared journal failure") {
			t.Fatalf("Begin = %v, want the injected prepared journal failure", err)
		}
	})

	t.Run("index backup read", func(t *testing.T) {
		_, repo := testRepo(t)
		defer replaceSeam(&readFileFn, func(path string) ([]byte, error) {
			if path == repo.IndexPath {
				return nil, errors.New("injected index backup read failure")
			}
			return os.ReadFile(path)
		})()
		if _, err := Begin(ctx, repo, "seam-index-backup"); err == nil || !strings.Contains(err.Error(), "injected index backup read failure") {
			t.Fatalf("Begin = %v, want the injected index backup read failure", err)
		}
	})
}

// TestPreparePortableFailures covers the Prepare refusals that do not depend on
// POSIX permissions: a nonregular matched path, the platform mode probe, and the
// joined mode comparison under a simulated core.filemode=true platform.
func TestPreparePortableFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("nonregular worktree path", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "original\n")
		stage(t, repo, "a.txt")
		absolute := filepath.Join(root, "a.txt")
		if err := os.Remove(absolute); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(absolute, 0o755); err != nil {
			t.Fatal(err)
		}
		tx, err := Begin(ctx, repo, "prepare-nonregular-path")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		requireRecovery(t, tx.Prepare(ctx, phaseMatched), "not a regular file")
	})

	t.Run("mode probe failure", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "original\n")
		stage(t, repo, "a.txt")
		tx, err := Begin(ctx, repo, "prepare-mode-probe")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		defer replaceSeam(&fileModeFn, func(*Transaction, context.Context) (bool, error) {
			return false, errors.New("injected mode probe failure")
		})()
		requirePlainFailure(t, tx.Prepare(ctx, phaseMatched), "injected mode probe failure")
	})

	t.Run("mode respected matching worktree", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "original\n")
		stage(t, repo, "a.txt")
		tx, err := Begin(ctx, repo, "prepare-mode-matching")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		defer replaceSeam(&fileModeFn, func(*Transaction, context.Context) (bool, error) {
			return true, nil
		})()
		if err := tx.Prepare(ctx, phaseMatched); err != nil {
			t.Fatalf("Prepare = %v, want success", err)
		}
		if !tx.modesOn {
			t.Fatal("modesOn = false, want the injected mode rule respected")
		}
	})

	t.Run("unstaged executable bit change", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "original\n")
		stage(t, repo, "a.txt")
		oid := indexOID(t, repo, "a.txt")
		runGit(t, repo, "update-index", "--add", "--cacheinfo", "100755,"+oid+",a.txt")
		if got := indexMode(t, repo, "a.txt"); got != "100755" {
			t.Fatalf("staged mode = %q, want 100755", got)
		}
		tx, err := Begin(ctx, repo, "prepare-mode-change")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		defer replaceSeam(&fileModeFn, func(*Transaction, context.Context) (bool, error) {
			return true, nil
		})()
		requireRecovery(t, tx.Prepare(ctx, phaseMatched), "unstaged executable-bit change")
	})
}

// TestPrepareCleanupFailureWrapsRefusal proves a failed preparation that also
// cannot clean up reports both causes while retaining the durable journal.
func TestPrepareCleanupFailureWrapsRefusal(t *testing.T) {
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	stage(t, repo, "a.txt")
	tx, err := Begin(ctx, repo, "prepare-cleanup-refusal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	// An embedded NUL makes RemoveAll fail on every platform, so the deferred
	// cleanup failure is genuine rather than permission dependent.
	tx.Dir = filepath.Join(t.TempDir(), "nul\x00dir")
	err = tx.Prepare(ctx, phaseMatched)
	if err == nil || !strings.Contains(err.Error(), "cleanup of unmutated preparation failed") {
		t.Fatalf("Prepare = %v, want the cleanup failure to be wrapped", err)
	}
	if journal := mustReadJournal(t, journalPath(t, repo)); journal.Phase != PhasePrepared {
		t.Fatalf("retained journal phase = %q, want %q", journal.Phase, PhasePrepared)
	}
}

// TestObserveTasksPortableFailures covers the two ObserveTasks evidence
// failures: a nonregular matched path and a hash-object snapshot failure.
func TestObserveTasksPortableFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("nonregular worktree path", func(t *testing.T) {
		root, _, tx := phasePrepared(t, "observe-nonregular-path")
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		absolute := filepath.Join(root, "a.txt")
		if err := os.Remove(absolute); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(absolute, 0o755); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.ObserveTasks(ctx), "not a regular file")
	})

	t.Run("worktree snapshot failure", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "observe-snapshot-failure")
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		fakeGitAt(t, "fail-at", fakeGitCommand("hash-object"), 1, nil)
		requirePlainFailure(t, tx.ObserveTasks(ctx), "hash worktree path")
	})
}

// TestRestageIndexModeVerification proves Restage rejects an index mode that no
// longer matches the verified worktree mode when the platform respects modes.
func TestRestageIndexModeVerification(t *testing.T) {
	ctx := context.Background()
	_, repo, tx := phasePrepared(t, "restage-index-mode")
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	tx.modesOn = true
	oid := indexOID(t, repo, "a.txt")
	runGit(t, repo, "update-index", "--add", "--cacheinfo", "100755,"+oid+",a.txt")
	if got := indexMode(t, repo, "a.txt"); got != "100755" {
		t.Fatalf("staged mode = %q, want 100755", got)
	}
	// Adopt the new index bytes as the verified checkpoint so the earlier
	// protected-index comparison still passes and the mode check is reached.
	tx.Verified.IndexSHA256 = indexSnapshot(t, tx)
	requireRecovery(t, tx.Restage(ctx, phaseMatched), `index mode for "a.txt" is 100755, want 100644`)
}

// TestPathsToRestageDetectsModeOnlyChange covers the mode-only short-circuit:
// unchanged content still restages when the verified Git mode moved.
func TestPathsToRestageDetectsModeOnlyChange(t *testing.T) {
	tx := &Transaction{matched: []string{"a.txt"}, modesOn: true}
	tx.Original.OIDs = map[string]string{"a.txt": "same"}
	tx.Original.Modes = map[string]string{"a.txt": "100644"}
	tx.Verified.Modes = map[string]string{"a.txt": "100755"}
	got := tx.pathsToRestage(map[string]string{"a.txt": "same"})
	if len(got) != 1 || got[0] != "a.txt" {
		t.Fatalf("pathsToRestage = %v, want [a.txt]", got)
	}
}

// TestRestoreUnstagedPermMismatch proves the post-restore permission proof
// refuses a snapshot whose permissions drifted from the prepared postimages.
func TestRestoreUnstagedPermMismatch(t *testing.T) {
	ctx := context.Background()
	root, tx := partialPrepared(t, "restore-perm-mismatch")
	if err := tx.IsolateUnstaged(ctx, phaseMatched); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", partialFormatted)
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, phaseMatched); err != nil {
		t.Fatal(err)
	}
	original := snapshotWorktreeFn
	snapshotWorktreeFn = func(t *Transaction, ctx context.Context, paths []string) (worktreeSnapshot, error) {
		snapshot, err := original(t, ctx, paths)
		if err != nil {
			return snapshot, err
		}
		for path := range snapshot.Perms {
			snapshot.Perms[path] = "0"
			break
		}
		return snapshot, nil
	}
	defer func() { snapshotWorktreeFn = original }()
	requireRecovery(t, tx.RestoreUnstaged(ctx), "permissions do not match")
}

// TestBackupReadSeamFailure proves verifyIndexBackup reports an unreadable
// backup even after the backup passed the regular-file check.
func TestBackupReadSeamFailure(t *testing.T) {
	_, _, tx := phasePrepared(t, "backup-read-seam")
	defer replaceSeam(&readFileFn, func(path string) ([]byte, error) {
		if path == tx.backupPath {
			return nil, errors.New("injected backup read failure")
		}
		return os.ReadFile(path)
	})()
	requireRecovery(t, tx.verifyIndexBackup(), "cannot be read")
}

// TestCleanupPortableFailures covers the two cleanup refusals without POSIX
// permissions: a transaction directory RemoveAll rejects and a parent sync that
// fails after a successful removal.
func TestCleanupPortableFailures(t *testing.T) {
	t.Run("transaction directory removal", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "cleanup-directory-removal")
		tx.Dir = filepath.Join(t.TempDir(), "nul\x00dir")
		if err := tx.cleanup(); err == nil {
			t.Fatal("cleanup accepted an invalid transaction directory")
		}
	})

	t.Run("transaction parent sync", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "cleanup-parent-sync")
		defer replaceSeam(&syncDirIfExistsFn, func(string) error {
			return errors.New("injected parent sync failure")
		})()
		err := tx.cleanup()
		if err == nil || !strings.Contains(err.Error(), "injected parent sync failure") {
			t.Fatalf("cleanup = %v, want the injected parent sync failure", err)
		}
	})
}

// TestCommitCleanupFailure covers the Commit cleanup refusal.
func TestCommitCleanupFailure(t *testing.T) {
	ctx := context.Background()
	_, _, tx := phaseVerified(t, "commit-cleanup-portable")
	tx.Dir = filepath.Join(t.TempDir(), "nul\x00dir")
	requirePlainFailure(t, tx.Commit(ctx), "")
}

// TestRollbackCleanupFailure covers the Rollback cleanup refusal.
func TestRollbackCleanupFailure(t *testing.T) {
	ctx := context.Background()
	_, _, tx := phasePrepared(t, "rollback-cleanup-portable")
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	defer replaceSeam(&syncDirIfExistsFn, func(string) error {
		return errors.New("injected parent sync failure")
	})()
	requirePlainFailure(t, tx.Rollback(ctx, errors.New("injected task failure")), "injected parent sync failure")
}

// TestRollbackPermMismatch proves Rollback refuses when the restored
// permissions no longer equal the exact original record. A recorded setuid bit
// that the host cannot carry is a deterministic, portable mismatch.
func TestRollbackPermMismatch(t *testing.T) {
	ctx := context.Background()
	_, _, tx := phasePrepared(t, "rollback-perm-mismatch")
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	tx.Original.Perms["a.txt"] = "4755"
	requireRecovery(t, tx.Rollback(ctx, errors.New("injected task failure")), "permissions")
}

// TestRefuseEmptyStagedResultWithModesOn covers the mode-respected branch of the
// empty-result proof: the same refusal applies when the platform tracks modes.
func TestRefuseEmptyStagedResultWithModesOn(t *testing.T) {
	_, _, tx, _ := emptyResultFixture(t, "empty-result-modes-on")
	tx.modesOn = true
	if err := tx.Restage(context.Background(), phaseMatched); !errors.Is(err, ErrEmptyStagedResult) {
		t.Fatalf("Restage error = %v, want ErrEmptyStagedResult", err)
	}
}
