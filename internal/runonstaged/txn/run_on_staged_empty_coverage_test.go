package txn

// These tests close the remaining empty-result proof outcomes with the existing
// fake-Git shim and focused real fixtures. Every fixture is a disposable
// repository under t.TempDir; no live repository, hook, lock, or journal is
// touched.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// emptyProofInputs computes the already-available proof inputs without touching
// the live index or running a staging command.
func emptyProofInputs(t *testing.T, tx *Transaction) (map[string]string, []string) {
	t.Helper()
	ctx := context.Background()
	snapshot, err := tx.snapshotWorktree(ctx, tx.matched)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := tx.expectedStagedOIDs(ctx, snapshot.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	toRestage := tx.pathsToRestage(expected)
	if len(toRestage) == 0 {
		t.Fatal("fixture has no changed path for the empty-result proof")
	}
	return expected, toRestage
}

// unbornRunningFixture stages one addition in an unborn repository and advances
// the transaction to a task deletion at PhaseRunning.
func unbornRunningFixture(t *testing.T, id string) (string, *Transaction) {
	t.Helper()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "added\n")
	stage(t, repo, "a.txt")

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
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	return root, tx
}

func TestEmptyResultProofRejectsBaselineReadFailures(t *testing.T) {
	t.Run("unborn_index_entries", func(t *testing.T) {
		_, tx := unbornRunningFixture(t, "baseline-unborn-failure")
		expected, toRestage := emptyProofInputs(t, tx)
		installFakeGit(t, "fail", fakeGitCommand("ls-files"), nil)

		err := tx.refuseEmptyStagedResult(context.Background(), toRestage, expected)
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("error = %v, want ErrRecoveryRequired", err)
		}
		if !strings.Contains(err.Error(), "inspect the original staged state") {
			t.Fatalf("error = %q, want the baseline diagnostic", err)
		}
	})

	t.Run("cached_diff", func(t *testing.T) {
		_, _, tx, _ := emptyResultFixture(t, "baseline-diff-failure")
		expected, toRestage := emptyProofInputs(t, tx)
		installFakeGit(t, "fail", fakeGitCommand("diff-index"), nil)

		err := tx.refuseEmptyStagedResult(context.Background(), toRestage, expected)
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("error = %v, want ErrRecoveryRequired", err)
		}
		if !strings.Contains(err.Error(), "inspect the original staged state") {
			t.Fatalf("error = %q, want the baseline diagnostic", err)
		}
	})
}

func TestEmptyResultProofRejectsHeadMetadataFailures(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		env     map[string]string
		wantErr string
	}{
		{
			name:    "git_error",
			mode:    "fail",
			wantErr: "read HEAD entries for the empty-result proof",
		},
		{
			name:    "missing_separator",
			mode:    "wrong-bytes",
			wantErr: "missing path separator",
		},
		{
			name:    "malformed_fields",
			mode:    "path",
			env:     map[string]string{fakeGitPathOutputEnv: "100644 blob\tabc"},
			wantErr: "want mode, type, and object ID",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, tx, _ := emptyResultFixture(t, "head-metadata-"+tc.name)
			expected, toRestage := emptyProofInputs(t, tx)
			installFakeGit(t, tc.mode, fakeGitCommand("ls-tree"), tc.env)

			err := tx.refuseEmptyStagedResult(context.Background(), toRestage, expected)
			if !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("error = %v, want ErrRecoveryRequired", err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestEmptyResultProofRejectsIndexModeReadFailure(t *testing.T) {
	ctx := context.Background()
	root, repo := testRepo(t)
	runGit(t, repo, "config", "core.filemode", "false")
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "staged\n")
	stage(t, repo, "a.txt")

	tx, err := Begin(ctx, repo, "mode-read-failure")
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
	writeTestFile(t, root, "a.txt", "base\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if tx.modesOn {
		t.Fatal("core.filemode=false was not respected")
	}
	expected, toRestage := emptyProofInputs(t, tx)
	installFakeGit(t, "fail", fakeGitCommand("ls-files"), nil)

	err = tx.refuseEmptyStagedResult(ctx, toRestage, expected)
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want ErrRecoveryRequired", err)
	}
	if !strings.Contains(err.Error(), "read original index modes") {
		t.Fatalf("error = %q, want the mode diagnostic", err)
	}
}

// TestRestageRefusesStagedAdditionDeletionReturningToHead covers the non-unborn
// deletion whose path is absent from HEAD: deleting the staged addition leaves
// the index equal to HEAD, so the run is refused.
func TestRestageRefusesStagedAdditionDeletionReturningToHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "b.txt", "b\n")
	stage(t, repo, "b.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "new\n")
	stage(t, repo, "a.txt")
	stagedOID := indexOID(t, repo, "a.txt")

	tx, err := Begin(ctx, repo, "addition-deletion")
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
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	restageErr := tx.Restage(ctx, phaseMatched)
	if !errors.Is(restageErr, ErrEmptyStagedResult) {
		t.Fatalf("Restage = %v, want ErrEmptyStagedResult", restageErr)
	}
	if got := indexOID(t, repo, "a.txt"); got != stagedOID {
		t.Fatalf("index OID = %q, want the staged %q", got, stagedOID)
	}
	if err := tx.Rollback(ctx, restageErr); err != nil {
		t.Fatalf("Rollback = %v, want success", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != "new\n" {
		t.Fatalf("worktree = %q, want the original staged content", got)
	}
}

// TestRestageAllowsNewFileChangeWithExistingHead covers a matched path absent
// from HEAD whose task still leaves a staged change: the result stays nonempty.
func TestRestageAllowsNewFileChangeWithExistingHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "b.txt", "b\n")
	stage(t, repo, "b.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "new\n")
	stage(t, repo, "a.txt")

	tx, err := Begin(ctx, repo, "addition-change")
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
	writeTestFile(t, root, "a.txt", "task\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, phaseMatched); err != nil {
		t.Fatalf("Restage = %v, want success for a changed new file", err)
	}
	if got := indexContent(t, repo, "a.txt"); got != "task\n" {
		t.Fatalf("index content = %q, want the task output", got)
	}
	completeTransaction(t, tx, phaseMatched)
}

// TestEmptyResultProofAllowsChangeFromCleanIndex covers the defensive baseline
// check: when the original index already equals HEAD, a task-introduced change
// cannot be empty and is allowed even though the matched set is nonempty.
func TestEmptyResultProofAllowsChangeFromCleanIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")

	tx, err := Begin(ctx, repo, "clean-index-change")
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
	writeTestFile(t, root, "a.txt", "task\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, phaseMatched); err != nil {
		t.Fatalf("Restage = %v, want success for a change from a clean index", err)
	}
	if got := indexContent(t, repo, "a.txt"); got != "task\n" {
		t.Fatalf("index content = %q, want the task output", got)
	}
	completeTransaction(t, tx, phaseMatched)
}

// TestRestageAllowsUnbornChange covers the unborn loop's nonempty expected
// branch with every changed path inside the restaged set.
func TestRestageAllowsUnbornChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "added\n")
	stage(t, repo, "a.txt")

	tx, err := Begin(ctx, repo, "unborn-change")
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
	writeTestFile(t, root, "a.txt", "task\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, phaseMatched); err != nil {
		t.Fatalf("Restage = %v, want success for a changed unborn entry", err)
	}
	if got := indexContent(t, repo, "a.txt"); got != "task\n" {
		t.Fatalf("index content = %q, want the task output", got)
	}
}
