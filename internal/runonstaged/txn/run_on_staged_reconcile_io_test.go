package txn

// Tests-only coverage for the real Git and real-I/O failure paths in reconcile.go
// and journal.go that the existing failure suites do not reach. Every fixture is
// a disposable repository or temporary directory; private object stores and
// derived snapshot destinations are mutated only inside the transaction
// directory. No branch is forced where the platform makes the condition
// impossible to observe.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// zeroOID is a syntactically valid object ID that no fixture can contain.
func zeroOID() string {
	return strings.Repeat("0", 40)
}

// startReconcileTransaction begins a transaction on a disposable fixture and
// guarantees its lease is released when the test ends.
func startReconcileTransaction(t *testing.T, id string) (*Transaction, string) {
	t.Helper()
	root, repo := testRepo(t)
	txn, err := Begin(context.Background(), repo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	return txn, root
}

func TestPrivateGitRejectsObstructedObjectDirectoryAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("nil output reaches the discard sink", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "private-git-nil-output")
		writeTestFile(t, root, "a.txt", "base\n")
		if err := txn.privateGit(ctx, nil, nil, "hash-object", "--no-filters", "--", "a.txt"); err != nil {
			t.Fatalf("privateGit with nil output = %v, want success", err)
		}
	})

	t.Run("objects directory obstructed by a regular file", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "private-git-objects-blocked")
		if err := os.MkdirAll(txn.reconcileDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(txn.objectsDir(), []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := txn.privateGit(ctx, nil, nil, "hash-object", "--no-filters", "--", "a.txt"); err == nil {
			t.Fatal("privateGit accepted an obstructed private object directory")
		}
	})

	t.Run("canceled command returns context error", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "private-git-canceled")
		writeTestFile(t, root, "a.txt", "base\n")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := txn.privateGit(canceled, nil, nil, "hash-object", "--no-filters", "--", "a.txt"); !errors.Is(err, context.Canceled) {
			t.Fatalf("privateGit error = %v, want context.Canceled", err)
		}
	})
}

func TestRawAndFilteredOIDReportCommandFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, "raw-oid-failures")
	writeTestFile(t, root, "a.txt", "base\n")

	missing := filepath.Join(root, "missing.txt")
	if _, err := txn.filteredOID(ctx, "missing.txt", missing); err == nil {
		t.Fatal("filteredOID accepted a missing worktree file")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := txn.rawOID(canceled, "a.txt", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("rawOID error = %v, want context.Canceled", err)
	}
}

func TestWriteBlobAndMaterializeReportDestinationFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, "write-blob-destinations")
	writeTestFile(t, root, "source.txt", "postimage\n")
	oid, err := txn.rawOID(ctx, "source.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(txn.reconcileDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(txn.reconcileDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("blocked parent directory", func(t *testing.T) {
		dest := filepath.Join(blocker, "dest.raw")
		if err := txn.writeBlobTo(ctx, oid, dest); err == nil {
			t.Fatal("writeBlobTo accepted a destination below a regular file")
		}
	})

	t.Run("materialize propagates the write failure", func(t *testing.T) {
		dest := filepath.Join(blocker, "materialized.raw")
		if err := txn.materializeBlob(ctx, oid, dest); err == nil {
			t.Fatal("materializeBlob accepted a destination below a regular file")
		}
	})

	t.Run("destination is a directory", func(t *testing.T) {
		dest := filepath.Join(txn.reconcileDir(), "destination-dir")
		if err := os.Mkdir(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := txn.writeBlobTo(ctx, oid, dest); err == nil {
			t.Fatal("writeBlobTo accepted a directory as its destination")
		}
	})

	t.Run("unavailable private object", func(t *testing.T) {
		dest := filepath.Join(txn.reconcileDir(), "unavailable.raw")
		if err := txn.writeBlobTo(ctx, zeroOID(), dest); err == nil {
			t.Fatal("writeBlobTo accepted an unavailable private object")
		}
	})
}

func TestCaptureOriginalsReportsUnavailableSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, _ := startReconcileTransaction(t, "capture-unavailable-source")
	txn.matched = []string{"missing.txt"}
	err := txn.captureOriginals(ctx, map[string]string{"missing.txt": zeroOID()})
	if err == nil {
		t.Fatal("captureOriginals accepted an unavailable worktree source")
	}
	if !strings.Contains(err.Error(), "capture original worktree") {
		t.Fatalf("captureOriginals error = %v, want the capture context", err)
	}
}

func TestPreparePartialsFailureBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no matched paths", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "partials-empty")
		partials, err := txn.preparePartials(ctx, nil, nil, nil)
		if err != nil || partials != nil {
			t.Fatalf("preparePartials(empty) = %v, %v; want nil, nil", partials, err)
		}
	})

	t.Run("missing effective index", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "partials-missing-index")
		_, err := txn.preparePartials(ctx, []string{"a.txt"}, nil, nil)
		requirePlainFailure(t, err, "stat index for unstaged diff")
	})

	t.Run("unreadable effective index", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "partials-unreadable-index")
		if err := os.Mkdir(txn.IndexPath, 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := txn.preparePartials(ctx, []string{"a.txt"}, nil, nil)
		requirePlainFailure(t, err, "read index for unstaged diff")
	})

	t.Run("obstructed diff index", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "partials-blocked-index")
		writeTestFile(t, root, "a.txt", "staged\n")
		stage(t, *txn.Repo, "a.txt")
		if err := os.Mkdir(filepath.Join(txn.Dir, "diff-index"), 0o700); err != nil {
			t.Fatal(err)
		}
		before := indexSnapshot(t, txn)
		_, err := txn.preparePartials(ctx, []string{"a.txt"}, nil, nil)
		requirePlainFailure(t, err, "copy index for unstaged diff")
		requireIndexSHA(t, txn, before)
	})

	t.Run("canceled diff command", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "partials-canceled")
		writeTestFile(t, root, "a.txt", "staged\n")
		stage(t, *txn.Repo, "a.txt")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := txn.preparePartials(canceled, []string{"a.txt"}, nil, nil); err == nil {
			t.Fatal("preparePartials accepted a canceled diff command")
		}
	})

	t.Run("obstructed base directory", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "partials-base-blocked")
		writeTestFile(t, root, "a.txt", "staged\n")
		stage(t, *txn.Repo, "a.txt")
		writeTestFile(t, root, "a.txt", "staged\nunstaged\n")
		if err := os.MkdirAll(txn.reconcileDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		baseDir := filepath.Join(txn.reconcileDir(), "base")
		if err := os.WriteFile(baseDir, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		entries := map[string]IndexEntry{"a.txt": {Mode: "100644"}}
		if _, err := txn.preparePartials(ctx, []string{"a.txt"}, entries, map[string]string{"a.txt": zeroOID()}); err == nil {
			t.Fatal("preparePartials accepted an obstructed base directory")
		}
	})

	t.Run("skips non-partial matched path", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "staged\n")
		writeTestFile(t, root, "b.txt", "stable\n")
		stage(t, repo, "a.txt", "b.txt")
		writeTestFile(t, root, "a.txt", "staged\nunstaged\n")
		txn, err := Begin(ctx, repo, "partials-mixed")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = txn.Close() })

		entries := map[string]IndexEntry{
			"a.txt": {Mode: "100644"},
			"b.txt": {Mode: "100644"},
		}
		worktree := map[string]string{"a.txt": zeroOID(), "b.txt": zeroOID()}
		partials, err := txn.preparePartials(ctx, []string{"a.txt", "b.txt"}, entries, worktree)
		if err != nil {
			t.Fatal(err)
		}
		if len(partials) != 1 || partials[0].Path != "a.txt" {
			t.Fatalf("partials = %#v, want only a.txt", partials)
		}
	})

	t.Run("missing original fingerprint", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "partials-missing-original")
		writeTestFile(t, root, "a.txt", "staged\n")
		stage(t, *txn.Repo, "a.txt")
		writeTestFile(t, root, "a.txt", "staged\nunstaged\n")
		entries := map[string]IndexEntry{"a.txt": {Mode: "100644"}}
		if _, err := txn.preparePartials(ctx, []string{"a.txt"}, entries, map[string]string{}); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("preparePartials error = %v, want ErrRecoveryRequired", err)
		}
	})
}

