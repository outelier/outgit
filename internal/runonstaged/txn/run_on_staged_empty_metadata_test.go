package txn

// These tests cover the metadata-only empty-result proof: it must not invoke
// clean filters or run `git add`, it must use the original index mode when
// core.filemode is ignored, it must match literal pathnames, and it must treat
// any remaining staged difference as nonempty. Every fixture is a disposable
// repository under t.TempDir.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestEmptyResultProofDoesNotRunCleanFilters proves the proof reuses the
// already-computed expected object IDs: no clean filter runs and no object is
// staged between the expected computation and the refusal.
func TestEmptyResultProofDoesNotRunCleanFilters(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the filter fixture uses a POSIX shell script")
	}
	ctx := context.Background()
	root, repo := testRepo(t)
	rootTemp := t.TempDir()
	counter := filepath.Join(rootTemp, "filter-count")
	script := filepath.Join(rootTemp, "clean-filter.sh")
	body := "#!/bin/sh\nprintf x >> '" + counter + "'\ncat\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "config", "filter.counter.clean", script)
	writeTestFile(t, root, ".gitattributes", "*.txt filter=counter\n")
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, ".gitattributes", "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "staged\n")
	stage(t, repo, "a.txt")

	tx, err := Begin(ctx, repo, "filter-proof")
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

	snapshot, err := tx.snapshotWorktree(ctx, tx.matched)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := tx.expectedStagedOIDs(ctx, snapshot.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	toRestage := tx.pathsToRestage(expected)
	if len(toRestage) != 1 {
		t.Fatalf("toRestage = %v, want [a.txt]", toRestage)
	}
	before := filterInvocations(t, counter)
	if err := tx.refuseEmptyStagedResult(ctx, toRestage, expected); !errors.Is(err, ErrEmptyStagedResult) {
		t.Fatalf("refuseEmptyStagedResult = %v, want ErrEmptyStagedResult", err)
	}
	if after := filterInvocations(t, counter); after != before {
		t.Fatalf("clean filter ran %d extra time(s) during the proof", after-before)
	}
}

func filterInvocations(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return len(data)
}

// TestEmptyResultProofUsesOriginalIndexModeWhenFilemodeIgnored proves the
// staged mode comes from the original index when core.filemode is not
// respected, so a worktree-only executable-bit change cannot mask an empty
// content result.
func TestEmptyResultProofUsesOriginalIndexModeWhenFilemodeIgnored(t *testing.T) {
	t.Parallel()
	requireFileMode(t)
	ctx := context.Background()
	root, repo := testRepo(t)
	runGit(t, repo, "config", "core.filemode", "false")
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "staged\n")
	stage(t, repo, "a.txt")

	tx, err := Begin(ctx, repo, "filemode-false")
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
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if tx.modesOn {
		t.Fatal("core.filemode=false was not respected")
	}
	if err := tx.Restage(ctx, phaseMatched); !errors.Is(err, ErrEmptyStagedResult) {
		t.Fatalf("Restage = %v, want ErrEmptyStagedResult from the original index mode", err)
	}
}

// TestEmptyResultProofMatchesLiteralPathnames proves HEAD lookup is literal:
// a pathname with glob metacharacters must match itself, not another path.
func TestEmptyResultProofMatchesLiteralPathnames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	const name = "a[1].txt"
	writeTestFile(t, root, name, "base\n")
	stage(t, repo, name)
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, name, "staged\n")
	stage(t, repo, name)

	tx, err := Begin(ctx, repo, "literal-path")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, []string{name}); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, name, "base\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, []string{name}); !errors.Is(err, ErrEmptyStagedResult) {
		t.Fatalf("Restage = %v, want ErrEmptyStagedResult for the literal pathname", err)
	}
}

// TestEmptyResultProofAllowsAnotherMatchedPathDifference proves the refusal is
// whole-index: a second matched path that still differs from HEAD keeps the
// result nonempty even when the first path returns to HEAD.
func TestEmptyResultProofAllowsAnotherMatchedPathDifference(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base-a\n")
	writeTestFile(t, root, "b.txt", "base-b\n")
	stage(t, repo, "a.txt", "b.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "staged-a\n")
	writeTestFile(t, root, "b.txt", "staged-b\n")
	stage(t, repo, "a.txt", "b.txt")

	tx, err := Begin(ctx, repo, "multi-matched")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	matched := []string{"a.txt", "b.txt"}
	if err := tx.Prepare(ctx, matched); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "base-a\n")
	writeTestFile(t, root, "b.txt", "task-b\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, matched); err != nil {
		t.Fatalf("Restage = %v, want success while b.txt still differs from HEAD", err)
	}
	if got := indexContent(t, repo, "a.txt"); got != "base-a\n" {
		t.Fatalf("a.txt index content = %q, want HEAD content", got)
	}
	if got := indexContent(t, repo, "b.txt"); got != "task-b\n" {
		t.Fatalf("b.txt index content = %q, want the task output", got)
	}
	completeTransaction(t, tx, matched)
}

// TestEmptyResultProofAllowsUnbornDeletionWithAnotherStagedEntry proves that in
// an unborn repository an unrelated staged addition keeps the result nonempty
// even when the matched deletion is itself empty-to-HEAD.
func TestEmptyResultProofAllowsUnbornDeletionWithAnotherStagedEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	writeTestFile(t, root, "b.txt", "b\n")
	stage(t, repo, "a.txt", "b.txt")

	tx, err := Begin(ctx, repo, "unborn-unrelated")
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
	if err := tx.Restage(ctx, phaseMatched); err != nil {
		t.Fatalf("Restage = %v, want success while b.txt remains staged", err)
	}
	if got := indexOID(t, repo, "a.txt"); got != "" {
		t.Fatalf("a.txt index OID = %q, want the deletion", got)
	}
	if got := indexContent(t, repo, "b.txt"); got != "b\n" {
		t.Fatalf("b.txt index content = %q, want the unrelated staged entry", got)
	}
	completeTransaction(t, tx, phaseMatched)
}
