package txn

// Recovery write-path coverage for rollbackComparison, restoreWithJournal, and
// observeRecoveredIndex. Every fixture is the disposable interrupted-restage
// repository from the existing recovery test, driven by real Git and the
// package's portable failure shims. No live repository, index lock, or
// activation state is touched: every matched worktree, journal, backup, and
// index belongs to a t.TempDir Git repository.

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// recoveryReady reopens the durable interrupted-restage fixture exactly as the
// recovery path does before rollbackComparison runs. It acquires the journal
// lease, admits the journal, and installs the same original, verified, matched,
// and effective-index state recoverEffectiveIndex derives.
func recoveryReady(t *testing.T) (string, *Transaction, Journal) {
	t.Helper()
	root, _, closed := interruptedRestage(t)
	journal, err := readJournal(closed.journalPath)
	if err != nil {
		t.Fatalf("read interrupted journal: %v", err)
	}
	if journal.Verified == nil {
		t.Fatal("interrupted fixture lacks a verified checkpoint")
	}
	tr := &Transaction{Repo: closed.Repo, Root: closed.Repo.Root, journalPath: closed.journalPath}
	if err := tr.acquireJournalLease(); err != nil {
		t.Fatalf("acquire recovery lease: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	if err := tr.admitJournal(journal); err != nil {
		t.Fatalf("admit interrupted journal: %v", err)
	}
	tr.Original = journal.Original
	tr.IndexPath = tr.Original.IndexPath
	paths, err := validateMatched(journal.Files)
	if err != nil {
		t.Fatalf("validate interrupted matched paths: %v", err)
	}
	tr.matched = paths
	tr.Verified = *journal.Verified
	return root, tr, journal
}

// restoreOriginalIndex rewrites the effective index from the recorded original
// backup through the production comparator and writer, leaving the verified
// worktree checkpoint untouched.
func restoreOriginalIndex(t *testing.T, tr *Transaction) {
	t.Helper()
	compare, err := tr.rollbackComparison(context.Background())
	if err != nil {
		t.Fatalf("prepare original comparison: %v", err)
	}
	if err := tr.compareAndUpdateIndex(context.Background(), compare); err != nil {
		t.Fatalf("restore original index: %v", err)
	}
}

// requireRecoveryWriteUntouched proves a refusal preserved the effective index,
// journal bytes, and matched worktree content. Explicit paths keep redirected
// or blocked fixture destinations out of the assertions.
func requireRecoveryWriteUntouched(t *testing.T, indexPath, journalPath string, tr *Transaction, index, journal []byte, worktree string) {
	t.Helper()
	if got := fileBytes(t, indexPath); !bytes.Equal(got, index) {
		t.Fatal("refusal changed the effective index")
	}
	if got := fileBytes(t, journalPath); !bytes.Equal(got, journal) {
		t.Fatal("refusal changed the journal")
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("refusal removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != worktree {
		t.Fatalf("refusal changed the matched worktree: %q", got)
	}
}

// TestRollbackComparisonRefusesIncompleteBackupEvidence covers the missing
// matched entry, absent backup, object-ID disagreement, and invalid permission
// evidence refusals before any index or worktree write.
func TestRollbackComparisonRefusesIncompleteBackupEvidence(t *testing.T) {
	parallelLeaseTest(t)
	ctx := context.Background()
	cases := []struct {
		name   string
		mutate func(t *testing.T, tr *Transaction)
		want   string
		backup bool
	}{
		{
			name: "missing matched backup entry",
			mutate: func(t *testing.T, tr *Transaction) {
				if err := os.WriteFile(tr.backupPath, fileBytes(t, tr.IndexPath), 0o600); err != nil {
					t.Fatal(err)
				}
				runGitIndex(t, *tr.Repo, tr.backupPath, "update-index", "--force-remove", "--", "a.txt")
			},
			want:   "index backup does not contain every original matched path",
			backup: true,
		},
		{
			name: "absent index backup",
			mutate: func(t *testing.T, tr *Transaction) {
				if err := os.Remove(tr.backupPath); err != nil {
					t.Fatal(err)
				}
			},
			want: "index backup does not contain every original matched path",
		},
		{
			name: "oid metadata mismatch",
			mutate: func(t *testing.T, tr *Transaction) {
				tr.Original.OIDs = cloneMap(tr.Original.OIDs)
				tr.Original.OIDs["a.txt"] = strings.Repeat("a", 40)
			},
			want:   `index backup and journal disagree for "a.txt"`,
			backup: true,
		},
		{
			name: "missing permission evidence",
			mutate: func(t *testing.T, tr *Transaction) {
				tr.Original.Perms = cloneMap(tr.Original.Perms)
				delete(tr.Original.Perms, "a.txt")
			},
			want:   `no recorded permission for "a.txt"`,
			backup: true,
		},
		{
			name: "malformed permission evidence",
			mutate: func(t *testing.T, tr *Transaction) {
				tr.Original.Perms = cloneMap(tr.Original.Perms)
				tr.Original.Perms["a.txt"] = "not-octal"
			},
			want:   "invalid recorded permission",
			backup: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, tr, _ := recoveryReady(t)
			indexBefore := fileBytes(t, tr.IndexPath)
			journalBefore := fileBytes(t, tr.journalPath)
			tc.mutate(t, tr)
			_, err := tr.rollbackComparison(ctx)
			requireRecovery(t, err, tc.want)
			if got := fileBytes(t, tr.IndexPath); !bytes.Equal(got, indexBefore) {
				t.Fatal("rollback comparison refusal changed the effective index")
			}
			if got := fileBytes(t, tr.journalPath); !bytes.Equal(got, journalBefore) {
				t.Fatal("rollback comparison refusal changed the journal")
			}
			if got := readTestFile(t, tr.Root, "a.txt"); got != "formatted\n" {
				t.Fatalf("rollback comparison refusal changed the worktree: %q", got)
			}
			_, statErr := os.Lstat(tr.backupPath)
			if tc.backup && statErr != nil {
				t.Fatalf("refusal removed the index backup: %v", statErr)
			}
			if !tc.backup && !os.IsNotExist(statErr) {
				t.Fatalf("fixture backup state = %v, want absent", statErr)
			}
		})
	}
}

// TestRollbackComparisonRefusesIndexReadFailures covers an unreadable and a
// corrupted `git ls-files` reading the original backup.
func TestRollbackComparisonRefusesIndexReadFailures(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		install func(t *testing.T)
		want    string
		recover bool
	}{
		{
			name:    "unreadable backup index",
			install: func(t *testing.T) { fakeGitAt(t, "fail-at", fakeGitCommand("ls-files"), 1, nil) },
			want:    "injected git failure",
		},
		{
			name:    "corrupt backup index",
			install: func(t *testing.T) { fakeGitAt(t, "wrong-bytes", fakeGitCommand("ls-files"), 1, nil) },
			want:    "parse effective index output",
			recover: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, tr, _ := recoveryReady(t)
			indexBefore := fileBytes(t, tr.IndexPath)
			journalBefore := fileBytes(t, tr.journalPath)
			tc.install(t)
			_, err := tr.rollbackComparison(ctx)
			if tc.recover {
				requireRecovery(t, err, tc.want)
			} else {
				requirePlainFailure(t, err, tc.want)
			}
			requireRecoveryWriteUntouched(t, tr.IndexPath, tr.journalPath, tr, indexBefore, journalBefore, "formatted\n")
		})
	}
}

