package txn

// Focused post-commit reconciliation coverage. These tests construct the
// Transaction directly (or drive a disposable repository through Restage) so
// awaitPostCommit, finishPostCommit, verifyCommitEntries, checkpointEntries,
// matchedIndexEntries, reconciliationChanges, and the temporary-index Restage
// branch can be exercised without invoking PostCommit, openJournalTransaction,
// admitJournal, or any live hook. Every repository is disposable; the portable
// Git fixture is used only to make one command fail or return malformed output.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

func TestCheckpointEntriesKeepsValidAndExplicitDeletion(t *testing.T) {
	t.Parallel()
	oid := strings.Repeat("a", 40)
	cp := Checkpoint{
		OIDs: map[string]string{
			"regular":  oid,
			"exec":     strings.Repeat("b", 40),
			"deletion": "",
		},
		IndexModes: map[string]string{
			"regular":  "100644",
			"exec":     "100755",
			"deletion": "",
		},
	}

	entries, err := checkpointEntries(cp, []string{"regular", "exec", "deletion"})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %v, want the two non-deletion paths only", entries)
	}
	if got := entries["regular"]; got != (IndexEntry{Path: "regular", OID: oid, Mode: "100644", Stage: "0"}) {
		t.Fatalf("regular entry = %+v", got)
	}
	if got := entries["exec"]; got.Mode != "100755" {
		t.Fatalf("exec entry mode = %q, want 100755", got.Mode)
	}
	if _, ok := entries["deletion"]; ok {
		t.Fatal("explicit deletion produced an index entry")
	}
}

func TestCheckpointEntriesRejectsInvalidJournalEntries(t *testing.T) {
	t.Parallel()
	valid := strings.Repeat("c", 40)
	cases := []struct {
		name string
		cp   Checkpoint
	}{
		{
			name: "missing object ID",
			cp:   Checkpoint{OIDs: map[string]string{}, IndexModes: map[string]string{"a": "100644"}},
		},
		{
			name: "invalid object ID",
			cp:   Checkpoint{OIDs: map[string]string{"a": "short"}, IndexModes: map[string]string{"a": "100644"}},
		},
		{
			name: "empty object ID with a mode",
			cp:   Checkpoint{OIDs: map[string]string{"a": ""}, IndexModes: map[string]string{"a": "100644"}},
		},
		{
			name: "unsupported mode",
			cp:   Checkpoint{OIDs: map[string]string{"a": valid}, IndexModes: map[string]string{"a": "120000"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := checkpointEntries(tc.cp, []string{"a"}); !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("checkpointEntries(%s) = %v, want ErrRecoveryRequired", tc.name, err)
			}
		})
	}
}

func TestVerifyCommitEntriesReadsTheExactTree(t *testing.T) {
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	writeTestFile(t, root, "b.txt", "b\n")
	stage(t, repo, "a.txt", "b.txt")
	runGit(t, repo, "commit", "-m", "base")
	tree := strings.TrimSpace(string(runGit(t, repo, "rev-parse", "HEAD^{tree}")))
	tx := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}
	expected := map[string]IndexEntry{
		"a.txt": {Path: "a.txt", OID: indexOID(t, repo, "a.txt"), Mode: indexMode(t, repo, "a.txt"), Stage: "0"},
		"b.txt": {Path: "b.txt", OID: indexOID(t, repo, "b.txt"), Mode: indexMode(t, repo, "b.txt"), Stage: "0"},
	}

	t.Run("success", func(t *testing.T) {
		if err := tx.verifyCommitEntries(ctx, tree, []string{"a.txt", "b.txt"}, expected); err != nil {
			t.Fatalf("verifyCommitEntries = %v, want nil", err)
		}
	})

	t.Run("entry_count_mismatch", func(t *testing.T) {
		partial := map[string]IndexEntry{"a.txt": expected["a.txt"]}
		err := tx.verifyCommitEntries(ctx, tree, []string{"a.txt", "b.txt"}, partial)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("verifyCommitEntries(count) = %v, want a recovery mismatch", err)
		}
	})

	t.Run("entry_value_mismatch", func(t *testing.T) {
		writeTestFile(t, root, "other.txt", "other\n")
		other := strings.TrimSpace(string(runGit(t, repo, "hash-object", "-w", "--", "other.txt")))
		wrong := map[string]IndexEntry{
			"a.txt": {Path: "a.txt", OID: other, Mode: "100644", Stage: "0"},
		}
		err := tx.verifyCommitEntries(ctx, tree, []string{"a.txt"}, wrong)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "differs from the journal") {
			t.Fatalf("verifyCommitEntries(value) = %v, want a recovery mismatch", err)
		}
	})

	t.Run("git_failure", func(t *testing.T) {
		fakeGitAt(t, "fail", fakeGitCommand("ls-tree"), 1, nil)
		err := tx.verifyCommitEntries(ctx, tree, []string{"a.txt", "b.txt"}, expected)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "read verified commit entries") {
			t.Fatalf("verifyCommitEntries(git failure) = %v", err)
		}
	})

	t.Run("malformed_output", func(t *testing.T) {
		fakeGitAt(t, "wrong-bytes", fakeGitCommand("ls-tree"), 1, nil)
		err := tx.verifyCommitEntries(ctx, tree, []string{"a.txt"}, expected)
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("verifyCommitEntries(malformed) = %v, want ErrRecoveryRequired", err)
		}
	})
}

