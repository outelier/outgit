package txn

// Regression: isolating unstaged changes must not publish the unstaged worktree
// blob into the repository object database. Isolation restores only the literal
// partial paths from the effective index, so staged content and the exact index
// bytes are unchanged.

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

func TestIsolateDoesNotPublishUnstagedBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	paths := []string{"a.txt"}
	writeTestFile(t, root, paths[0], "staged\n")
	stage(t, repo, paths[0])
	writeTestFile(t, root, paths[0], "staged\nunstaged\n")

	blob := strings.TrimSpace(string(runGit(t, repo, "hash-object", "--no-filters", "--", paths[0])))
	if _, err := repo.Run(ctx, "cat-file", "-e", blob+"^{blob}"); err == nil {
		t.Fatal("fixture already contains the unstaged blob")
	}

	txn, err := Begin(ctx, repo, "unstaged-object-scope")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(ctx, paths); err != nil {
		t.Fatal(err)
	}
	indexBefore, err := os.ReadFile(txn.IndexPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := txn.IsolateUnstaged(ctx, paths); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.Run(ctx, "cat-file", "-e", blob+"^{blob}"); err == nil {
		t.Fatalf("isolation published unstaged blob %s to the repository object database", blob)
	}
	if got := readTestFile(t, root, paths[0]); got != "staged\n" {
		t.Fatalf("isolated worktree = %q, want staged content", got)
	}
	indexAfter, err := os.ReadFile(txn.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexAfter, indexBefore) {
		t.Fatal("isolation changed the effective index bytes")
	}
}
