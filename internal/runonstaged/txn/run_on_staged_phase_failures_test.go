package txn

// These tests cover the phase guards and safety refusals between Prepare and
// Commit in txn.go. Every fixture is a disposable Git repository; private
// transaction state is only replaced with an invalid journal destination, never
// with a fake guard hit. Git index locks, hooks, and the real repository are
// never touched.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

var phaseMatched = []string{"a.txt"}

// phasePrepared creates a disposable repository with a matched file and an
// unrelated staged file, then returns an open transaction at PhasePrepared.
func phasePrepared(t *testing.T, id string) (string, gitx.Repository, *Transaction) {
	t.Helper()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	writeTestFile(t, root, "b.txt", "unrelated\n")
	stage(t, repo, "a.txt", "b.txt")

	tx, err := Begin(ctx, repo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, phaseMatched); err != nil {
		t.Fatal(err)
	}
	if tx.phase != PhasePrepared {
		t.Fatalf("phase = %q, want %q", tx.phase, PhasePrepared)
	}
	return root, repo, tx
}

// phaseVerified creates a committed fixture and advances a transaction through
// every successful verified phase up to PhaseVerifying.
func phaseVerified(t *testing.T, id string) (string, gitx.Repository, *Transaction) {
	t.Helper()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")

	tx, err := Begin(ctx, repo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, phaseMatched); err != nil {
		t.Fatal(err)
	}
	phaseReachRestoring(t, tx)
	phaseReachVerifying(t, tx)
	return root, repo, tx
}

func phaseStartRunning(t *testing.T, tx *Transaction) {
	t.Helper()
	ctx := context.Background()
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
}

func phaseReachRestoring(t *testing.T, tx *Transaction) {
	t.Helper()
	ctx := context.Background()
	phaseStartRunning(t, tx)
	if err := tx.Restage(ctx, phaseMatched); err != nil {
		t.Fatal(err)
	}
	if err := tx.RestoreUnstaged(ctx); err != nil {
		t.Fatal(err)
	}
	if tx.phase != PhaseRestoring {
		t.Fatalf("phase = %q, want %q", tx.phase, PhaseRestoring)
	}
}

func phaseReachVerifying(t *testing.T, tx *Transaction) {
	t.Helper()
	if err := tx.Verify(context.Background(), phaseMatched); err != nil {
		t.Fatal(err)
	}
	if tx.phase != PhaseVerifying {
		t.Fatalf("phase = %q, want %q", tx.phase, PhaseVerifying)
	}
}

func phaseJournalBytes(t *testing.T, repo gitx.Repository) []byte {
	t.Helper()
	data, err := os.ReadFile(journalPath(t, repo))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// phaseRequireEvidence proves the journal, index backup, and transaction
// directory survive a refusal at the expected durable phase.
func phaseRequireEvidence(t *testing.T, tx *Transaction, repo gitx.Repository, wantPhase string) {
	t.Helper()
	if tx.phase != wantPhase {
		t.Fatalf("transaction phase = %q, want %q", tx.phase, wantPhase)
	}
	journal := mustReadJournal(t, journalPath(t, repo))
	if journal.Phase != wantPhase {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, wantPhase)
	}
	for _, path := range []string{journalPath(t, repo), tx.backupPath, tx.Dir} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("retained evidence %s is missing: %v", path, err)
		}
	}
}

