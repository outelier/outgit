package txn

// Regression coverage for metadata admission. Every fixture is a disposable Git
// repository or temporary directory. The tests only inspect foreign bytes; they
// never modify a redirect target, a stranded transaction, or a Git lock.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

func metadataRoots(t *testing.T, repo gitx.Repository) (string, string) {
	t.Helper()
	ctx := context.Background()
	lockPath, err := gitPath(ctx, repo, "outgit/run-on-staged/lock")
	if err != nil {
		t.Fatal(err)
	}
	txnPath, err := gitPath(ctx, repo, "outgit/run-on-staged/txn/probe")
	if err != nil {
		t.Fatal(err)
	}
	runOnStagedRoot := filepath.Dir(lockPath)
	if err := os.MkdirAll(filepath.Dir(runOnStagedRoot), 0o700); err != nil {
		t.Fatal(err)
	}
	return runOnStagedRoot, filepath.Dir(txnPath)
}

func TestBeginRefusesRunOnStagedSymlinkWithoutMutation(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	_, repo := testRepo(t)
	runOnStagedRoot, _ := metadataRoots(t, repo)

	target := filepath.Join(t.TempDir(), "redirected")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(target, "foreign.txt")
	if err := os.WriteFile(sentinel, []byte("foreign bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, runOnStagedRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(runOnStagedRoot) })

	if _, err := Begin(context.Background(), repo, "redirected-outgit"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin through an outgit symlink = %v, want ErrRecoveryRequired", err)
	}

	info, err := os.Lstat(runOnStagedRoot)
	if err != nil {
		t.Fatalf("outgit symlink was removed: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("outgit symlink was replaced")
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "foreign bytes\n" {
		t.Fatalf("redirect target bytes = %q, %v; want unchanged", got, err)
	}
	if _, err := os.Lstat(filepath.Join(target, "journal.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written below the redirect: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(target, "txn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory was created below the redirect: %v", err)
	}
}

func TestBeginRefusesTxnSymlinkWithoutMutation(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	_, repo := testRepo(t)
	runOnStagedRoot, txnRoot := metadataRoots(t, repo)
	if err := os.MkdirAll(runOnStagedRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "redirected-txn")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(target, "foreign.txt")
	if err := os.WriteFile(sentinel, []byte("foreign txn bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, txnRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(txnRoot) })

	if _, err := Begin(context.Background(), repo, "redirected-txn"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin through a txn symlink = %v, want ErrRecoveryRequired", err)
	}

	info, err := os.Lstat(txnRoot)
	if err != nil {
		t.Fatalf("txn symlink was removed: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("txn symlink was replaced")
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "foreign txn bytes\n" {
		t.Fatalf("redirect target bytes = %q, %v; want unchanged", got, err)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 1 {
		t.Fatalf("redirect target entries = %v, %v; want only the sentinel", entries, err)
	}
	journal, err := gitPath(context.Background(), repo, "outgit/run-on-staged/journal.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written before admission: %v", err)
	}
}

func TestBeginRefusesStrandedTransactionWithDifferentRunID(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	runOnStagedRoot, txnRoot := metadataRoots(t, repo)
	stranded := filepath.Join(txnRoot, "previous-run")
	if err := os.MkdirAll(stranded, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(stranded, "index.backup")
	if err := os.WriteFile(sentinel, []byte("stranded bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Begin(context.Background(), repo, "fresh-run")
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin with a stranded entry = %v, want ErrRecoveryRequired", err)
	}
	if !strings.Contains(err.Error(), "previous-run") {
		t.Fatalf("Begin error = %v, want the stranded run id named", err)
	}

	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "stranded bytes\n" {
		t.Fatalf("stranded bytes = %q, %v; want unchanged", got, err)
	}
	if _, err := os.Lstat(filepath.Join(txnRoot, "fresh-run")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh transaction directory was created: %v", err)
	}
	journal, err := gitPath(context.Background(), repo, "outgit/run-on-staged/journal.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written for a stranded transaction: %v", err)
	}
	if _, err := os.Lstat(runOnStagedRoot); err != nil {
		t.Fatalf("physical outgit directory changed: %v", err)
	}
}

func TestBeginRefusesNonDirectoryMetadata(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	runOnStagedRoot, _ := metadataRoots(t, repo)
	if err := os.WriteFile(runOnStagedRoot, []byte("not a directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Begin(context.Background(), repo, "blocked-metadata"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin with a non-directory outgit = %v, want ErrRecoveryRequired", err)
	}
	if got, err := os.ReadFile(runOnStagedRoot); err != nil || string(got) != "not a directory\n" {
		t.Fatalf("metadata bytes = %q, %v; want unchanged", got, err)
	}
}

func TestAdmitMetadataLayoutRejectsEscape(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	if err := admitMetadataLayout(repo, t.TempDir()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("admitMetadataLayout(escape) = %v, want ErrRecoveryRequired", err)
	}
}

func TestAdmitMetadataLayoutAllowsPhysicalGitDirAlias(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	_, repo := testRepo(t)
	alias := filepath.Join(t.TempDir(), "git-alias")
	if err := os.Symlink(repo.GitDir, alias); err != nil {
		t.Fatal(err)
	}
	runOnStagedRoot := filepath.Join(repo.GitDir, "outgit", "run-on-staged")
	if err := os.MkdirAll(runOnStagedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	aliased := repo
	aliased.GitDir = alias
	if err := admitMetadataLayout(aliased, runOnStagedRoot, filepath.Join(alias, "outgit", "run-on-staged")); err != nil {
		t.Fatalf("admitMetadataLayout(physical GitDir alias) = %v, want nil", err)
	}
}

func TestObserveTasksRefusesInTreeParentRedirect(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	ctx := context.Background()
	root, repo := testRepo(t)
	paths := []string{"matched/a.txt"}
	writeTestFile(t, root, paths[0], "original\n")
	writeTestFile(t, root, "foreign/a.txt", "foreign\n")
	stage(t, repo, paths[0])
	tx, err := Begin(ctx, repo, "redirected-worktree")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, paths); err != nil {
		t.Fatal(err)
	}
	if err := tx.IsolateUnstaged(ctx, paths); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "matched")
	if err := os.Rename(parent, filepath.Join(root, "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("foreign", parent); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("ObserveTasks = %v, want refusal of an in-worktree redirect", err)
	}
	if got := readTestFile(t, root, "foreign/a.txt"); got != "foreign\n" {
		t.Fatalf("unmatched path changed: %q", got)
	}
}