// TestRollbackComparisonCompareRefusesDrift covers the verification closure:
// an unproven verified task entry, worktree drift, and effective-index drift.
func TestRollbackComparisonCompareRefusesDrift(t *testing.T) {
	parallelLeaseTest(t)
	ctx := context.Background()
	cases := []struct {
		name   string
		mutate func(t *testing.T, root string, tr *Transaction)
		want   string
	}{
		{
			name: "verified task entry unproven",
			mutate: func(t *testing.T, _ string, tr *Transaction) {
				tr.Verified.OIDs = cloneMap(tr.Verified.OIDs)
				tr.Verified.OIDs["a.txt"] = strings.Repeat("b", 40)
			},
			want: `last verified index entry for "a.txt" is not proven`,
		},
		{
			name: "worktree drift",
			mutate: func(t *testing.T, root string, _ *Transaction) {
				writeTestFile(t, root, "a.txt", "drifted\n")
			},
			want: "matched worktree content changed after the last verified checkpoint",
		},
		{
			name: "effective index drift",
			mutate: func(t *testing.T, root string, tr *Transaction) {
				writeTestFile(t, root, "a.txt", "foreign\n")
				stage(t, *tr.Repo, "a.txt")
			},
			want: "effective index changed outside the transaction",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, tr, _ := recoveryReady(t)
			compare, err := tr.rollbackComparison(ctx)
			if err != nil {
				t.Fatalf("prepare comparison: %v", err)
			}
			tc.mutate(t, root, tr)
			_, err = compare(ctx)
			requireRecovery(t, err, tc.want)
		})
	}
}