func TestMatchedIndexEntriesReadsOnlyStageZeroMatchedPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("success", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}

		entries, err := tx.matchedIndexEntries(ctx, []string{"a.txt"})
		if err != nil {
			t.Fatal(err)
		}
		if got := entries["a.txt"]; got.Stage != "0" || got.OID != indexOID(t, repo, "a.txt") {
			t.Fatalf("entry = %+v", got)
		}
	})

	t.Run("unmerged_entry", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		runGit(t, repo, "commit", "-m", "base")
		oid := indexOID(t, repo, "a.txt")
		writeIndexInfo(t, repo, fmt.Sprintf("100644 %s 1\ta.txt\n100644 %s 2\ta.txt\n100644 %s 3\ta.txt\n", oid, oid, oid))
		tx := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}

		_, err := tx.matchedIndexEntries(ctx, []string{"a.txt"})
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "unmerged") {
			t.Fatalf("matchedIndexEntries(unmerged) = %v", err)
		}
	})

	t.Run("unmatched_path", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}
		fakeGitAt(t, "path", fakeGitCommand("--literal-pathspecs", "ls-files", "-z", "-s"), 1,
			map[string]string{fakeGitPathOutputEnv: "100644 " + strings.Repeat("d", 40) + " 0\tb.txt"})

		_, err := tx.matchedIndexEntries(ctx, []string{"a.txt"})
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "unexpected or unmerged") {
			t.Fatalf("matchedIndexEntries(unmatched) = %v", err)
		}
	})

	t.Run("entries_error", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}
		fakeGitAt(t, "fail", fakeGitCommand("--literal-pathspecs", "ls-files", "-z", "-s"), 1, nil)

		if _, err := tx.matchedIndexEntries(ctx, []string{"a.txt"}); err == nil {
			t.Fatal("matchedIndexEntries returned nil after a git failure")
		}
	})
}

