package txn

// These tests cover the Begin journal-inspection and branch-resolution
// failures and the Restage post-verification index fingerprint failure that the
// command-failure fixtures in run_on_staged_begin_restage_failures_test.go do
// not reach. They reuse the portable re-exec Git fixture and a disposable
// repository. The journal path is refused only through Git's own path
// resolution, and the effective index is obstructed only after the last
// verification read, so no production seam, hook, lock, or live repository is
// involved.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

// requireAbsentBeginEvidence proves a refused Begin wrote no journal, private
// transaction directory, or index backup.
func requireAbsentBeginEvidence(t *testing.T, journal, id string) {
	t.Helper()
	if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal exists after a refused Begin: %v", err)
	}
	txnDir := filepath.Join(filepath.Dir(journal), "txn", id)
	if _, err := os.Lstat(txnDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory exists after a refused Begin: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(txnDir, "index.backup")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("index backup exists after a refused Begin: %v", err)
	}
}

// TestBeginRejectsJournalInspectionFailure injects an absolute journal path
// whose parent is the real metadata directory but whose basename exceeds the
// platform component limit. Admission validates only the parent, so the failure
// comes from Begin's own Lstat of the journal.
func TestBeginRejectsJournalInspectionFailure(t *testing.T) {
	repo, journal := beginFixture(t)
	indexBefore := fileSHA(t, repo.IndexPath)
	overlong := filepath.Join(filepath.Dir(journal), strings.Repeat("j", 256))
	installFakeGit(t, "path",
		fakeGitCommand("rev-parse", "--path-format=absolute", "--git-path", "outgit/run-on-staged/journal.json"),
		map[string]string{fakeGitPathOutputEnv: overlong})

	tx, err := Begin(context.Background(), repo, "begin-journal-inspection")
	if tx != nil {
		_ = tx.Close()
		t.Fatal("Begin returned a transaction when journal inspection failed")
	}
	if err == nil {
		t.Fatal("Begin accepted a journal path it cannot inspect")
	}
	if errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want the underlying inspection failure", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("error = %v, want a *os.PathError", err)
	}
	if pathErr.Path != overlong {
		t.Fatalf("failed path = %q, want %q", pathErr.Path, overlong)
	}
	requireAbsentBeginEvidence(t, journal, "begin-journal-inspection")
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("effective index changed: %s -> %s", indexBefore, got)
	}
}

// TestBeginRejectsBranchResolutionFailure makes `git symbolic-ref --short HEAD`
// fail with a nonzero status other than 1 while HEAD is a valid commit, so
// Begin cannot treat it as detached and must surface the branch failure.
func TestBeginRejectsBranchResolutionFailure(t *testing.T) {
	repo, journal := beginFixture(t)
	indexBefore := fileSHA(t, repo.IndexPath)
	installFakeGit(t, "exit",
		fakeGitCommand("symbolic-ref", "--quiet", "--short", "HEAD"),
		map[string]string{fakeGitExitEnv: "2"})

	tx, err := Begin(context.Background(), repo, "begin-branch-resolution")
	if tx != nil {
		_ = tx.Close()
		t.Fatal("Begin returned a transaction when branch resolution failed")
	}
	if err == nil {
		t.Fatal("Begin accepted a branch it cannot resolve")
	}
	if errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want the underlying branch failure", err)
	}
	for _, want := range []string{"resolve current branch", "status 2"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to contain %q", err, want)
		}
	}
	requireAbsentBeginEvidence(t, journal, "begin-branch-resolution")
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("effective index changed: %s -> %s", indexBefore, got)
	}
}

// restageFingerprintFixture creates a committed transaction at PhaseRunning
// whose task output differs from the staged blob. core.filemode is false before
// Begin so the restage read sequence is identical on every platform: the
// index-mode check is a no-op and the last index read is the matched-OID read.
func restageFingerprintFixture(t *testing.T, id string) (gitx.Repository, *Transaction) {
	t.Helper()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	runGit(t, repo, "config", "core.filemode", "false")

	tx, err := Begin(ctx, repo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, phaseMatched); err != nil {
		t.Fatal(err)
	}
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
	return repo, tx
}

// TestRestageRejectsEffectiveIndexFingerprintFailure obstructs the effective
// index only after the last `ls-files` verification read succeeds. Restage has
// already persisted PhaseRestaging and staged the matched path, so the failure
// must retain the journal, the original backup, and the pre-failure checkpoints.
func TestRestageRejectsEffectiveIndexFingerprintFailure(t *testing.T) {
	ctx := context.Background()
	repo, tx := restageFingerprintFixture(t, "restage-index-fingerprint")
	journalBefore := mustReadJournal(t, journalPath(t, repo))
	backupBefore := fileSHA(t, tx.backupPath)
	if backupBefore != journalBefore.Original.IndexSHA256 {
		t.Fatalf("backup digest = %s, want original %s", backupBefore, journalBefore.Original.IndexSHA256)
	}

	installFakeGit(t, "obstruct-at", fakeGitCommand("ls-files"), map[string]string{
		fakeGitCountEnv:   "3",
		fakeGitCounterEnv: filepath.Join(t.TempDir(), "count"),
	})

	err := tx.Restage(ctx, phaseMatched)
	if err == nil {
		t.Fatal("Restage succeeded with an obstructed effective index")
	}
	if errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want the underlying index read failure", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("error = %v, want a *os.PathError", err)
	}
	if pathErr.Path != tx.IndexPath {
		t.Fatalf("failed path = %q, want %q", pathErr.Path, tx.IndexPath)
	}

	phaseRequireEvidence(t, tx, repo, PhaseRestaging)
	journalAfter := mustReadJournal(t, journalPath(t, repo))
	backupAfter := fileSHA(t, tx.backupPath)
	if backupAfter != journalAfter.Original.IndexSHA256 {
		t.Fatalf("backup digest = %s, want original %s", backupAfter, journalAfter.Original.IndexSHA256)
	}
	if backupAfter != backupBefore {
		t.Fatalf("backup bytes changed: %s -> %s", backupBefore, backupAfter)
	}
	if journalAfter.Verified == nil || journalAfter.Verified.IndexSHA256 != journalAfter.Original.IndexSHA256 {
		t.Fatalf("verified checkpoint advanced before the fingerprint: %#v", journalAfter.Verified)
	}
	if journalAfter.Intended == nil {
		t.Fatal("journal did not record the intended checkpoint")
	}
	if journalAfter.Intended.OIDs["a.txt"] == journalAfter.Original.OIDs["a.txt"] {
		t.Fatal("journal intended OID does not record the restaged content")
	}

	info, statErr := os.Lstat(tx.IndexPath)
	if statErr != nil || !info.IsDir() {
		t.Fatalf("effective index = %v, %v; want the obstructing directory after the last verification read", info, statErr)
	}
}
