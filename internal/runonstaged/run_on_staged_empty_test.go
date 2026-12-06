package runonstaged

// These tests cover the run-level contract for the empty-result refusal: the
// task output reverts the only staged change to HEAD, the run rolls back through
// the existing verified path, and the caller receives a plain exit-1 diagnostic
// rather than a recovery state.

import (
	"context"
	"errors"
	"testing"

	"github.com/outelier/outgit/internal/runonstaged/txn"
)

func TestRunRefusesTaskThatEmptiesStagedSelection(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "base\n")
	stagePaths(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeStagedFile(t, root, "a.txt", "staged\n")
	stagePaths(t, repo, "a.txt")
	beforeOID := indexOIDAt(t, repo, repo.IndexPath, "a.txt")

	cfg := helperConfig("revert", []string{"a.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrEmptyStagedResult) {
		t.Fatalf("Run error = %v, want txn.ErrEmptyStagedResult", err)
	}
	if errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want a plain exit-1 diagnostic", err)
	}
	if !summary.RolledBack {
		t.Fatalf("RolledBack = false, want the verified rollback; summary = %#v", summary)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "staged\n" {
		t.Fatalf("worktree = %q, want the original staged content", got)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != beforeOID {
		t.Fatalf("index OID = %q, want the original staged %q", got, beforeOID)
	}
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	if entries := transactionEntries(t, repo); len(entries) != 0 {
		t.Fatalf("transaction directories remain: %v", entries)
	}
}
