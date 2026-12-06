package txn

// These tests cover the final committed-journal publication failure in
// recovery.go and recovery_abort.go. The portable fixture seals the journal
// file and its directory during the last protected-HEAD read so the final
// write fails on every host: Windows refuses to rename over a read-only file,
// and Unix refuses to create the temporary in an unwritable directory. No test
// skips and the durable evidence from before the failed write remains readable.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// sealJournalPublication arranges for the next journal publication to fail. It
// targets the count-th `rev-parse --verify HEAD^{commit}` after installation,
// which in both recovery flows is the last protected-HEAD read before the final
// committed journal write. The cleanup restores the fixture permissions before
// the transaction's own cleanup runs.
func sealJournalPublication(t *testing.T, journalPath string, count int) {
	t.Helper()
	dir := filepath.Dir(journalPath)
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Errorf("restore journal directory permissions: %v", err)
		}
		if err := os.Chmod(journalPath, 0o644); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("restore journal file permissions: %v", err)
		}
	})
	fakeGitAt(t, "seal-at", fakeGitCommand("rev-parse", "--verify", "HEAD^{commit}"), count, map[string]string{
		fakeGitSealFileEnv: journalPath,
		fakeGitSealDirEnv:  dir,
	})
}

// TestRestoreWithJournalReportsFinalPersistenceFailure proves a failed final
// committed write is returned, leaves the durable restoring journal and index
// backup intact, and keeps the already-restored original worktree.
func TestRestoreWithJournalReportsFinalPersistenceFailure(t *testing.T) {
	_, tr, journal := recoveryReady(t)
	indexBefore := fileBytes(t, tr.IndexPath)
	sealJournalPublication(t, tr.journalPath, 2)

	err := tr.restoreWithJournal(context.Background(), journal, nil, false)
	requirePlainFailure(t, err, "")
	if durable := mustReadJournal(t, tr.journalPath); durable.Phase != PhaseRestoring {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, PhaseRestoring)
	}
	if got := fileBytes(t, tr.IndexPath); !bytes.Equal(got, indexBefore) {
		t.Fatal("failed final publication changed the effective index")
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("failed final publication removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != "staged\n" {
		t.Fatalf("worktree = %q, want the restored original", got)
	}
}

// TestRecoverAbortedCommitReportsFinalPersistenceFailure proves the aborted
// commit recovery surfaces a failed final committed write as recovery-required
// while the durable awaiting-post-commit journal, index, backup, and restored
// worktree all survive.
func TestRecoverAbortedCommitReportsFinalPersistenceFailure(t *testing.T) {
	repo, tx, journal := verifiedAbortFixture(t)
	journalBefore := fileBytes(t, tx.journalPath)
	indexBefore := fileBytes(t, repo.IndexPath)
	sealJournalPublication(t, tx.journalPath, 3)

	result, err := Recover(t.Context(), repo, false)
	requireRecovery(t, err, "preserved journal")
	if result.State != "required" {
		t.Fatalf("recovery state = %q, want required", result.State)
	}
	if got := fileBytes(t, tx.journalPath); !bytes.Equal(got, journalBefore) {
		t.Fatal("failed final publication changed the durable journal")
	}
	durable := mustReadJournal(t, tx.journalPath)
	if durable.Phase != journal.Phase {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, journal.Phase)
	}
	if got := fileBytes(t, repo.IndexPath); !bytes.Equal(got, indexBefore) {
		t.Fatal("failed final publication changed the effective index")
	}
	if _, err := os.Lstat(tx.backupPath); err != nil {
		t.Fatalf("failed final publication removed the index backup: %v", err)
	}
	for _, path := range []string{"a.txt", "b.txt"} {
		if got := readTestFile(t, tx.Root, path); got != "original\n" {
			t.Fatalf("restored %s = %q, want the original worktree", path, got)
		}
	}
}