// phaseBlockJournal replaces the journal destination with a directory so the
// next writeFileAtomic rename fails deterministically. No polling or fake hook
// is involved, and the real journal file is left untouched.
func phaseBlockJournal(t *testing.T, tx *Transaction) func() {
	t.Helper()
	original := tx.journalPath
	blocked := filepath.Join(tx.Dir, "blocked-journal")
	if err := os.MkdirAll(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	tx.journalPath = blocked
	return func() {
		tx.journalPath = original
		if err := os.RemoveAll(blocked); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPhaseClosedTransactionRejectsEveryOperation(t *testing.T) {
	root, repo, tx := phasePrepared(t, "phase-closed")
	journalBefore := phaseJournalBytes(t, repo)
	indexBefore := fileSHA(t, repo.IndexPath)
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}

	operations := []struct {
		name string
		call func() error
	}{
		{name: "Prepare", call: func() error { return tx.Prepare(context.Background(), phaseMatched) }},
		{name: "IsolateUnstaged", call: func() error { return tx.IsolateUnstaged(context.Background(), phaseMatched) }},
		{name: "StartTasks", call: func() error { return tx.StartTasks(context.Background()) }},
		{name: "ObserveTasks", call: func() error { return tx.ObserveTasks(context.Background()) }},
		{name: "Restage", call: func() error { return tx.Restage(context.Background(), phaseMatched) }},
		{name: "RestoreUnstaged", call: func() error { return tx.RestoreUnstaged(context.Background()) }},
		{name: "Verify", call: func() error { return tx.Verify(context.Background(), phaseMatched) }},
		{name: "Commit", call: func() error { return tx.Commit(context.Background()) }},
		{name: "Rollback", call: func() error { return tx.Rollback(context.Background(), errors.New("closed")) }},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			err := operation.call()
			if err == nil || !strings.Contains(err.Error(), "transaction is closed") {
				t.Fatalf("%s error = %v, want a closed-transaction refusal", operation.name, err)
			}
			if errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("%s error = %v, want a plain closed-transaction error", operation.name, err)
			}
		})
	}

	if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
		t.Fatal("closed transaction changed the journal bytes")
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("closed transaction changed the index: %s -> %s", indexBefore, got)
	}
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("closed transaction changed the matched worktree: %q", got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); err != nil {
		t.Fatalf("journal was removed by a closed operation: %v", err)
	}
	if _, err := os.Lstat(tx.Dir); err != nil {
		t.Fatalf("transaction directory was removed by a closed operation: %v", err)
	}
}

func TestPhaseAbortedTransactionRejectsEveryOperation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	stage(t, repo, "a.txt")
	indexBefore := fileSHA(t, repo.IndexPath)

	tx, err := Begin(ctx, repo, "phase-aborted")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Prepare(ctx, phaseMatched); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
	}

	operations := []struct {
		name string
		call func() error
	}{
		{name: "Prepare", call: func() error { return tx.Prepare(ctx, phaseMatched) }},
		{name: "IsolateUnstaged", call: func() error { return tx.IsolateUnstaged(ctx, phaseMatched) }},
		{name: "StartTasks", call: func() error { return tx.StartTasks(ctx) }},
		{name: "ObserveTasks", call: func() error { return tx.ObserveTasks(ctx) }},
		{name: "Restage", call: func() error { return tx.Restage(ctx, phaseMatched) }},
		{name: "RestoreUnstaged", call: func() error { return tx.RestoreUnstaged(ctx) }},
		{name: "Verify", call: func() error { return tx.Verify(ctx, phaseMatched) }},
		{name: "Commit", call: func() error { return tx.Commit(ctx) }},
		{name: "Rollback", call: func() error { return tx.Rollback(ctx, errors.New("aborted")) }},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			err := operation.call()
			if err == nil || !strings.Contains(err.Error(), "transaction preparation was aborted") {
				t.Fatalf("%s error = %v, want an aborted-preparation refusal", operation.name, err)
			}
		})
	}

	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("aborted transaction changed the index: %s -> %s", indexBefore, got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("aborted transaction left a journal: %v", err)
	}
	if _, err := os.Lstat(tx.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("aborted transaction left its directory: %v", err)
	}
}

func TestPhaseRejectsOperationsBeforeTheirPhase(t *testing.T) {
	t.Parallel()
	root, repo, tx := phasePrepared(t, "phase-order")
	journalBefore := phaseJournalBytes(t, repo)
	indexBefore := fileSHA(t, repo.IndexPath)

	operations := []struct {
		name string
		call func() error
	}{
		{name: "ObserveTasks", call: func() error { return tx.ObserveTasks(context.Background()) }},
		{name: "Restage", call: func() error { return tx.Restage(context.Background(), phaseMatched) }},
		{name: "RestoreUnstaged", call: func() error { return tx.RestoreUnstaged(context.Background()) }},
		{name: "Verify", call: func() error { return tx.Verify(context.Background(), phaseMatched) }},
		{name: "Commit", call: func() error { return tx.Commit(context.Background()) }},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			err := operation.call()
			if !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("%s error = %v, want ErrRecoveryRequired", operation.name, err)
			}
			if !strings.Contains(err.Error(), "does not allow this operation") {
				t.Fatalf("%s error = %v, want the phase guard named", operation.name, err)
			}
		})
	}

	if tx.phase != PhasePrepared {
		t.Fatalf("phase = %q, want %q", tx.phase, PhasePrepared)
	}
	if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
		t.Fatal("rejected out-of-order operations changed the journal bytes")
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("rejected out-of-order operations changed the index: %s -> %s", indexBefore, got)
	}
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("rejected out-of-order operations changed the worktree: %q", got)
	}
}