func TestReconciliationChangesComputesOnlyTheExpectedDelta(t *testing.T) {
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "staged\n")
	stage(t, repo, "a.txt")
	tx := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}
	before := IndexEntry{Path: "a.txt", OID: indexOID(t, repo, "a.txt"), Mode: indexMode(t, repo, "a.txt"), Stage: "0"}
	writeTestFile(t, root, "formatted.txt", "formatted\n")
	formatted := strings.TrimSpace(string(runGit(t, repo, "hash-object", "-w", "--", "formatted.txt")))
	after := IndexEntry{Path: "a.txt", OID: formatted, Mode: "100644", Stage: "0"}

	t.Run("restage", func(t *testing.T) {
		changes, err := tx.reconciliationChanges(ctx, []string{"a.txt"}, map[string]IndexEntry{"a.txt": before}, map[string]IndexEntry{"a.txt": after})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 1 || changes[0] != after {
			t.Fatalf("changes = %+v, want [%+v]", changes, after)
		}
	})

	t.Run("already_reconciled", func(t *testing.T) {
		changes, err := tx.reconciliationChanges(ctx, []string{"a.txt"}, map[string]IndexEntry{"a.txt": before}, map[string]IndexEntry{"a.txt": before})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 0 {
			t.Fatalf("changes = %+v, want none", changes)
		}
	})

	t.Run("deletion", func(t *testing.T) {
		changes, err := tx.reconciliationChanges(ctx, []string{"a.txt"}, map[string]IndexEntry{"a.txt": before}, map[string]IndexEntry{})
		if err != nil {
			t.Fatal(err)
		}
		want := IndexEntry{Path: "a.txt", OID: strings.Repeat("0", len(before.OID)), Mode: "0"}
		if len(changes) != 1 || changes[0] != want {
			t.Fatalf("changes = %+v, want [%+v]", changes, want)
		}
	})

	t.Run("gain_missing_entry", func(t *testing.T) {
		emptyRoot, emptyRepo := testRepo(t)
		writeTestFile(t, emptyRoot, "b.txt", "b\n")
		stage(t, emptyRepo, "b.txt")
		emptyTx := &Transaction{Repo: &emptyRepo, Root: emptyRoot, IndexPath: emptyRepo.IndexPath}

		changes, err := emptyTx.reconciliationChanges(ctx, []string{"a.txt"}, map[string]IndexEntry{}, map[string]IndexEntry{"a.txt": after})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 1 || changes[0] != after {
			t.Fatalf("changes = %+v, want [%+v]", changes, after)
		}
	})

	t.Run("unexpected_entry", func(t *testing.T) {
		other := IndexEntry{Path: "a.txt", OID: strings.Repeat("e", len(before.OID)), Mode: "100644", Stage: "0"}
		_, err := tx.reconciliationChanges(ctx, []string{"a.txt"}, map[string]IndexEntry{"a.txt": other}, map[string]IndexEntry{"a.txt": after})
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "unexpected destination index entry") {
			t.Fatalf("reconciliationChanges(unexpected) = %v", err)
		}
	})

	t.Run("hidden_flag", func(t *testing.T) {
		runGit(t, repo, "update-index", "--assume-unchanged", "--", "a.txt")
		_, err := tx.reconciliationChanges(ctx, []string{"a.txt"}, map[string]IndexEntry{"a.txt": before}, map[string]IndexEntry{"a.txt": after})
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "assume-unchanged") {
			t.Fatalf("reconciliationChanges(hidden flag) = %v", err)
		}
	})

	t.Run("entries_error", func(t *testing.T) {
		fakeGitAt(t, "fail", fakeGitCommand("--literal-pathspecs", "ls-files", "-z", "-s"), 1, nil)
		if _, err := tx.reconciliationChanges(ctx, []string{"a.txt"}, map[string]IndexEntry{"a.txt": before}, map[string]IndexEntry{"a.txt": after}); err == nil {
			t.Fatal("reconciliationChanges returned nil after a git failure")
		}
	})
}

// awaitTransaction builds a verified temporary-commit transaction against a
// disposable repository whose destination index is readable and matches the
// recorded digest.
func awaitTransaction(t *testing.T) (*Transaction, string, gitx.Repository) {
	t.Helper()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "staged\n")
	stage(t, repo, "a.txt")
	data, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(string(runGit(t, repo, "rev-parse", "--verify", "HEAD")))
	branch := strings.TrimSpace(string(runGit(t, repo, "symbolic-ref", "--quiet", "--short", "HEAD")))
	dir := t.TempDir()
	verified := Checkpoint{
		Head:        head,
		Branch:      branch,
		IndexPath:   repo.IndexPath,
		IndexSHA256: sha256Hex(data),
		Worktree:    map[string]string{},
		Merge:       map[string]string{},
		OIDs:        map[string]string{"a.txt": indexOID(t, repo, "a.txt")},
	}
	tx := &Transaction{
		ID:          "await-fixture",
		Repo:        &repo,
		Root:        root,
		Dir:         dir,
		IndexPath:   repo.IndexPath,
		IndexRole:   IndexTemporaryCommit,
		journalPath: filepath.Join(dir, "journal.json"),
		Original:    cloneCheckpoint(verified),
		Intended:    cloneCheckpoint(verified),
		Verified:    verified,
	}
	return tx, tx.journalPath, repo
}

func TestAwaitPostCommitCapturesVerifiedTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tx, journalPath, repo := awaitTransaction(t)

	if err := tx.awaitPostCommit(ctx); err != nil {
		t.Fatal(err)
	}
	if tx.commitTree == "" {
		t.Fatal("awaitPostCommit recorded no commit tree")
	}
	if _, err := os.Lstat(filepath.Join(tx.Dir, "commit-index")); err != nil {
		t.Fatalf("verified commit index copy missing: %v", err)
	}
	journal := mustReadJournal(t, journalPath)
	if journal.Phase != PhaseAwaitingPostCommit {
		t.Fatalf("phase = %q, want %q", journal.Phase, PhaseAwaitingPostCommit)
	}
	if journal.CommitTree != tx.commitTree {
		t.Fatalf("journal CommitTree = %q, want %q", journal.CommitTree, tx.commitTree)
	}
	if journal.CommitTree != strings.TrimSpace(string(runGit(t, repo, "write-tree"))) {
		t.Fatal("recorded tree does not equal the destination index tree")
	}
}

