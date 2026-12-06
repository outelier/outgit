package txn

// These tests cover the empty-result refusal: a run whose tasks revert an
// originally nonempty staged selection to the transaction HEAD must not leave an
// empty effective Git index diff. Every fixture is a disposable repository under
// t.TempDir; no live repository, hook, lock, or journal is touched.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

// emptyResultFixture creates a committed repository whose staged a.txt differs
// from HEAD, then advances a transaction to PhaseRunning with a task output that
// restores the HEAD content. It returns the staged object ID so callers can
// prove the live index never moved.
func emptyResultFixture(t *testing.T, id string) (string, gitx.Repository, *Transaction, string) {
	t.Helper()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "staged\n")
	stage(t, repo, "a.txt")
	stagedOID := indexOID(t, repo, "a.txt")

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
	writeTestFile(t, root, "a.txt", "base\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if tx.phase != PhaseRunning {
		t.Fatalf("phase = %q, want %q", tx.phase, PhaseRunning)
	}
	return root, repo, tx, stagedOID
}

// TestRestageRefusesEmptyStagedResult proves Restage refuses before any live
// index mutation when the task output would make the effective index equal to
// HEAD. The refusal is a plain exit-1 diagnostic, not a recovery state, and the
// existing verified rollback restores the original matched worktree and staging.
func TestRestageRefusesEmptyStagedResult(t *testing.T) {
	t.Parallel()
	root, repo, tx, stagedOID := emptyResultFixture(t, "empty-result")
	ctx := context.Background()
	indexBefore := indexSnapshot(t, tx)
	backupBefore := fileSHA(t, tx.backupPath)
	journalBefore, err := os.ReadFile(tx.journalPath)
	if err != nil {
		t.Fatal(err)
	}

	restageErr := tx.Restage(ctx, phaseMatched)
	if !errors.Is(restageErr, ErrEmptyStagedResult) {
		t.Fatalf("Restage error = %v, want ErrEmptyStagedResult", restageErr)
	}
	if errors.Is(restageErr, ErrRecoveryRequired) {
		t.Fatalf("Restage error = %v, want a plain refusal, not recovery", restageErr)
	}
	if !strings.Contains(restageErr.Error(), "empty") {
		t.Fatalf("Restage error = %q, want an explicit empty-index diagnostic", restageErr)
	}
	if tx.phase != PhaseRunning {
		t.Fatalf("phase = %q, want %q before rollback", tx.phase, PhaseRunning)
	}
	if got := indexSnapshot(t, tx); got != indexBefore {
		t.Fatalf("effective index changed on refusal: %s -> %s", indexBefore, got)
	}
	if got := fileSHA(t, tx.backupPath); got != backupBefore {
		t.Fatalf("index backup changed on refusal: %s -> %s", backupBefore, got)
	}
	journalAfter, err := os.ReadFile(tx.journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(journalAfter) != string(journalBefore) {
		t.Fatal("journal bytes changed on refusal")
	}

	if err := tx.Rollback(ctx, restageErr); err != nil {
		t.Fatalf("Rollback after refusal = %v, want success", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != "staged\n" {
		t.Fatalf("worktree = %q, want the original staged content", got)
	}
	if got := indexOID(t, repo, "a.txt"); got != stagedOID {
		t.Fatalf("index OID = %q, want the original staged %q", got, stagedOID)
	}
	if _, statErr := os.Lstat(tx.backupPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("index backup remains after rollback: %v", statErr)
	}
	if _, statErr := os.Lstat(tx.journalPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("journal remains after rollback: %v", statErr)
	}
}

// TestRestageAllowsEmptyMatchedResultWithUnrelatedStagedEntry proves the
// refusal is about the whole effective index diff: an unrelated staged entry
// keeps the result nonempty even when every matched path returns to HEAD.
func TestRestageAllowsEmptyMatchedResultWithUnrelatedStagedEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	writeTestFile(t, root, "b.txt", "b-base\n")
	stage(t, repo, "a.txt", "b.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "staged\n")
	writeTestFile(t, root, "b.txt", "b-staged\n")
	stage(t, repo, "a.txt", "b.txt")

	tx, err := Begin(ctx, repo, "unrelated-staged")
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
	if err := tx.Restage(ctx, phaseMatched); err != nil {
		t.Fatalf("Restage = %v, want success while b.txt remains staged", err)
	}
	if got := indexContent(t, repo, "a.txt"); got != "base\n" {
		t.Fatalf("a.txt index content = %q, want the HEAD content", got)
	}
	if got := indexContent(t, repo, "b.txt"); got != "b-staged\n" {
		t.Fatalf("b.txt index content = %q, want the unrelated staged content", got)
	}
	completeTransaction(t, tx, phaseMatched)
}

// TestRestagePreservesIntentionallyEmptyStagedSelection proves a transaction
// with no staged selection at all is not refused; only a nonempty selection
// collapsing to empty is.
func TestRestagePreservesIntentionallyEmptyStagedSelection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")

	tx, err := Begin(ctx, repo, "intentionally-empty")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, nil); err != nil {
		t.Fatalf("Restage = %v, want an intentionally empty selection to succeed", err)
	}
	completeTransaction(t, tx, nil)
}

// TestRestageRefusesDeletionThatEmptiesUnbornIndex proves the unborn comparison
// against the empty tree: deleting the only staged addition leaves no staged
// diff and is refused.
func TestRestageRefusesDeletionThatEmptiesUnbornIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "added\n")
	stage(t, repo, "a.txt")
	stagedOID := indexOID(t, repo, "a.txt")

	tx, err := Begin(ctx, repo, "unborn-empty")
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
		t.Fatalf("Restage error = %v, want ErrEmptyStagedResult", restageErr)
	}
	if got := indexOID(t, repo, "a.txt"); got != stagedOID {
		t.Fatalf("index OID = %q, want the staged %q", got, stagedOID)
	}
	if err := tx.Rollback(ctx, restageErr); err != nil {
		t.Fatalf("Rollback = %v, want success", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != "added\n" {
		t.Fatalf("worktree = %q, want the original staged content", got)
	}
}

// TestRestageRefusesModeOnlyRevert proves a task that restores the HEAD file
// mode also counts as an empty effective index diff.
func TestRestageRefusesModeOnlyRevert(t *testing.T) {
	t.Parallel()
	requireFileMode(t)
	ctx := context.Background()
	root, repo := testRepo(t)
	runGit(t, repo, "config", "core.filemode", "true")
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	stage(t, repo, "a.txt")
	if got := indexMode(t, repo, "a.txt"); got != "100755" {
		t.Fatalf("staged mode = %q, want 100755", got)
	}

	tx, err := Begin(ctx, repo, "mode-revert")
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
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, phaseMatched); !errors.Is(err, ErrEmptyStagedResult) {
		t.Fatalf("Restage error = %v, want ErrEmptyStagedResult", err)
	}
	if got := indexMode(t, repo, "a.txt"); got != "100755" {
		t.Fatalf("index mode = %q, want the original staged 100755", got)
	}
}