func TestPhaseRestageRequiresObservedTasks(t *testing.T) {
	t.Parallel()
	root, repo, tx := phasePrepared(t, "phase-unobserved")
	ctx := context.Background()
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	journalBefore := phaseJournalBytes(t, repo)
	indexBefore := fileSHA(t, repo.IndexPath)

	err := tx.Restage(ctx, phaseMatched)
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Restage error = %v, want ErrRecoveryRequired", err)
	}
	if !strings.Contains(err.Error(), "ObserveTasks must record") {
		t.Fatalf("Restage error = %v, want the unobserved-task guard named", err)
	}
	phaseRequireEvidence(t, tx, repo, PhaseRunning)
	if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
		t.Fatal("rejected Restage changed the journal bytes")
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("rejected Restage changed the index: %s -> %s", indexBefore, got)
	}
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("rejected Restage changed the worktree: %q", got)
	}
}

func TestPhaseMatchedSetChangeRejected(t *testing.T) {
	t.Parallel()
	t.Run("isolate", func(t *testing.T) {
		root, repo, tx := phasePrepared(t, "phase-matched-isolate")
		journalBefore := phaseJournalBytes(t, repo)
		indexBefore := fileSHA(t, repo.IndexPath)

		for _, matched := range [][]string{{"a.txt", "b.txt"}, {"b.txt"}} {
			err := tx.IsolateUnstaged(context.Background(), matched)
			if err == nil || !strings.Contains(err.Error(), "matched set changed during the transaction") {
				t.Fatalf("IsolateUnstaged(%q) error = %v, want a matched-set change", matched, err)
			}
			if errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("IsolateUnstaged(%q) error = %v, want a plain matched-set error", matched, err)
			}
		}

		if tx.phase != PhasePrepared {
			t.Fatalf("phase = %q, want %q", tx.phase, PhasePrepared)
		}
		if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
			t.Fatal("matched-set refusal changed the journal bytes")
		}
		if got := fileSHA(t, repo.IndexPath); got != indexBefore {
			t.Fatalf("matched-set refusal changed the index: %s -> %s", indexBefore, got)
		}
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("matched-set refusal changed the worktree: %q", got)
		}
	})

	t.Run("restage", func(t *testing.T) {
		root, repo, tx := phasePrepared(t, "phase-matched-restage")
		phaseStartRunning(t, tx)
		journalBefore := phaseJournalBytes(t, repo)
		indexBefore := fileSHA(t, repo.IndexPath)

		err := tx.Restage(context.Background(), []string{"a.txt", "b.txt"})
		if err == nil || !strings.Contains(err.Error(), "matched set changed during the transaction") {
			t.Fatalf("Restage error = %v, want a matched-set change", err)
		}
		if errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Restage error = %v, want a plain matched-set error", err)
		}
		if tx.phase != PhaseRunning {
			t.Fatalf("phase = %q, want %q", tx.phase, PhaseRunning)
		}
		if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
			t.Fatal("matched-set refusal changed the journal bytes")
		}
		if got := fileSHA(t, repo.IndexPath); got != indexBefore {
			t.Fatalf("matched-set refusal changed the index: %s -> %s", indexBefore, got)
		}
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("matched-set refusal changed the worktree: %q", got)
		}
	})

	t.Run("verify", func(t *testing.T) {
		root, repo, tx := phasePrepared(t, "phase-matched-verify")
		phaseReachRestoring(t, tx)
		journalBefore := phaseJournalBytes(t, repo)
		indexBefore := fileSHA(t, repo.IndexPath)

		err := tx.Verify(context.Background(), []string{"a.txt", "b.txt"})
		if err == nil || !strings.Contains(err.Error(), "matched set changed during the transaction") {
			t.Fatalf("Verify error = %v, want a matched-set change", err)
		}
		if errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Verify error = %v, want a plain matched-set error", err)
		}
		phaseRequireEvidence(t, tx, repo, PhaseRestoring)
		if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
			t.Fatal("matched-set refusal changed the journal bytes")
		}
		if got := fileSHA(t, repo.IndexPath); got != indexBefore {
			t.Fatalf("matched-set refusal changed the index: %s -> %s", indexBefore, got)
		}
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("matched-set refusal changed the worktree: %q", got)
		}
	})
}