// TestRollbackComparisonCompareRefusesUnreadableIndex covers a failed effective
// index read inside the comparator after the backup evidence was accepted.
func TestRollbackComparisonCompareRefusesUnreadableIndex(t *testing.T) {
	_, tr, _ := recoveryReady(t)
	compare, err := tr.rollbackComparison(context.Background())
	if err != nil {
		t.Fatalf("prepare comparison: %v", err)
	}
	fakeGitAt(t, "fail-at", fakeGitCommand("ls-files"), 1, nil)
	_, err = compare(context.Background())
	requirePlainFailure(t, err, "injected git failure")
}

// TestRollbackComparisonReturnsOriginalEntries proves the comparator resolves
// the staged backup entries it will publish back to the index.
func TestRollbackComparisonReturnsOriginalEntries(t *testing.T) {
	parallelLeaseTest(t)
	_, tr, _ := recoveryReady(t)
	compare, err := tr.rollbackComparison(context.Background())
	if err != nil {
		t.Fatalf("rollbackComparison = %v", err)
	}
	changes, err := compare(context.Background())
	if err != nil {
		t.Fatalf("comparison = %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want one original entry", changes)
	}
	entry := changes[0]
	if entry.Path != "a.txt" || entry.Stage != "0" || entry.Mode != "100644" || entry.OID != tr.Original.OIDs["a.txt"] {
		t.Fatalf("restored entry = %+v, want the recorded original", entry)
	}
}

// TestRestoreWithJournalRefusesJournalPersistence proves a failed first journal
// write stops before the index comparator runs and leaves all evidence intact.
func TestRestoreWithJournalRefusesJournalPersistence(t *testing.T) {
	parallelLeaseTest(t)
	_, tr, journal := recoveryReady(t)
	indexBefore := fileBytes(t, tr.IndexPath)
	originalJournal := tr.journalPath
	journalBefore := fileBytes(t, originalJournal)
	restore := phaseBlockJournal(t, tr)
	defer restore()

	err := tr.restoreWithJournal(context.Background(), journal, nil, true)
	requirePlainFailure(t, err, "")
	requireRecoveryWriteUntouched(t, tr.IndexPath, originalJournal, tr, indexBefore, journalBefore, "formatted\n")
}