// TestRestageEmptyRefusalUsesEffectiveIndexOnly proves a path-limited run
// compares the temporary effective index against HEAD and never mutates the
// repository's parent index.
func TestRestageEmptyRefusalUsesEffectiveIndexOnly(t *testing.T) {
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")

	alternate := filepath.Join(repo.GitDir, "outgit-alternate-index")
	runGitIndex(t, repo, alternate, "read-tree", "HEAD")
	writeTestFile(t, root, "a.txt", "staged\n")
	runGitIndex(t, repo, alternate, "add", "--", "a.txt")
	alternateBefore := fileSHA(t, alternate)
	defaultBefore := fileSHA(t, repo.IndexPath)
	t.Setenv("GIT_INDEX_FILE", alternate)

	tx, err := Begin(ctx, repo, "alternate-empty")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if tx.IndexPath != alternate {
		t.Fatalf("effective index = %q, want %q", tx.IndexPath, alternate)
	}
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
	if err := tx.Restage(ctx, phaseMatched); !errors.Is(err, ErrEmptyStagedResult) {
		t.Fatalf("Restage error = %v, want ErrEmptyStagedResult", err)
	}
	if got := fileSHA(t, alternate); got != alternateBefore {
		t.Fatalf("effective index changed on refusal: %s -> %s", alternateBefore, got)
	}
	if got := fileSHA(t, repo.IndexPath); got != defaultBefore {
		t.Fatalf("parent index changed: %s -> %s", defaultBefore, got)
	}
}

// TestRestageEmptyRefusalComparesTemporaryCommitIndexToHead covers the amend
// shape: Git's temporary commit index with an existing parent HEAD must also
// refuse when the task output resolves to that parent tree.
func TestRestageEmptyRefusalComparesTemporaryCommitIndexToHead(t *testing.T) {
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")

	temporary := filepath.Join(repo.GitDir, fmt.Sprintf("next-index-%d.lock", os.Getpid()))
	runGitIndex(t, repo, temporary, "read-tree", "HEAD")
	writeTestFile(t, root, "a.txt", "staged\n")
	runGitIndex(t, repo, temporary, "add", "--", "a.txt")
	defaultBefore := fileSHA(t, repo.IndexPath)
	t.Setenv("GIT_INDEX_FILE", temporary)
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "1")

	tx, err := Begin(ctx, repo, "temporary-commit-empty")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if tx.IndexRole != IndexTemporaryCommit {
		t.Fatalf("index role = %q, want %q", tx.IndexRole, IndexTemporaryCommit)
	}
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
	if err := tx.Restage(ctx, phaseMatched); !errors.Is(err, ErrEmptyStagedResult) {
		t.Fatalf("Restage error = %v, want ErrEmptyStagedResult", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != defaultBefore {
		t.Fatalf("parent index changed: %s -> %s", defaultBefore, got)
	}
	if err := tx.Rollback(ctx, err); err != nil {
		t.Fatalf("Rollback = %v, want success", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != "staged\n" {
		t.Fatalf("worktree = %q, want the original staged content", got)
	}
}