func TestPhaseProtectedDriftRejectsCommitAndRetainsEvidence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		want  string
		drift func(t *testing.T, root string, repo gitx.Repository) func(t *testing.T, root string, repo gitx.Repository)
	}{
		{
			name: "head",
			want: "HEAD changed from",
			drift: func(t *testing.T, root string, repo gitx.Repository) func(t *testing.T, root string, repo gitx.Repository) {
				tree := strings.TrimSpace(string(runGit(t, repo, "write-tree")))
				commit := strings.TrimSpace(string(runGit(t, repo, "commit-tree", tree, "-p", "HEAD", "-m", "drift")))
				runGit(t, repo, "update-ref", "HEAD", commit)
				return func(t *testing.T, root string, repo gitx.Repository) {
					t.Helper()
					head := strings.TrimSpace(string(runGit(t, repo, "rev-parse", "--verify", "HEAD")))
					if head != commit {
						t.Fatalf("HEAD = %q, want the drifted commit %q", head, commit)
					}
				}
			},
		},
		{
			name: "branch",
			want: "branch changed from",
			drift: func(t *testing.T, root string, repo gitx.Repository) func(t *testing.T, root string, repo gitx.Repository) {
				runGit(t, repo, "branch", "drift-target", "HEAD")
				runGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/drift-target")
				return func(t *testing.T, root string, repo gitx.Repository) {
					t.Helper()
					branch := strings.TrimSpace(string(runGit(t, repo, "symbolic-ref", "--quiet", "--short", "HEAD")))
					if branch != "drift-target" {
						t.Fatalf("branch = %q, want %q", branch, "drift-target")
					}
				}
			},
		},
		{
			name: "index",
			want: "effective index changed outside the transaction",
			drift: func(t *testing.T, root string, repo gitx.Repository) func(t *testing.T, root string, repo gitx.Repository) {
				writeTestFile(t, root, "foreign.txt", "foreign\n")
				stage(t, repo, "foreign.txt")
				return func(t *testing.T, root string, repo gitx.Repository) {
					t.Helper()
					if got := indexContent(t, repo, "foreign.txt"); got != "foreign\n" {
						t.Fatalf("foreign index content = %q, want untouched drift", got)
					}
				}
			},
		},
		{
			name: "worktree",
			want: "matched worktree content changed after the last verified checkpoint",
			drift: func(t *testing.T, root string, repo gitx.Repository) func(t *testing.T, root string, repo gitx.Repository) {
				writeTestFile(t, root, "a.txt", "drifted\n")
				return func(t *testing.T, root string, repo gitx.Repository) {
					t.Helper()
					if got := readTestFile(t, root, "a.txt"); got != "drifted\n" {
						t.Fatalf("matched worktree = %q, want untouched drift", got)
					}
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, repo, tx := phaseVerified(t, "phase-drift-"+test.name)
			verifyDrift := test.drift(t, root, repo)
			journalBefore := phaseJournalBytes(t, repo)
			indexBefore := fileSHA(t, repo.IndexPath)

			err := tx.Commit(context.Background())
			if !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("Commit error = %v, want ErrRecoveryRequired", err)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Commit error = %v, want %q", err, test.want)
			}
			phaseRequireEvidence(t, tx, repo, PhaseVerifying)
			if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
				t.Fatal("refused Commit changed the journal bytes")
			}
			if got := fileSHA(t, repo.IndexPath); got != indexBefore {
				t.Fatalf("refused Commit changed the index: %s -> %s", indexBefore, got)
			}
			verifyDrift(t, root, repo)
		})
	}
}