func TestAwaitPostCommitRefusesUnprovenOrUnusableState(t *testing.T) {
	ctx := context.Background()

	t.Run("unreadable_index", func(t *testing.T) {
		tx, _, _ := awaitTransaction(t)
		tx.IndexPath = filepath.Join(tx.Dir, "missing-index")
		err := tx.awaitPostCommit(ctx)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "cannot prove temporary index") {
			t.Fatalf("awaitPostCommit(unreadable) = %v", err)
		}
	})

	t.Run("digest_mismatch", func(t *testing.T) {
		tx, _, _ := awaitTransaction(t)
		tx.Verified.IndexSHA256 = strings.Repeat("0", 64)
		err := tx.awaitPostCommit(ctx)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "cannot prove temporary index") {
			t.Fatalf("awaitPostCommit(digest) = %v", err)
		}
	})

	t.Run("copy_unwritable", func(t *testing.T) {
		tx, _, _ := awaitTransaction(t)
		blocker := filepath.Join(tx.Dir, "commit-index-blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		tx.Dir = blocker
		err := tx.awaitPostCommit(ctx)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "capture verified commit index") {
			t.Fatalf("awaitPostCommit(copy) = %v", err)
		}
	})

	t.Run("write_tree_failure", func(t *testing.T) {
		tx, _, _ := awaitTransaction(t)
		fakeGitAt(t, "fail", fakeGitCommand("write-tree"), 1, nil)
		err := tx.awaitPostCommit(ctx)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "resolve verified commit tree") {
			t.Fatalf("awaitPostCommit(write-tree) = %v", err)
		}
	})

	t.Run("invalid_tree", func(t *testing.T) {
		tx, _, _ := awaitTransaction(t)
		fakeGitAt(t, "bogus-oid", fakeGitCommand("write-tree"), 1, map[string]string{fakeGitOIDEnv: "not-a-valid-tree"})
		err := tx.awaitPostCommit(ctx)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "invalid verified commit tree") {
			t.Fatalf("awaitPostCommit(invalid tree) = %v", err)
		}
	})

	t.Run("protected_state_drift", func(t *testing.T) {
		tx, _, _ := awaitTransaction(t)
		tx.Verified.Head = strings.Repeat("1", 40)
		err := tx.awaitPostCommit(ctx)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "HEAD changed") {
			t.Fatalf("awaitPostCommit(protected) = %v", err)
		}
	})

	t.Run("journal_unwritable", func(t *testing.T) {
		tx, _, _ := awaitTransaction(t)
		blocker := filepath.Join(tx.Dir, "journal-blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		tx.journalPath = filepath.Join(blocker, "journal.json")
		if err := tx.awaitPostCommit(ctx); err == nil {
			t.Fatal("awaitPostCommit succeeded with an unreadable journal target")
		}
	})
}

// finishJournal adapts a post-commit fixture journal to the destination recorded
// by PostCommit: the exported index and the new HEAD.
func finishJournal(f postCommitFixture) Journal {
	journal := f.Journal
	journal.PostCommitIndex = f.Destination
	journal.PostCommitHead = f.Commit
	return journal
}

func TestFinishPostCommitRejectsInvalidJournals(t *testing.T) {
	ctx := context.Background()

	t.Run("nil_verified", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		journal.Verified = nil
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "lacks a verified commit tree") {
			t.Fatalf("finishPostCommit(nil verified) = %v", err)
		}
	})

	t.Run("invalid_commit_tree", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		journal.CommitTree = "not-a-tree"
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "lacks a verified commit tree") {
			t.Fatalf("finishPostCommit(invalid tree) = %v", err)
		}
	})

	t.Run("invalid_files", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		journal.Files = []string{"../escape"}
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "invalid matched paths") {
			t.Fatalf("finishPostCommit(invalid files) = %v", err)
		}
	})

	t.Run("empty_files", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		journal.Files = nil
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "invalid matched paths") {
			t.Fatalf("finishPostCommit(empty files) = %v", err)
		}
	})

	t.Run("unsorted_files", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		journal.Files = []string{postCommitUnrelated, postCommitPath}
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "invalid matched paths") {
			t.Fatalf("finishPostCommit(unsorted files) = %v", err)
		}
	})

	t.Run("invalid_original_entry", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		journal.Original.OIDs[postCommitPath] = "short"
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "invalid journal index entry") {
			t.Fatalf("finishPostCommit(original entry) = %v", err)
		}
	})

	t.Run("invalid_verified_entry", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		journal.Verified.OIDs[postCommitPath] = "short"
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "invalid journal index entry") {
			t.Fatalf("finishPostCommit(verified entry) = %v", err)
		}
	})

	t.Run("commit_entry_mismatch", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		fakeGitAt(t, "fail", fakeGitCommand("ls-tree"), 1, nil)
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "read verified commit entries") {
			t.Fatalf("finishPostCommit(commit entries) = %v", err)
		}
	})
}

