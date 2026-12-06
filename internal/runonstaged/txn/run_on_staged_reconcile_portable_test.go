package txn

// These tests cover the reconcile.go outcomes that the platform-specific
// fixtures cannot observe on every host: an Lstat failure that is not a missing
// path, a structural symlink refusal, the owner-execute mode rule, the pure
// core.filemode decisions, an unrecorded index mode, and the destination
// preparation failures. Every branch is exercised through a portable path,
// pure helper, or the existing restoreSteps seam; no test skips.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestSnapshotWorktreeReportsNonNotExistStatFailure uses a path the platform
// rejects before it can exist, so Lstat returns an error that is not
// os.ErrNotExist on every host.
func TestSnapshotWorktreeReportsNonNotExistStatFailure(t *testing.T) {
	t.Parallel()
	txn, _ := startReconcileTransaction(t, "snapshot-non-notexist-stat")

	_, err := txn.snapshotWorktree(context.Background(), []string{"bad\x00component"})
	if err == nil {
		t.Fatal("snapshotWorktree accepted a path the platform cannot stat")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshotWorktree error = %v, want a non-not-exist stat failure", err)
	}
}

// TestSnapshotKindRefusesSymlinkAndNonregularMembers covers both structural
// refusals without creating a symlink, which is privilege-dependent on Windows.
func TestSnapshotKindRefusesSymlinkAndNonregularMembers(t *testing.T) {
	t.Parallel()

	if err := snapshotKind("link", os.ModeSymlink|0o777); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("snapshotKind(symlink) = %v, want ErrRecoveryRequired", err)
	}
	if err := snapshotKind("dir", os.ModeDir|0o755); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("snapshotKind(directory) = %v, want ErrRecoveryRequired", err)
	}
	if err := snapshotKind("file", 0o644); err != nil {
		t.Fatalf("snapshotKind(regular file) = %v, want nil", err)
	}
}

// TestWorktreeModeClassifiesOwnerExecuteBit proves only the owner execute bit
// selects an executable blob, matching Git's core.filemode comparison.
func TestWorktreeModeClassifiesOwnerExecuteBit(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		mode os.FileMode
		want string
	}{
		{0o644, "100644"},
		{0o664, "100644"},
		{0o755, "100755"},
		{0o744, "100755"},
		{0o711, "100755"},
		{0o600, "100644"},
	} {
		if got := worktreeMode(tc.mode); got != tc.want {
			t.Fatalf("worktreeMode(%#o) = %q, want %q", tc.mode, got, tc.want)
		}
	}
}

// TestFileModeRespectedForPortableDecisions covers the Unix rule through the
// platform seam so every host exercises it: a Git error is treated as the unset
// default, both explicit booleans are honored, and cancellation surfaces.
func TestFileModeRespectedForPortableDecisions(t *testing.T) {
	ctx := context.Background()

	t.Run("git failure defaults to respected", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "filemode-git-failure")
		installFakeGit(t, "fail", fakeGitCommand("core.filemode"), nil)

		respects, err := txn.fileModeRespectedFor(ctx, "linux")
		if err != nil || !respects {
			t.Fatalf("fileModeRespectedFor(git failure) = %v, %v; want true, nil", respects, err)
		}
	})

	t.Run("explicit true", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "filemode-explicit-true")
		installFakeGit(t, "path", fakeGitCommand("core.filemode"), map[string]string{
			fakeGitPathOutputEnv: "true",
		})

		respects, err := txn.fileModeRespectedFor(ctx, "linux")
		if err != nil || !respects {
			t.Fatalf("fileModeRespectedFor(true) = %v, %v; want true, nil", respects, err)
		}
	})

	t.Run("explicit false", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "filemode-explicit-false")
		installFakeGit(t, "path", fakeGitCommand("core.filemode"), map[string]string{
			fakeGitPathOutputEnv: "false",
		})

		respects, err := txn.fileModeRespectedFor(ctx, "linux")
		if err != nil || respects {
			t.Fatalf("fileModeRespectedFor(false) = %v, %v; want false, nil", respects, err)
		}
	})

	t.Run("canceled context surfaces", func(t *testing.T) {
		txn, _ := startReconcileTransaction(t, "filemode-canceled")
		canceled, cancel := context.WithCancel(ctx)
		cancel()

		if _, err := txn.fileModeRespectedFor(canceled, "linux"); !errors.Is(err, context.Canceled) {
			t.Fatalf("fileModeRespectedFor(canceled) error = %v, want context.Canceled", err)
		}
	})
}

