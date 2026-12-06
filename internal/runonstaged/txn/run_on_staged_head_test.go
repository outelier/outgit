package txn

// Regression coverage for HEAD resolution in Begin and currentBranch. Every
// fixture is a disposable repository under t.TempDir that has been deliberately
// corrupted on disk; no live repository, hook, lock, or journal is touched.
//
// Under real Git a corrupt branch ref, a symbolic ref whose object is absent, and
// a broken symbolic target all make `rev-parse --verify HEAD^{commit}` fail. Only
// an unborn branch is not an error: its symbolic target resolves, but
// `show-ref --exists` reports the ref absent (exit 2). These tests lock in that
// distinction and that a refusal never mutates the journal, backup, or index.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/execx"
	"github.com/outelier/core/gitx"
)

// committedRepository creates a disposable repository with one commit so HEAD
// resolves to a real commit object before the test corrupts it.
func committedRepository(t *testing.T) (string, gitx.Repository) {
	t.Helper()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	return root, repo
}

// currentBranchRefPath returns the loose ref file that HEAD points at.
func currentBranchRefPath(t *testing.T, repo gitx.Repository) string {
	t.Helper()
	branch := strings.TrimSpace(string(runGit(t, repo, "symbolic-ref", "--quiet", "--short", "HEAD")))
	if branch == "" {
		t.Fatal("repository HEAD is not on a branch")
	}
	return filepath.Join(repo.GitDir, "refs", "heads", filepath.FromSlash(branch))
}

func writeRefFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestBeginRefusesUnresolvableHead proves Begin fails closed instead of adopting
// an empty HEAD when Git cannot resolve HEAD to a real commit for a reason other
// than an unborn branch. A refused Begin leaves no journal, transaction
// directory, backup, or changed index bytes.
func TestBeginRefusesUnresolvableHead(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		corrupt func(t *testing.T, repo gitx.Repository)
	}{
		{
			name: "corrupt branch ref",
			corrupt: func(t *testing.T, repo gitx.Repository) {
				writeRefFile(t, currentBranchRefPath(t, repo), "corrupt ref contents\n")
			},
		},
		{
			name: "symbolic ref missing object",
			corrupt: func(t *testing.T, repo gitx.Repository) {
				// A valid-shaped OID with no object behind it. The ref still
				// exists, so `show-ref --exists` reports success (0).
				writeRefFile(t, currentBranchRefPath(t, repo), "0123456789abcdef0123456789abcdef01234567\n")
			},
		},
		{
			name: "detached missing object",
			corrupt: func(t *testing.T, repo gitx.Repository) {
				// A detached HEAD at a valid-shaped OID with no object behind
				// it. `symbolic-ref --quiet HEAD` exits 1 (detached).
				writeRefFile(t, filepath.Join(repo.GitDir, "HEAD"), "0123456789abcdef0123456789abcdef01234567\n")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, repo := committedRepository(t)
			indexBefore := fileSHA(t, repo.IndexPath)
			journal := journalPath(t, repo)
			id := "head-refusal-" + strings.ReplaceAll(tc.name, " ", "-")

			tc.corrupt(t, repo)

			tx, err := Begin(context.Background(), repo, id)
			if tx != nil {
				_ = tx.Close()
				t.Fatalf("Begin returned a transaction for %s", tc.name)
			}
			if err == nil {
				t.Fatalf("Begin succeeded, want the %s refusal", tc.name)
			}
			if errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("error = %v, want the underlying HEAD resolution failure", err)
			}
			if !strings.Contains(err.Error(), "HEAD") {
				t.Fatalf("error = %q, want it to name HEAD", err)
			}
			var exitErr *execx.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("error = %T %v, want a wrapped *execx.ExitError", err, err)
			}

			if _, statErr := os.Lstat(journal); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("journal exists after a refused Begin: %v", statErr)
			}
			txnDir := filepath.Join(filepath.Dir(journal), "txn", id)
			if _, statErr := os.Lstat(txnDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("transaction directory exists after a refused Begin: %v", statErr)
			}
			if _, statErr := os.Lstat(filepath.Join(txnDir, "index.backup")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("index backup exists after a refused Begin: %v", statErr)
			}
			if got := fileSHA(t, repo.IndexPath); got != indexBefore {
				t.Fatalf("effective index changed: %s -> %s", indexBefore, got)
			}
			if got := readTestFile(t, root, "a.txt"); got != "original\n" {
				t.Fatalf("worktree = %q, want it untouched", got)
			}
		})
	}
}

// TestBeginAcceptsUnbornHead preserves the existing unborn behavior: an empty
// HEAD and a named branch are not failures.
func TestBeginAcceptsUnbornHead(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	stage(t, repo, "a.txt")

	tx, err := Begin(context.Background(), repo, "unborn-head")
	if err != nil {
		t.Fatalf("Begin on an unborn branch = %v, want success", err)
	}
	defer func() { _ = tx.Close() }()
	if tx.Head != "" {
		t.Fatalf("Head = %q, want empty for an unborn branch", tx.Head)
	}
	if tx.Branch == "" {
		t.Fatal("Branch is empty, want the unborn branch name")
	}
}