func TestFinishPostCommitReconcilesAndCompletes(t *testing.T) {
	ctx := context.Background()

	t.Run("initial_comparison_failure", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		fakeGitAt(t, "fail", fakeGitCommand("--literal-pathspecs", "ls-files", "-z", "-s"), 1, nil)
		if err := tx.finishPostCommit(ctx, journal); err == nil {
			t.Fatal("finishPostCommit returned nil after the initial comparison failed")
		}
	})

	t.Run("update_comparison_failure", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		fakeGitAt(t, "fail-at", fakeGitCommand("--literal-pathspecs", "ls-files", "-z", "-s"), 2, nil)
		if err := tx.finishPostCommit(ctx, journal); err == nil {
			t.Fatal("finishPostCommit returned nil after the protected comparison failed")
		}
	})

	t.Run("reconciles_destination", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}

		if err := tx.finishPostCommit(ctx, journal); err != nil {
			t.Fatal(err)
		}
		if oid := indexOID(t, f.Repo, postCommitPath); oid != f.Formatted {
			t.Fatalf("destination a.txt OID = %q, want %q", oid, f.Formatted)
		}
		requirePostCommitJournalRemoved(t, f)
	})

	t.Run("already_reconciled", func(t *testing.T) {
		f := newPostCommitFixture(t)
		runGit(t, f.Repo, "update-index", "--add", "--cacheinfo", "100644,"+f.Formatted+","+postCommitPath)
		journal := finishJournal(f)
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}

		if err := tx.finishPostCommit(ctx, journal); err != nil {
			t.Fatal(err)
		}
		requirePostCommitJournalRemoved(t, f)
	})

	t.Run("second_verification_failure", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
		// The first comparison, the comparison inside the protected update, and
		// then the post-update verification all list the index; fail the third.
		fakeGitAt(t, "fail-at", fakeGitCommand("--literal-pathspecs", "ls-files", "-z", "-s"), 3, nil)
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "could not be verified after reconciliation") {
			t.Fatalf("finishPostCommit(second verification) = %v", err)
		}
	})

	t.Run("persist_failure", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		blocker := filepath.Join(t.TempDir(), "journal-blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: filepath.Join(blocker, "journal.json")}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "record completed post-commit reconciliation") {
			t.Fatalf("finishPostCommit(persist) = %v", err)
		}
	})

	t.Run("cleanup_failure", func(t *testing.T) {
		f := newPostCommitFixture(t)
		journal := finishJournal(f)
		dir := t.TempDir()
		// A journal inside the transaction directory is removed with the
		// directory, so the final directory sync of its parent fails.
		tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: dir, journalPath: filepath.Join(dir, "journal.json")}
		err := tx.finishPostCommit(ctx, journal)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "clean up completed post-commit reconciliation") {
			t.Fatalf("finishPostCommit(cleanup) = %v", err)
		}
	})
}

func TestRestageTemporaryCommitRecordsIndexModes(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprintf("observation_failure_%t", failure), func(t *testing.T) {
			testRestageTemporaryCommitIndexModes(t, failure)
		})
	}
}