func TestPreparePartialsRefusesDiffIndexTimestampFailure(t *testing.T) {
	txn, root := startReconcileTransaction(t, "partials-index-timestamp")
	writeTestFile(t, root, "a.txt", "staged\n")
	stage(t, *txn.Repo, "a.txt")
	before := indexSnapshot(t, txn)

	original := diffIndexChtimes
	t.Cleanup(func() { diffIndexChtimes = original })
	diffIndexChtimes = func(string, time.Time, time.Time) error { return os.ErrPermission }
	_, err := txn.preparePartials(t.Context(), []string{"a.txt"}, nil, nil)
	requirePlainFailure(t, err, "preserve index timestamp for unstaged diff")
	requireIndexSHA(t, txn, before)
}

func TestPrepareCandidatesFailureBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newCandidateTransaction := func(t *testing.T, id, taskContent string) (*Transaction, string) {
		t.Helper()
		txn, root := startReconcileTransaction(t, id)
		writeTestFile(t, root, "a.txt", taskContent)
		oid, err := txn.rawOID(ctx, "a.txt", true)
		if err != nil {
			t.Fatal(err)
		}
		txn.partials = []PartialRecord{{
			Path:        "a.txt",
			BaseOID:     strings.Repeat("b", 40),
			OriginalOID: oid,
		}}
		return txn, root
	}

	t.Run("task output disappeared", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "candidates-task-missing")
		txn.partials = []PartialRecord{{
			Path:        "missing.txt",
			BaseOID:     strings.Repeat("b", 40),
			OriginalOID: zeroOID(),
		}}
		worktree := map[string]string{"missing.txt": zeroOID()}
		if err := txn.prepareCandidates(ctx, worktree); err == nil {
			t.Fatal("prepareCandidates accepted a missing task output")
		}
	})

	t.Run("task output drifted from its fingerprint", func(t *testing.T) {
		txn, _ := newCandidateTransaction(t, "candidates-task-drift", "task\n")
		worktree := map[string]string{"a.txt": zeroOID()}
		err := txn.prepareCandidates(ctx, worktree)
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("prepareCandidates error = %v, want ErrRecoveryRequired", err)
		}
	})

	t.Run("task snapshot destination obstructed", func(t *testing.T) {
		txn, _ := newCandidateTransaction(t, "candidates-task-destination", "task\n")
		worktree := map[string]string{"a.txt": txn.partials[0].OriginalOID}
		if err := os.MkdirAll(txn.reconcileDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(txn.reconcileDir(), "task"), []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := txn.prepareCandidates(ctx, worktree); err == nil {
			t.Fatal("prepareCandidates accepted an obstructed task snapshot directory")
		}
	})

	t.Run("original snapshot destination obstructed", func(t *testing.T) {
		txn, _ := newCandidateTransaction(t, "candidates-original-destination", "task\n")
		worktree := map[string]string{"a.txt": txn.partials[0].OriginalOID}
		if err := os.MkdirAll(txn.reconcileDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(txn.reconcileDir(), "original"), []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := txn.prepareCandidates(ctx, worktree); err == nil {
			t.Fatal("prepareCandidates accepted an obstructed original snapshot directory")
		}
	})
}

func TestMergeCandidateFailureBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, "merge-candidate-failures")
	writeTestFile(t, root, "task.txt", "task\n")
	writeTestFile(t, root, "base.txt", "base\n")
	writeTestFile(t, root, "original.txt", "original\n")
	task := filepath.Join(root, "task.txt")
	base := filepath.Join(root, "base.txt")
	original := filepath.Join(root, "original.txt")
	if err := os.MkdirAll(txn.reconcileDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(txn.reconcileDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("candidate parent obstructed", func(t *testing.T) {
		dest := filepath.Join(blocker, "candidate.raw")
		if err := txn.mergeCandidate(ctx, task, base, original, dest); err == nil {
			t.Fatal("mergeCandidate accepted a candidate below a regular file")
		}
	})

	t.Run("candidate destination is a directory", func(t *testing.T) {
		dest := filepath.Join(txn.reconcileDir(), "candidate-dir")
		if err := os.Mkdir(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := txn.mergeCandidate(ctx, task, base, original, dest); err == nil {
			t.Fatal("mergeCandidate accepted a directory as its destination")
		}
	})

	t.Run("canceled merge command", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		dest := filepath.Join(txn.reconcileDir(), "canceled.raw")
		if err := txn.mergeCandidate(canceled, task, base, original, dest); !errors.Is(err, context.Canceled) {
			t.Fatalf("mergeCandidate error = %v, want context.Canceled", err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("canceled merge left a candidate behind: %v", err)
		}
	})
}

func TestExpectedStagedOIDsReportsFilteredHashFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, _ := startReconcileTransaction(t, "expected-oids-filtered-failure")
	txn.matched = []string{"missing.txt"}
	if _, err := txn.expectedStagedOIDs(ctx, map[string]string{"missing.txt": zeroOID()}); err == nil {
		t.Fatal("expectedStagedOIDs accepted an unhashable changed path")
	}
}

func TestSnapshotWorktreeReportsGitHashFailure(t *testing.T) {
	t.Parallel()
	txn, root := startReconcileTransaction(t, "snapshot-hash-failure")
	writeTestFile(t, root, "a.txt", "base\n")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := txn.snapshotWorktree(canceled, []string{"a.txt"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("snapshotWorktree error = %v, want context.Canceled", err)
	}
}

func TestFileModeRespectedUnsetAndCanceled(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows never carries a meaningful executable bit")
	}
	ctx := context.Background()
	txn, _ := startReconcileTransaction(t, "filemode-contract")
	// A missing key is already the unset state under test.
	_, _ = txn.Repo.Run(ctx, "config", "--unset-all", "core.filemode")
	respects, err := txn.fileModeRespected(ctx)
	if err != nil || !respects {
		t.Fatalf("fileModeRespected(unset) = %v, %v; want true, nil", respects, err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := txn.fileModeRespected(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("fileModeRespected(canceled) error = %v, want context.Canceled", err)
	}
}

func TestVerifyIndexModesFailureBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("unreadable effective index", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "index-modes-unreadable")
		corrupt := filepath.Join(t.TempDir(), "corrupt-index")
		if err := os.WriteFile(corrupt, []byte("not a git index\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		txn.IndexPath = corrupt
		txn.modesOn = true
		if err := txn.verifyIndexModes(ctx, map[string]string{"a.txt": "100644"}); err == nil {
			t.Fatal("verifyIndexModes accepted an unreadable effective index")
		}
	})

	t.Run("matched path absent from the effective index", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "base\n")
		stage(t, repo, "a.txt")
		txn, err := Begin(ctx, repo, "index-modes-missing")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = txn.Close() })
		txn.modesOn = true
		txn.matched = []string{"a.txt", "absent.txt"}
		expected := map[string]string{"a.txt": "100644", "absent.txt": "100644"}
		if err := txn.verifyIndexModes(ctx, expected); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("verifyIndexModes error = %v, want ErrRecoveryRequired", err)
		}
	})

	t.Run("joined mode mismatch", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "base\n")
		stage(t, repo, "a.txt")
		txn, err := Begin(ctx, repo, "index-modes-mismatch")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = txn.Close() })
		txn.modesOn = true
		txn.matched = []string{"a.txt"}
		if err := txn.verifyIndexModes(ctx, map[string]string{"a.txt": "100755"}); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("verifyIndexModes error = %v, want ErrRecoveryRequired", err)
		}
	})
}

func TestRestoreOriginalWorktreeReportsMissingOriginalRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, _ := startReconcileTransaction(t, "restore-original-missing-record")
	txn.matched = []string{"a.txt"}
	if err := txn.restoreOriginalWorktree(ctx); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("restoreOriginalWorktree error = %v, want ErrRecoveryRequired", err)
	}
}

func TestRestoreOriginalWorktreeRefusesNonregularAndFailedPublish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	stage(t, repo, "a.txt")
	txn, err := Begin(ctx, repo, "restore-original-nonregular")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })

	writeTestFile(t, root, "source.txt", "original\n")
	oid, err := txn.rawOID(ctx, "source.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}

	txn.matched = []string{"a.txt"}
	txn.Original.Worktree = map[string]string{"a.txt": oid}
	txn.Original.Perms = map[string]string{"a.txt": encodePerm(0o644)}
	txn.Verified.Worktree = map[string]string{"a.txt": zeroOID()}

	if err := txn.restoreOriginalWorktree(ctx); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("restoreOriginalWorktree error = %v, want ErrRecoveryRequired", err)
	}
}
