package txn

// These tests cover the recovery-required and refusal branches of reconcile.go.
// Every fixture is a disposable Git repository; private object stores and
// transaction checkpoints are mutated only inside the transaction directory.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// privateObjectPath resolves the loose object location inside the
// transaction-private object store.
func privateObjectPath(txn *Transaction, oid string) string {
	return filepath.Join(txn.objectsDir(), oid[:2], oid[2:])
}

// requireNoTemporaryRestoreArtifacts proves that a refused restore never leaves
// a same-directory staging file behind.
func requireNoTemporaryRestoreArtifacts(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".run-on-staged-restore-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary restore artifacts remain: %v", matches)
	}
}

// requirePrivateOriginal returns the recorded private original object ID and
// proves its transaction-private loose object exists.
func requirePrivateOriginal(t *testing.T, txn *Transaction, path string) string {
	t.Helper()
	oid := txn.Original.Worktree[path]
	if oid == "" {
		t.Fatalf("no private original snapshot recorded for %q", path)
	}
	object := privateObjectPath(txn, oid)
	if _, err := os.Stat(object); err != nil {
		t.Fatalf("private original snapshot %s: %v", object, err)
	}
	return oid
}

func TestRollbackRefusesUnavailablePrivateOriginal(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			root, repo := testRepo(t)
			writeTestFile(t, root, "a.txt", "base\n")
			stage(t, repo, "a.txt")

			txn, err := Begin(ctx, repo, "unavailable-original")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = txn.Close() })
			if err := txn.Prepare(ctx, []string{"a.txt"}); err != nil {
				t.Fatal(err)
			}

			object := privateObjectPath(txn, requirePrivateOriginal(t, txn, "a.txt"))
			switch mode {
			case "missing":
				if err := os.Remove(object); err != nil {
					t.Fatalf("remove private original snapshot: %v", err)
				}
			case "corrupt":
				if err := os.Chmod(object, 0o600); err != nil {
					t.Fatalf("unlock private original snapshot: %v", err)
				}
				if err := os.WriteFile(object, []byte("not a git object"), 0o600); err != nil {
					t.Fatalf("corrupt private original snapshot: %v", err)
				}
			}
			indexBefore := fileSHA(t, repo.IndexPath)

			if err := txn.Rollback(ctx, errors.New("task failed")); !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("Rollback error = %v, want ErrRecoveryRequired", err)
			}
			if got := readTestFile(t, root, "a.txt"); got != "base\n" {
				t.Fatalf("worktree = %q, want untouched original", got)
			}
			if got := fileSHA(t, repo.IndexPath); got != indexBefore {
				t.Fatalf("index changed on a refused rollback: %s -> %s", indexBefore, got)
			}
			if _, err := os.Lstat(journalPath(t, repo)); err != nil {
				t.Fatalf("journal was not preserved: %v", err)
			}
			if _, err := os.Lstat(txn.backupPath); err != nil {
				t.Fatalf("index backup was not preserved: %v", err)
			}
			if _, err := os.Lstat(txn.Dir); err != nil {
				t.Fatalf("transaction directory was not preserved: %v", err)
			}
			requireNoTemporaryRestoreArtifacts(t, root)
		})
	}
}

func TestRollbackRefusesInvalidPrivatePermission(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			root, repo := testRepo(t)
			writeTestFile(t, root, "a.txt", "base\n")
			stage(t, repo, "a.txt")

			txn, err := Begin(ctx, repo, "invalid-private-permission")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = txn.Close() })
			if err := txn.Prepare(ctx, []string{"a.txt"}); err != nil {
				t.Fatal(err)
			}
			requirePrivateOriginal(t, txn, "a.txt")

			switch mode {
			case "missing":
				delete(txn.Original.Perms, "a.txt")
			case "invalid":
				txn.Original.Perms["a.txt"] = "not-octal"
			}
			indexBefore := fileSHA(t, repo.IndexPath)

			if err := txn.Rollback(ctx, errors.New("task failed")); !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("Rollback error = %v, want ErrRecoveryRequired", err)
			}
			if got := readTestFile(t, root, "a.txt"); got != "base\n" {
				t.Fatalf("worktree = %q, want untouched original", got)
			}
			if got := fileSHA(t, repo.IndexPath); got != indexBefore {
				t.Fatalf("index changed on a refused rollback: %s -> %s", indexBefore, got)
			}
			if _, err := os.Lstat(journalPath(t, repo)); err != nil {
				t.Fatalf("journal was not preserved: %v", err)
			}
			if _, err := os.Lstat(txn.Dir); err != nil {
				t.Fatalf("transaction directory was not preserved: %v", err)
			}
			requireNoTemporaryRestoreArtifacts(t, root)
		})
	}
}