// TestRestoreWithJournalPreservesEvidenceOnWriterContention covers a Git writer
// that never signals its protected index read. The restoring phase is durable
// and the index, backup, and worktree are unchanged.
func TestRestoreWithJournalPreservesEvidenceOnWriterContention(t *testing.T) {
	_, tr, journal := recoveryReady(t)
	compare, err := tr.rollbackComparison(context.Background())
	if err != nil {
		t.Fatalf("prepare comparison: %v", err)
	}
	indexBefore := fileBytes(t, tr.IndexPath)
	fakeGitAt(t, "fail-at", fakeGitCommand("update-index"), 1, nil)

	err = tr.restoreWithJournal(context.Background(), journal, compare, true)
	requireRecovery(t, err, "Git did not signal a protected index read")
	durable := mustReadJournal(t, tr.journalPath)
	if durable.Phase != PhaseRestoring {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, PhaseRestoring)
	}
	if got := fileBytes(t, tr.IndexPath); !bytes.Equal(got, indexBefore) {
		t.Fatal("writer contention changed the effective index")
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("writer contention removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != "formatted\n" {
		t.Fatalf("writer contention changed the worktree: %q", got)
	}
}

// TestRestoreWithJournalRefusesVerificationWithoutIndexWrite proves a verified
// worktree mismatch after the restoring phase is durable refuses without writing
// the index or discarding evidence.
func TestRestoreWithJournalRefusesVerificationWithoutIndexWrite(t *testing.T) {
	parallelLeaseTest(t)
	root, tr, journal := recoveryReady(t)
	writeTestFile(t, root, "a.txt", "drifted\n")
	indexBefore := fileBytes(t, tr.IndexPath)

	err := tr.restoreWithJournal(context.Background(), journal, nil, false)
	requireRecovery(t, err, "matched worktree content changed after the last verified checkpoint")
	durable := mustReadJournal(t, tr.journalPath)
	if durable.Phase != PhaseRestoring {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, PhaseRestoring)
	}
	if got := fileBytes(t, tr.IndexPath); !bytes.Equal(got, indexBefore) {
		t.Fatal("verification refusal changed the effective index")
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("verification refusal removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != "drifted\n" {
		t.Fatalf("verification refusal changed the observed worktree: %q", got)
	}
}

// TestRestoreWithJournalRunningVerifiedTaskWithoutIndexWrite covers a running
// transaction whose effective index is already original, with either an
// unchanged verified task result or a deleted matched path. Recovery restores
// the original worktree and must not invoke the index writer.
func TestRestoreWithJournalRunningVerifiedTaskWithoutIndexWrite(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		mutate func(t *testing.T, root string)
	}{
		{name: "verified task unchanged"},
		{
			name: "deleted matched path",
			mutate: func(t *testing.T, root string) {
				if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, repo, tx := phasePrepared(t, "recovery-running-"+strings.ReplaceAll(tc.name, " ", "-"))
			if err := tx.StartTasks(ctx); err != nil {
				t.Fatalf("start task phase: %v", err)
			}
			if tc.mutate != nil {
				tc.mutate(t, root)
			}
			if err := tx.ObserveTasks(ctx); err != nil {
				t.Fatalf("observe task result: %v", err)
			}
			indexBefore := fileBytes(t, repo.IndexPath)
			if err := tx.Close(); err != nil {
				t.Fatalf("close running transaction: %v", err)
			}
			fakeGitAt(t, "fail-at", fakeGitCommand("update-index"), 1, nil)

			got, err := Recover(ctx, repo, false)
			if err != nil || got.State != "restored" {
				t.Fatalf("Recover(running %s) = %+v, %v", tc.name, got, err)
			}
			if after := fileBytes(t, repo.IndexPath); !bytes.Equal(after, indexBefore) {
				t.Fatal("recovery wrote the index for an already-original running transaction")
			}
			if value := readTestFile(t, root, "a.txt"); value != "original\n" {
				t.Fatalf("recovered worktree = %q", value)
			}
			if _, err := os.Lstat(journalPath(t, repo)); !os.IsNotExist(err) {
				t.Fatalf("recovery left the journal: %v", err)
			}
		})
	}
}