func TestPhasePersistFailurePreservesEvidence(t *testing.T) {
	t.Parallel()
	t.Run("verify", func(t *testing.T) {
		root, repo, tx := phasePrepared(t, "phase-persist-verify")
		phaseReachRestoring(t, tx)
		journalBefore := phaseJournalBytes(t, repo)
		indexBefore := fileSHA(t, repo.IndexPath)
		restore := phaseBlockJournal(t, tx)
		defer restore()

		err := tx.Verify(context.Background(), phaseMatched)
		if err == nil {
			t.Fatal("Verify succeeded with a blocked journal destination")
		}
		if errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Verify error = %v, want the underlying journal write failure", err)
		}
		phaseRequireEvidence(t, tx, repo, PhaseRestoring)
		if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
			t.Fatal("failed Verify changed the previous journal bytes")
		}
		if got := fileSHA(t, repo.IndexPath); got != indexBefore {
			t.Fatalf("failed Verify changed the index: %s -> %s", indexBefore, got)
		}
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("failed Verify changed the worktree: %q", got)
		}

		restore()
		if err := tx.Verify(context.Background(), phaseMatched); err != nil {
			t.Fatalf("Verify after restoring the journal destination = %v, want success", err)
		}
		if tx.phase != PhaseVerifying {
			t.Fatalf("phase = %q, want %q", tx.phase, PhaseVerifying)
		}
	})

	t.Run("commit", func(t *testing.T) {
		root, repo, tx := phaseVerified(t, "phase-persist-commit")
		journalBefore := phaseJournalBytes(t, repo)
		indexBefore := fileSHA(t, repo.IndexPath)
		restore := phaseBlockJournal(t, tx)
		defer restore()

		err := tx.Commit(context.Background())
		if err == nil {
			t.Fatal("Commit succeeded with a blocked journal destination")
		}
		if errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Commit error = %v, want the underlying journal write failure", err)
		}
		phaseRequireEvidence(t, tx, repo, PhaseVerifying)
		if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
			t.Fatal("failed Commit changed the previous journal bytes")
		}
		if got := fileSHA(t, repo.IndexPath); got != indexBefore {
			t.Fatalf("failed Commit changed the index: %s -> %s", indexBefore, got)
		}
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("failed Commit changed the worktree: %q", got)
		}

		restore()
		if err := tx.Commit(context.Background()); err != nil {
			t.Fatalf("Commit after restoring the journal destination = %v, want success", err)
		}
		for _, path := range []string{journalPath(t, repo), tx.backupPath, tx.Dir} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("committed cleanup left %s: %v", path, err)
			}
		}
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("committed worktree = %q, want unchanged content", got)
		}
	})

	t.Run("rollback", func(t *testing.T) {
		root, repo, tx := phasePrepared(t, "phase-persist-rollback")
		ctx := context.Background()
		if err := tx.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, root, "a.txt", "task output\n")
		if err := tx.ObserveTasks(ctx); err != nil {
			t.Fatal(err)
		}
		journalBefore := phaseJournalBytes(t, repo)
		indexBefore := fileSHA(t, repo.IndexPath)
		restore := phaseBlockJournal(t, tx)
		defer restore()

		err := tx.Rollback(ctx, errors.New("task failed"))
		if err == nil {
			t.Fatal("Rollback succeeded with a blocked journal destination")
		}
		if errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Rollback error = %v, want the underlying journal write failure", err)
		}
		phaseRequireEvidence(t, tx, repo, PhaseRunning)
		if got := phaseJournalBytes(t, repo); !bytes.Equal(got, journalBefore) {
			t.Fatal("failed Rollback changed the previous journal bytes")
		}
		if got := fileSHA(t, repo.IndexPath); got != indexBefore {
			t.Fatalf("failed Rollback changed the index: %s -> %s", indexBefore, got)
		}
		if got := readTestFile(t, root, "a.txt"); got != "task output\n" {
			t.Fatalf("failed Rollback changed the worktree: %q", got)
		}

		restore()
		if err := tx.Rollback(ctx, errors.New("task failed")); err != nil {
			t.Fatalf("Rollback after restoring the journal destination = %v, want success", err)
		}
		if got := readTestFile(t, root, "a.txt"); got != "original\n" {
			t.Fatalf("rollback worktree = %q, want the exact original", got)
		}
		for _, path := range []string{journalPath(t, repo), tx.backupPath, tx.Dir} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rolled-back cleanup left %s: %v", path, err)
			}
		}
	})
}