func TestRestoreBlobRefusesUnsafeOrDriftedDestination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)

	txn, err := Begin(ctx, repo, "restore-destination-guards")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })

	writeTestFile(t, root, "source.txt", "prepared postimage\n")
	oid, err := txn.rawOID(ctx, "source.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "checkpoint.txt", "checkpoint\n")
	checkpointOID, err := txn.rawOID(ctx, "checkpoint.txt", false)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("missing destination with checkpoint", func(t *testing.T) {
		dest := "missing-destination.txt"
		absolute := filepath.Join(root, dest)
		err := txn.restoreBlob(ctx, oid, dest, 0o644, checkpointOID)
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("restoreBlob error = %v, want ErrRecoveryRequired", err)
		}
		if _, err := os.Lstat(absolute); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination grew on a refusal: %v", err)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
	})

	t.Run("existing destination without checkpoint", func(t *testing.T) {
		dest := "existing-destination.txt"
		writeTestFile(t, root, dest, "present\n")
		err := txn.restoreBlob(ctx, oid, dest, 0o644, "")
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("restoreBlob error = %v, want ErrRecoveryRequired", err)
		}
		if got := readTestFile(t, root, dest); got != "present\n" {
			t.Fatalf("destination = %q, want untouched", got)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
	})

	t.Run("unsafe directory destination", func(t *testing.T) {
		dest := "unsafe-destination"
		absolute := filepath.Join(root, dest)
		if err := os.Mkdir(absolute, 0o755); err != nil {
			t.Fatal(err)
		}
		err := txn.restoreBlob(ctx, oid, dest, 0o644, "")
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("restoreBlob error = %v, want ErrRecoveryRequired", err)
		}
		info, err := os.Lstat(absolute)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			t.Fatalf("unsafe destination was replaced: mode %v", info.Mode())
		}
		requireNoTemporaryRestoreArtifacts(t, root)
	})

	t.Run("drifted destination", func(t *testing.T) {
		dest := "drifted-destination.txt"
		writeTestFile(t, root, dest, "drifted\n")
		err := txn.restoreBlob(ctx, oid, dest, 0o644, checkpointOID)
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("restoreBlob error = %v, want ErrRecoveryRequired", err)
		}
		if got := readTestFile(t, root, dest); got != "drifted\n" {
			t.Fatalf("destination = %q, want untouched drift", got)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
	})

	t.Run("unavailable private postimage", func(t *testing.T) {
		dest := "unavailable-postimage.txt"
		writeTestFile(t, root, dest, "stable\n")
		missingOID := strings.Repeat("0", 40)
		err := txn.restoreBlob(ctx, missingOID, dest, 0o644, "")
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("restoreBlob error = %v, want ErrRecoveryRequired", err)
		}
		if got := readTestFile(t, root, dest); got != "stable\n" {
			t.Fatalf("destination = %q, want untouched", got)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
	})
}