// TestRecoverResumesDurableRestoringAfterIndexRestored covers a durable
// restoring journal whose index write and observation already completed. The
// resume must skip the index writer and restore only the original worktree.
func TestRecoverResumesDurableRestoringAfterIndexRestored(t *testing.T) {
	ctx := context.Background()
	root, tr, journal := recoveryReady(t)

	compare, err := tr.rollbackComparison(ctx)
	if err != nil {
		t.Fatalf("prepare comparison: %v", err)
	}
	changes, err := compare(ctx)
	if err != nil || len(changes) == 0 {
		t.Fatalf("initial comparison = %+v, %v; want an index rewrite", changes, err)
	}
	if err := tr.compareAndUpdateIndex(ctx, compare); err != nil {
		t.Fatalf("restore original index: %v", err)
	}
	if err := tr.observeRecoveredIndex(ctx); err != nil {
		t.Fatalf("observe recovered index: %v", err)
	}
	journal.Phase, journal.Verified = PhaseRestoring, &tr.Verified
	if err := persistJournal(tr.journalPath, journal); err != nil {
		t.Fatalf("persist restoring journal: %v", err)
	}
	indexRestored := fileBytes(t, tr.IndexPath)
	if value := readTestFile(t, root, "a.txt"); value != "formatted\n" {
		t.Fatalf("worktree before resume = %q, want the task result still present", value)
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("release recovery lease: %v", err)
	}

	// A writer failure proves the resume never tries to rewrite a recovered index.
	fakeGitAt(t, "fail-at", fakeGitCommand("update-index"), 1, nil)
	got, err := Recover(ctx, *tr.Repo, false)
	if err != nil || got.State != "restored" {
		t.Fatalf("Recover(resumed restoring) = %+v, %v", got, err)
	}
	if after := fileBytes(t, tr.Repo.IndexPath); !bytes.Equal(after, indexRestored) {
		t.Fatal("resume rewrote an already restored index")
	}
	if value := readTestFile(t, root, "a.txt"); value != "staged\n" {
		t.Fatalf("resumed worktree = %q, want the original staged content", value)
	}
	if _, err := os.Lstat(journalPath(t, *tr.Repo)); !os.IsNotExist(err) {
		t.Fatalf("resume left the journal: %v", err)
	}
}

// TestRestoreWithJournalPreservesEvidenceOnObservationFailure covers a failed
// recovered-index observation after the index write. The restoring phase stays
// durable, the restored index and backup survive, and the worktree is untouched.
func TestRestoreWithJournalPreservesEvidenceOnObservationFailure(t *testing.T) {
	_, tr, journal := recoveryReady(t)
	compare, err := tr.rollbackComparison(context.Background())
	if err != nil {
		t.Fatalf("prepare comparison: %v", err)
	}
	// The first three matched ls-files reads belong to the comparator inside the
	// index writer; the fourth is observeRecoveredIndex reading the backup.
	fakeGitAt(t, "fail-at", fakeGitCommand("ls-files"), 4, nil)

	err = tr.restoreWithJournal(context.Background(), journal, compare, true)
	requirePlainFailure(t, err, "injected git failure")
	durable := mustReadJournal(t, tr.journalPath)
	if durable.Phase != PhaseRestoring {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, PhaseRestoring)
	}
	if value := indexContent(t, *tr.Repo, "a.txt"); value != "staged\n" {
		t.Fatalf("restored index content = %q, want the original staged entry", value)
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("observation failure removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != "formatted\n" {
		t.Fatalf("observation failure changed the worktree: %q", got)
	}
}