func testRestageTemporaryCommitIndexModes(t *testing.T, failure bool) {
	t.Helper()
	ctx := t.Context()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	runGit(t, repo, "config", "core.filemode", "false")

	temp := filepath.Join(repo.GitDir, fmt.Sprintf("next-index-%d.lock", os.Getpid()))
	runGitIndex(t, repo, temp, "read-tree", "HEAD")
	// Record stat information up front so a later comparison does not rewrite the
	// temporary index just to refresh its cache while we are inside the
	// transaction.
	runGitIndex(t, repo, temp, "update-index", "--refresh")
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "1")
	t.Setenv("GIT_INDEX_FILE", temp)

	tx, err := Begin(ctx, repo, "temporary-restage")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if tx.IndexRole != IndexTemporaryCommit {
		t.Fatalf("role = %q, want %q", tx.IndexRole, IndexTemporaryCommit)
	}
	if err := tx.Prepare(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if failure {
		fakeGitAt(t, "fail-at", fakeGitCommand("ls-files", "-z", "-s", "--", "a.txt"), 2, nil)
	}
	err = tx.Restage(ctx, []string{"a.txt"})
	if failure {
		if err == nil || !strings.Contains(err.Error(), "injected git failure") {
			t.Fatalf("index mode observation returned %v", err)
		}
		if mustReadJournal(t, tx.journalPath).Verified.IndexSHA256 != tx.Original.IndexSHA256 {
			t.Fatal("failed observation advanced the verified checkpoint")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}

	formatted := strings.TrimSpace(string(runGit(t, repo, "hash-object", "-w", "--", "a.txt")))
	if got := tx.Verified.OIDs["a.txt"]; got != formatted {
		t.Fatalf("verified OID = %q, want %q", got, formatted)
	}
	if got := tx.Verified.IndexModes["a.txt"]; got != "100644" {
		t.Fatalf("verified index mode = %q, want 100644", got)
	}
	if tx.phase != PhaseRestaging {
		t.Fatalf("phase = %q, want %q", tx.phase, PhaseRestaging)
	}
}

func TestTemporaryCommitPathRequiresGitDir(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	if !temporaryCommitPath(repo, filepath.Join(repo.GitDir, "next-index-42.lock")) {
		t.Fatal("temporaryCommitPath rejected Git's temporary commit index")
	}
	if temporaryCommitPath(repo, filepath.Join(repo.Root, "next-index-42.lock")) {
		t.Fatal("temporaryCommitPath accepted a temporary name outside the Git directory")
	}
	if temporaryCommitPath(repo, filepath.Join(repo.GitDir, "alt-index")) {
		t.Fatal("temporaryCommitPath accepted a non-temporary name")
	}
}

func TestSameIndexLocationComparesDirectoryAndName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if !sameIndexLocation(filepath.Join(dir, "index"), filepath.Join(dir, "index")) {
		t.Fatal("sameIndexLocation rejected identical locations")
	}
	if sameIndexLocation(filepath.Join(dir, "index"), filepath.Join(dir, "other-index")) {
		t.Fatal("sameIndexLocation accepted different names")
	}
	other := t.TempDir()
	if sameIndexLocation(filepath.Join(dir, "index"), filepath.Join(other, "index")) {
		t.Fatal("sameIndexLocation accepted different directories")
	}
}

func TestCheckTemporaryCommitIndexRefusesUnusableTargets(t *testing.T) {
	_, repo := testRepo(t)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(repo.GitDir, "next-index-1.lock"))
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "")
	if err := CheckTemporaryCommitIndex(repo); !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "only the owned pre-commit hook") {
		t.Fatalf("CheckTemporaryCommitIndex(marker missing) = %v", err)
	}

	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "1")

	missing := filepath.Join(repo.GitDir, "next-index-9.lock")
	t.Setenv("GIT_INDEX_FILE", missing)
	if err := CheckTemporaryCommitIndex(repo); !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("CheckTemporaryCommitIndex(missing) = %v", err)
	}

	regular := filepath.Join(repo.GitDir, "next-index-8.lock")
	if err := os.WriteFile(regular, []byte("index"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", regular)
	if err := CheckTemporaryCommitIndex(repo); err != nil {
		t.Fatalf("CheckTemporaryCommitIndex(regular) = %v, want nil", err)
	}

	requireSymlinks(t)
	link := filepath.Join(repo.GitDir, "next-index-7.lock")
	if err := os.Symlink(regular, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", link)
	if err := CheckTemporaryCommitIndex(repo); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("CheckTemporaryCommitIndex(symlink) = %v", err)
	}
}

// writeIndexInfo feeds raw unmerged entries to the effective index. It is used
// only to produce the stage 1-3 records Git reports for a conflicted path.
func writeIndexInfo(t *testing.T, repo gitx.Repository, data string) {
	t.Helper()
	cmd := exec.Command("git", "-C", repo.Root, "update-index", "--index-info")
	cmd.Env = append(os.Environ(),
		"GIT_DIR="+repo.GitDir,
		"GIT_WORK_TREE="+repo.Root,
		"GIT_INDEX_FILE="+repo.IndexPath,
	)
	cmd.Stdin = strings.NewReader(data)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-index --index-info: %v\n%s", err, output)
	}
}