func TestRestoreOriginalWorktreeSkipsExactFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base a\n")
	writeTestFile(t, root, "b.txt", "base b\n")
	stage(t, repo, "a.txt", "b.txt")

	txn, err := Begin(ctx, repo, "exact-unchanged-files")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(ctx, []string{"a.txt", "b.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "task output\n")
	if err := txn.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(filepath.Join(root, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	indexBefore := fileSHA(t, repo.IndexPath)

	if err := txn.Rollback(ctx, errors.New("task failed")); err != nil {
		t.Fatalf("Rollback error = %v, want success", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != "base a\n" {
		t.Fatalf("changed path = %q, want exact original", got)
	}
	if got := readTestFile(t, root, "b.txt"); got != "base b\n" {
		t.Fatalf("unchanged path = %q, want exact original", got)
	}
	after, err := os.Stat(filepath.Join(root, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("rollback rewrote the exact unchanged path instead of skipping it")
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("rollback changed the index: %s -> %s", indexBefore, got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal survives a verified rollback: %v", err)
	}
	if _, err := os.Lstat(txn.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory survives a verified rollback: %v", err)
	}
	requireNoTemporaryRestoreArtifacts(t, root)
}

func TestRestoreUnstagedRefusesUnavailablePrivateCandidate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	staged := "A\n"
	unstaged := "A\nU\n"
	taskOutput := "U\nA\nU\n"

	writeTestFile(t, root, "a.txt", staged)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", unstaged)

	txn, err := Begin(ctx, repo, "unavailable-candidate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", taskOutput)
	if err := txn.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if len(txn.partials) != 1 {
		t.Fatalf("partials = %d, want 1", len(txn.partials))
	}
	candidateOID := txn.partials[0].CandidateOID
	if candidateOID == "" {
		t.Fatal("no private candidate object was recorded")
	}
	candidate := privateObjectPath(txn, candidateOID)
	if _, err := os.Stat(candidate); err != nil {
		t.Fatalf("private candidate object %s: %v", candidate, err)
	}
	if err := os.Remove(candidate); err != nil {
		t.Fatalf("remove private candidate object: %v", err)
	}

	if err := txn.RestoreUnstaged(ctx); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("RestoreUnstaged error = %v, want ErrRecoveryRequired", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != taskOutput {
		t.Fatalf("worktree = %q, want untouched task output", got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); err != nil {
		t.Fatalf("journal was not preserved: %v", err)
	}
	if _, err := os.Lstat(txn.Dir); err != nil {
		t.Fatalf("transaction directory was not preserved: %v", err)
	}
	requireNoTemporaryRestoreArtifacts(t, root)
}

func TestSyncObjectRejectsInvalidPrivateObjectIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, repo := testRepo(t)
	txn, err := Begin(ctx, repo, "invalid-private-object")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })

	for _, oid := range []string{"", "ab"} {
		if err := txn.syncObject(oid); err == nil {
			t.Fatalf("syncObject(%q) = nil, want invalid private object ID", oid)
		}
	}
	missing := strings.Repeat("0", 40)
	if err := txn.syncObject(missing); err == nil {
		t.Fatalf("syncObject(%q) = nil, want unavailable private object", missing)
	}
}

func TestSnapshotRejectsUnsafeType(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(ctx, repo, "unsafe-snapshot-type")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })

	// One coherent observation carries content, Git mode, and permissions for the
	// same regular file.
	snapshot, err := txn.snapshotWorktree(ctx, []string{"a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Worktree["a.txt"] == "" {
		t.Fatal("regular file snapshot recorded no content")
	}
	if snapshot.Modes["a.txt"] != "100644" {
		t.Fatalf("regular file mode = %q, want 100644", snapshot.Modes["a.txt"])
	}
	if snapshot.Perms["a.txt"] == "" {
		t.Fatal("regular file snapshot recorded no permission")
	}

	absolute := filepath.Join(root, "a.txt")
	if err := os.Remove(absolute); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(absolute, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.snapshotWorktree(ctx, []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("snapshotWorktree error = %v, want ErrRecoveryRequired", err)
	}
}

func TestCaptureOriginalsRejectsMissingOrChangedFingerprint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(ctx, repo, "capture-original-guards")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	txn.matched = []string{"a.txt"}

	if err := txn.captureOriginals(ctx, map[string]string{}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("captureOriginals without a fingerprint = %v, want ErrRecoveryRequired", err)
	}
	if err := txn.captureOriginals(ctx, map[string]string{"a.txt": strings.Repeat("0", 40)}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("captureOriginals with a changed fingerprint = %v, want ErrRecoveryRequired", err)
	}
}