// TestRestoreWithJournalPreservesEvidenceOnSecondPersistenceFailure covers a
// journal failure after the recovered index observation. The first durable
// restoring journal remains, and the restored index and backup survive.
func TestRestoreWithJournalPreservesEvidenceOnSecondPersistenceFailure(t *testing.T) {
	parallelLeaseTest(t)
	_, tr, journal := recoveryReady(t)
	compare, err := tr.rollbackComparison(context.Background())
	if err != nil {
		t.Fatalf("prepare comparison: %v", err)
	}
	originalJournal := tr.journalPath
	blocked := filepath.Join(tr.Dir, "blocked-journal")
	t.Cleanup(func() { _ = os.RemoveAll(blocked) })
	wrapped := func(ctx context.Context) ([]IndexEntry, error) {
		changes, err := compare(ctx)
		if err == nil {
			if mkErr := os.MkdirAll(blocked, 0o700); mkErr != nil {
				t.Fatalf("block journal: %v", mkErr)
			}
			tr.journalPath = blocked
		}
		return changes, err
	}

	err = tr.restoreWithJournal(context.Background(), journal, wrapped, true)
	tr.journalPath = originalJournal
	requirePlainFailure(t, err, "")
	durable := mustReadJournal(t, originalJournal)
	if durable.Phase != PhaseRestoring {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, PhaseRestoring)
	}
	if value := indexContent(t, *tr.Repo, "a.txt"); value != "staged\n" {
		t.Fatalf("restored index content = %q, want the original staged entry", value)
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("persistence failure removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != "formatted\n" {
		t.Fatalf("persistence failure changed the worktree: %q", got)
	}
}

// TestRestoreWithJournalRefusesChangedHeadWithoutIndexWrite covers the protected
// HEAD proof after the restoring phase is durable and no index write is needed.
func TestRestoreWithJournalRefusesChangedHeadWithoutIndexWrite(t *testing.T) {
	parallelLeaseTest(t)
	_, tr, journal := recoveryReady(t)
	runGit(t, *tr.Repo, "commit", "-m", "foreign head")
	indexBefore := fileBytes(t, tr.IndexPath)

	err := tr.restoreWithJournal(context.Background(), journal, nil, false)
	requireRecovery(t, err, "HEAD changed from")
	durable := mustReadJournal(t, tr.journalPath)
	if durable.Phase != PhaseRestoring {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, PhaseRestoring)
	}
	if got := fileBytes(t, tr.IndexPath); !bytes.Equal(got, indexBefore) {
		t.Fatal("protected-state refusal changed the effective index")
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("protected-state refusal removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != "formatted\n" {
		t.Fatalf("protected-state refusal changed the worktree: %q", got)
	}
}

// TestRestoreWithJournalRefusesUnavailableOriginalEvidence covers a missing
// recorded permission while restoring the original worktree. The index is not
// written and the durable restoring evidence survives.
func TestRestoreWithJournalRefusesUnavailableOriginalEvidence(t *testing.T) {
	parallelLeaseTest(t)
	_, tr, journal := recoveryReady(t)
	tr.Original.Perms = cloneMap(tr.Original.Perms)
	delete(tr.Original.Perms, "a.txt")
	indexBefore := fileBytes(t, tr.IndexPath)

	err := tr.restoreWithJournal(context.Background(), journal, nil, false)
	requireRecovery(t, err, `no recorded permission for "a.txt"`)
	durable := mustReadJournal(t, tr.journalPath)
	if durable.Phase != PhaseRestoring {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, PhaseRestoring)
	}
	if got := fileBytes(t, tr.IndexPath); !bytes.Equal(got, indexBefore) {
		t.Fatal("original-evidence refusal changed the effective index")
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("original-evidence refusal removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != "formatted\n" {
		t.Fatalf("original-evidence refusal changed the worktree: %q", got)
	}
}