// TestBeginAcceptsDetachedHead preserves the existing healthy detached behavior:
// HEAD resolves to a commit and the branch is empty.
func TestBeginAcceptsDetachedHead(t *testing.T) {
	t.Parallel()
	_, repo := committedRepository(t)
	head := strings.TrimSpace(string(runGit(t, repo, "rev-parse", "--verify", "HEAD")))
	runGit(t, repo, "checkout", "--quiet", "--detach")

	tx, err := Begin(context.Background(), repo, "detached-head")
	if err != nil {
		t.Fatalf("Begin on a detached HEAD = %v, want success", err)
	}
	defer func() { _ = tx.Close() }()
	if tx.Head != head {
		t.Fatalf("Head = %q, want %q", tx.Head, head)
	}
	if tx.Branch != "" {
		t.Fatalf("Branch = %q, want empty for a detached HEAD", tx.Branch)
	}
}

// TestCurrentBranchPropagatesUnexpectedError proves currentBranch still treats
// only exit 1 (detached) as the empty fallback. A malformed symbolic HEAD makes
// `symbolic-ref` exit 128 and must surface.
func TestCurrentBranchPropagatesUnexpectedError(t *testing.T) {
	t.Parallel()
	_, repo := committedRepository(t)
	writeRefFile(t, filepath.Join(repo.GitDir, "HEAD"), "not a symbolic ref\n")
	tx := &Transaction{Repo: &repo, Root: repo.Root, IndexPath: repo.IndexPath}

	_, err := tx.currentBranch(context.Background())
	if err == nil {
		t.Fatal("currentBranch succeeded for a broken symbolic target")
	}
	var exitErr *execx.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("error = %T %v, want a wrapped *execx.ExitError", err, err)
	}
	if exitErr.Code == 1 {
		t.Fatalf("error = %v, want the broken-symbolic failure, not detached exit 1", err)
	}
}

// TestCheckProtectedClassifiesReadFailuresAsRecovery proves an unexpected HEAD or
// branch resolution failure during an active transaction is a recovery refusal,
// not a plain operational error. The journal and backup must survive so the
// recovery path can reconcile the transaction. True unborn branches are a
// separate case covered by TestBeginAcceptsUnbornHead.
func TestCheckProtectedClassifiesReadFailuresAsRecovery(t *testing.T) {
	cases := []struct {
		name      string
		mode      string
		matcher   fakeGitMatcher
		prepare   func(t *testing.T, repo gitx.Repository)
		want      string
		wantCause string
	}{
		{
			name:      "head",
			mode:      "fail",
			matcher:   fakeGitCommand("rev-parse", "--verify", "HEAD^{commit}"),
			want:      "read HEAD",
			wantCause: "injected git failure",
		},
		{
			// Make HEAD a valid commit for currentHead by replaying the recorded
			// OID, then let the real malformed HEAD fail currentBranch with 128.
			name:    "branch",
			mode:    "bogus-oid",
			matcher: fakeGitCommand("rev-parse", "--verify", "HEAD^{commit}"),
			prepare: func(t *testing.T, repo gitx.Repository) {
				writeRefFile(t, filepath.Join(repo.GitDir, "HEAD"), "not a symbolic ref\n")
			},
			want:      "read branch",
			wantCause: "command exited with status 128",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := beginFixture(t)
			ctx := context.Background()

			tx, err := Begin(ctx, repo, "protected-"+tc.name+"-failure")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Close() }()
			if tx.phase != PhasePrepared {
				t.Fatalf("phase = %q, want %q", tx.phase, PhasePrepared)
			}

			// Resolve the journal path before any HEAD corruption; a malformed
			// HEAD also breaks `rev-parse --git-path`.
			journal := journalPath(t, repo)
			journalBefore, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			backupBefore := fileSHA(t, tx.backupPath)
			indexBefore := indexSnapshot(t, tx)

			if tc.prepare != nil {
				tc.prepare(t, repo)
			}
			var env map[string]string
			if tc.mode == "bogus-oid" {
				env = map[string]string{fakeGitOIDEnv: tx.Head}
			}
			installFakeGit(t, tc.mode, tc.matcher, env)

			err = tx.StartTasks(ctx)
			if !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("error = %v, want ErrRecoveryRequired", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to identify %q", err, tc.want)
			}
			var exitErr *execx.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("error = %T %v, want the underlying *execx.ExitError preserved", err, err)
			}
			if !strings.Contains(err.Error(), tc.wantCause) {
				t.Fatalf("error = %q, want the cause %q", err, tc.wantCause)
			}
			if tx.phase != PhasePrepared {
				t.Fatalf("phase changed to %q, want %q", tx.phase, PhasePrepared)
			}
			journalAfter, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			if string(journalAfter) != string(journalBefore) {
				t.Fatal("journal bytes changed after a recovery-classified read failure")
			}
			if got := fileSHA(t, tx.backupPath); got != backupBefore {
				t.Fatalf("index backup changed: %s -> %s", backupBefore, got)
			}
			if got := indexSnapshot(t, tx); got != indexBefore {
				t.Fatalf("effective index changed: %s -> %s", indexBefore, got)
			}
		})
	}
}