// TestVerifyIndexModesIgnoresUnrecordedPath proves a matched path with no
// expected mode is skipped and the loop completes without a recovery refusal.
func TestVerifyIndexModesIgnoresUnrecordedPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(ctx, repo, "index-modes-unrecorded")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	txn.modesOn = true
	txn.matched = []string{"a.txt"}

	if err := txn.verifyIndexModes(ctx, map[string]string{}); err != nil {
		t.Fatalf("verifyIndexModes(unrecorded path) = %v, want nil", err)
	}
}

// TestWorktreeMatchesReportsNonNotExistStatFailure covers the observation error
// that is not a missing path, using a path the platform rejects before Lstat.
func TestWorktreeMatchesReportsNonNotExistStatFailure(t *testing.T) {
	t.Parallel()
	txn, _ := startReconcileTransaction(t, "worktree-matches-non-notexist-stat")

	_, err := txn.worktreeMatches(context.Background(), "bad\x00component", zeroOID(), 0o644)
	if err == nil {
		t.Fatal("worktreeMatches accepted a path the platform cannot stat")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktreeMatches error = %v, want a non-not-exist stat failure", err)
	}
}

// TestWorktreeMatchesReportsPermissionMismatch proves an exact permission
// mismatch is observed as a non-match without hashing, on every host.
func TestWorktreeMatchesReportsPermissionMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, "worktree-matches-perm-mismatch")
	writeTestFile(t, root, "a.txt", "base\n")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	oid, err := txn.rawOID(ctx, "a.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	if recordPerm(0o600) == recordPerm(0o000) {
		t.Fatalf("fixture permission %#o has no meaningful bits on this host", 0o600)
	}

	matches, err := txn.worktreeMatches(ctx, "a.txt", oid, 0o000)
	if err != nil {
		t.Fatalf("worktreeMatches error = %v, want nil", err)
	}
	if matches {
		t.Fatal("worktreeMatches ignored a recorded permission mismatch")
	}
}

// TestRestoreBlobWithReportsDestinationPreparationFailures injects the two
// destination-preparation errors through the existing restoreSteps seam, so the
// refusals are identical on every host. Both must leave no destination and no
// temporary restore artifact.
func TestRestoreBlobWithReportsDestinationPreparationFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sentinel := errors.New("destination preparation failed")

	t.Run("directory cannot be created", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-steps-mkdir")
		steps := restoreSteps{
			mkdir:      func(string, os.FileMode) error { return sentinel },
			createTemp: os.CreateTemp,
		}

		if err := txn.restoreBlobWith(ctx, oid, "out.txt", 0o644, "", steps); !errors.Is(err, sentinel) {
			t.Fatalf("restoreBlobWith(mkdir) = %v, want %v", err, sentinel)
		}
		if _, err := os.Lstat(filepath.Join(root, "out.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination appeared on a refused preparation: %v", err)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
	})

	t.Run("temporary file cannot be created", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-steps-create-temp")
		steps := restoreSteps{
			mkdir:      os.MkdirAll,
			createTemp: func(string, string) (*os.File, error) { return nil, sentinel },
		}

		if err := txn.restoreBlobWith(ctx, oid, "out.txt", 0o644, "", steps); !errors.Is(err, sentinel) {
			t.Fatalf("restoreBlobWith(createTemp) = %v, want %v", err, sentinel)
		}
		if _, err := os.Lstat(filepath.Join(root, "out.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination appeared on a refused preparation: %v", err)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
	})
}