// TestRestoreWithJournalRefusesPostRestoreWorktreeDrift covers the final
// original-worktree verification after restoration wrote the recorded content.
// The durable restoring journal and index backup survive the refusal.
func TestRestoreWithJournalRefusesPostRestoreWorktreeDrift(t *testing.T) {
	_, tr, journal := recoveryReady(t)
	indexBefore := fileBytes(t, tr.IndexPath)
	// The first hash-object verifies the task checkpoint; the next five restore
	// and republish the original with its preflight, temp, and destination
	// checks; the seventh is the post-restore verification.
	fakeGitAt(t, "bogus-at", fakeGitCommand("hash-object"), 7,
		map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})

	err := tr.restoreWithJournal(context.Background(), journal, nil, false)
	requireRecovery(t, err, "matched worktree content changed after the last verified checkpoint")
	durable := mustReadJournal(t, tr.journalPath)
	if durable.Phase != PhaseRestoring {
		t.Fatalf("durable phase = %q, want %q", durable.Phase, PhaseRestoring)
	}
	if got := fileBytes(t, tr.IndexPath); !bytes.Equal(got, indexBefore) {
		t.Fatal("post-restore verification refusal changed the effective index")
	}
	if _, err := os.Lstat(tr.backupPath); err != nil {
		t.Fatalf("post-restore verification refusal removed the index backup: %v", err)
	}
	if got := readTestFile(t, tr.Root, "a.txt"); got != "staged\n" {
		t.Fatalf("post-restore worktree = %q, want the restored original", got)
	}
}

func TestRestoreWithJournalRefusesErrorsAfterWorktreeRestore(t *testing.T) {
	for _, failure := range []string{"head_drift", "final_journal_read_only"} {
		t.Run(failure, func(t *testing.T) {
			_, tr, journal := recoveryReady(t)
			restoreOriginalIndex(t, tr)
			if err := tr.observeRecoveredIndex(t.Context()); err != nil {
				t.Fatal(err)
			}
			journal.Verified = &tr.Verified
			index := fileBytes(t, tr.IndexPath)
			match := fakeGitCommand("rev-parse", "--verify", "HEAD^{commit}")
			if failure == "head_drift" {
				fakeGitAt(t, "bogus-at", match, 2, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
			} else {
				journalDir := filepath.Dir(tr.journalPath)
				if err := os.Chmod(journalDir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(journalDir, 0o700) })
				if probe, err := os.CreateTemp(journalDir, "write-probe-"); err == nil {
					_ = probe.Close()
					_ = os.Remove(probe.Name())
					t.Skip("the runtime does not enforce directory write permissions")
				}
				if err := os.Chmod(journalDir, 0o700); err != nil {
					t.Fatal(err)
				}
				fakeGitAt(t, "chmod-at", match, 2, map[string]string{fakeGitChmodEnv: "0500", fakeGitChmodPathEnv: journalDir})
			}
			err := tr.restoreWithJournal(t.Context(), journal, nil, false)
			if failure == "head_drift" {
				requireRecovery(t, err, "HEAD changed")
			} else if !os.IsPermission(err) {
				t.Fatalf("final journal publication error = %v, want permission failure", err)
			}
			if got := mustReadJournal(t, tr.journalPath).Phase; got != PhaseRestoring {
				t.Fatalf("durable phase = %q", got)
			}
			if !bytes.Equal(index, fileBytes(t, tr.IndexPath)) || readTestFile(t, tr.Root, "a.txt") != "staged\n" {
				t.Fatal("finalization failure undid a proven restore")
			}
		})
	}
}

// TestObserveRecoveredIndexRefusesUnprovenIndex covers the recovered-entry
// mismatch, unrelated-entry proof, and unreadable or corrupted index reads.
func TestObserveRecoveredIndexRefusesUnprovenIndex(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		prepare func(t *testing.T, root string, tr *Transaction)
		install func(t *testing.T, tr *Transaction)
		want    string
		recover bool
	}{
		{
			name:    "recovered entry mismatch",
			want:    "recovered index does not match the original staged entries",
			recover: true,
		},
		{
			name: "unrelated entry changed",
			prepare: func(t *testing.T, root string, tr *Transaction) {
				restoreOriginalIndex(t, tr)
				writeTestFile(t, root, "b.txt", "foreign\n")
				stage(t, *tr.Repo, "b.txt")
			},
			want:    `index entry "b.txt" changed outside the matched set`,
			recover: true,
		},
		{
			name: "unrelated entry gained",
			prepare: func(t *testing.T, root string, tr *Transaction) {
				restoreOriginalIndex(t, tr)
				writeTestFile(t, root, "c.txt", "new\n")
				stage(t, *tr.Repo, "c.txt")
			},
			want:    `index gained the unrelated entry "c.txt"`,
			recover: true,
		},
		{
			name: "protected head changed",
			prepare: func(t *testing.T, _ string, tr *Transaction) {
				restoreOriginalIndex(t, tr)
				runGit(t, *tr.Repo, "commit", "-m", "foreign head")
			},
			want:    "HEAD changed from",
			recover: true,
		},
		{
			name:    "unreadable backup index",
			install: func(t *testing.T, _ *Transaction) { fakeGitAt(t, "fail-at", fakeGitCommand("ls-files"), 1, nil) },
			want:    "injected git failure",
		},
		{
			name:    "unreadable recovered index",
			prepare: func(t *testing.T, _ string, tr *Transaction) { restoreOriginalIndex(t, tr) },
			install: func(t *testing.T, _ *Transaction) { fakeGitAt(t, "fail-at", fakeGitCommand("ls-files"), 2, nil) },
			want:    "injected git failure",
		},
		{
			name:    "corrupt recovered index",
			prepare: func(t *testing.T, _ string, tr *Transaction) { restoreOriginalIndex(t, tr) },
			install: func(t *testing.T, _ *Transaction) {
				fakeGitAt(t, "bogus-at", fakeGitCommand("ls-files"), 2, map[string]string{fakeGitOIDEnv: "not-an-index-record"})
			},
			want:    "parse effective index output",
			recover: true,
		},
		{
			name: "unreadable index checksum",
			install: func(t *testing.T, tr *Transaction) {
				blocked := filepath.Join(t.TempDir(), "index-directory")
				if err := os.MkdirAll(blocked, 0o700); err != nil {
					t.Fatal(err)
				}
				tr.IndexPath = blocked
			},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, tr, _ := recoveryReady(t)
			if tc.prepare != nil {
				tc.prepare(t, root, tr)
			}
			realIndex := tr.IndexPath
			indexBefore := fileBytes(t, realIndex)
			journalBefore := fileBytes(t, tr.journalPath)
			worktreeBefore := readTestFile(t, root, "a.txt")
			if tc.install != nil {
				tc.install(t, tr)
			}
			err := tr.observeRecoveredIndex(ctx)
			if tc.recover {
				requireRecovery(t, err, tc.want)
			} else {
				requirePlainFailure(t, err, tc.want)
			}
			requireRecoveryWriteUntouched(t, realIndex, tr.journalPath, tr, indexBefore, journalBefore, worktreeBefore)
		})
	}
}

// TestObserveRecoveredIndexRecordsRecoveredDigest proves the recovered checksum
// and original object IDs become the new verified checkpoint only after the
// index and unrelated-entry proofs succeed.
func TestObserveRecoveredIndexRecordsRecoveredDigest(t *testing.T) {
	parallelLeaseTest(t)
	_, tr, _ := recoveryReady(t)
	restoreOriginalIndex(t, tr)
	digest, err := hashFile(tr.IndexPath)
	if err != nil {
		t.Fatalf("hash recovered index: %v", err)
	}
	if err := tr.observeRecoveredIndex(context.Background()); err != nil {
		t.Fatalf("observeRecoveredIndex = %v", err)
	}
	if tr.Verified.IndexSHA256 != digest || tr.Verified.IndexSHA256 != fileSHA(t, tr.IndexPath) {
		t.Fatalf("verified index checksum = %q, want %q", tr.Verified.IndexSHA256, digest)
	}
	if !maps.Equal(tr.Verified.OIDs, tr.Original.OIDs) {
		t.Fatalf("verified object IDs = %v, want the original set %v", tr.Verified.OIDs, tr.Original.OIDs)
	}
	if tr.Verified.Head != tr.Original.Head || tr.Verified.Branch != tr.Original.Branch {
		t.Fatal("observation changed the verified HEAD or branch")
	}
}
