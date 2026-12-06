package txn

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

func TestRecoverNoopWithoutJournal(t *testing.T) {
	_, repo := testRepo(t)
	for _, dry := range []bool{false, true} {
		result, err := Recover(t.Context(), repo, dry)
		if err != nil || result.State != "none" || result.Journal != "" {
			t.Fatalf("Recover(no journal) = %+v, %v", result, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(repo.GitDir, "outgit")); !os.IsNotExist(err) {
		t.Fatalf("no-op created transaction state: %v", err)
	}
}

// Tests that close a transaction and then reopen its journal lease stay
// sequential: under parallel test load the immediate reopen can transiently
// observe the just-closed lease as held while other tests fork Git subprocesses.
func interruptedRestage(t *testing.T) (string, gitx.Repository, *Transaction) {
	t.Helper()
	return interruptedRestageWithFlags(t, false)
}

func interruptedRestageWithFlags(t *testing.T, preserveFlag bool) (string, gitx.Repository, *Transaction) {
	t.Helper()
	root, repo := seedRepository(t, seedStagedRestage)
	if preserveFlag {
		runGit(t, repo, "update-index", "--assume-unchanged", "b.txt")
	}
	writeTestFile(t, root, "untracked.txt", "keep untracked\n")
	tx, err := Begin(t.Context(), repo, "interrupted-restage")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(t.Context(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.IsolateUnstaged(t.Context(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := tx.ObserveTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(t.Context(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	return root, repo, tx
}

func TestRecoverRestoresIndexAfterInterruptedRestage(t *testing.T) {
	parallelLeaseTest(t)
	root, repo, tx := interruptedRestageWithFlags(t, true)
	unrelated := runGit(t, repo, "ls-files", "-v", "-s", "--", "b.txt")
	got, err := Recover(t.Context(), repo, false)
	if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
		t.Fatalf("Recover(restaging) = %+v, %v", got, err)
	}
	if value := indexContent(t, repo, "a.txt"); value != "staged\n" {
		t.Fatalf("restored a.txt index = %q", value)
	}
	if value := string(fileBytes(t, filepath.Join(root, "a.txt"))); value != "staged\n" {
		t.Fatalf("restored a.txt worktree = %q", value)
	}
	if after := runGit(t, repo, "ls-files", "-v", "-s", "--", "b.txt"); !bytes.Equal(after, unrelated) {
		t.Fatalf("unrelated index entry changed: %q -> %q", unrelated, after)
	}
	if value := string(fileBytes(t, filepath.Join(root, "untracked.txt"))); value != "keep untracked\n" {
		t.Fatalf("untracked content = %q", value)
	}
	if again, err := Recover(t.Context(), repo, false); err != nil || again.State != "none" {
		t.Fatalf("second recovery = %+v, %v", again, err)
	}
}

func TestRecoverRefusesForeignIndexChange(t *testing.T) {
	parallelLeaseTest(t)
	root, repo, tx := interruptedRestage(t)
	writeTestFile(t, root, "b.txt", "foreign\n")
	stage(t, repo, "b.txt")
	index, journal := fileBytes(t, repo.IndexPath), fileBytes(t, tx.journalPath)
	got, err := Recover(t.Context(), repo, false)
	if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
		t.Fatalf("foreign-index recovery = %+v, %v", got, err)
	}
	if !bytes.Equal(index, fileBytes(t, repo.IndexPath)) || !bytes.Equal(journal, fileBytes(t, tx.journalPath)) ||
		string(fileBytes(t, filepath.Join(root, "a.txt"))) != "formatted\n" {
		t.Fatal("foreign-index refusal changed the index, journal, or worktree")
	}
}

func TestRecoverDryRunNeverCreatesLease(t *testing.T) {
	parallelLeaseTest(t)
	root, repo, tx := interruptedRestage(t)
	lock := filepath.Join(filepath.Dir(tx.journalPath), "lock")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	journal, index := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
	got, err := Recover(t.Context(), repo, true)
	if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
		t.Fatalf("dry-run = %+v, %v", got, err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("dry run created the lease: %v", err)
	}
	if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) || !bytes.Equal(index, fileBytes(t, repo.IndexPath)) ||
		string(fileBytes(t, filepath.Join(root, "a.txt"))) != "formatted\n" {
		t.Fatal("dry run changed transaction data")
	}
}

func TestRecoverRefusesLiveLease(t *testing.T) {
	parallelLeaseTest(t)
	_, repo, tx := interruptedRestage(t)
	lock := filepath.Join(filepath.Dir(tx.journalPath), "lock")
	lease, err := lockx.Acquire(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	if got, err := Recover(t.Context(), repo, true); err != nil || got.State != "restored" {
		t.Fatalf("dry run tried to acquire or probe the live lease: %+v, %v", got, err)
	}
	got, err := Recover(t.Context(), repo, false)
	if !errors.Is(err, lockx.ErrHeld) || got.State != "required" {
		t.Fatalf("live lease = %+v, %v", got, err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("lock removed or changed: %v", err)
	}
}

func TestRecoverCleansUpAfterProvenNoMutation(t *testing.T) {
	parallelLeaseTest(t)
	_, repo := testRepo(t)
	tx, err := Begin(t.Context(), repo, "before-backup")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tx.backupPath); err != nil {
		t.Fatal(err)
	}
	if got, err := Recover(t.Context(), repo, false); err != nil || got.State != "restored" {
		t.Fatalf("unmutated prepared transaction = %+v, %v", got, err)
	}
	if _, err := os.Stat(tx.journalPath); !os.IsNotExist(err) {
		t.Fatalf("journal was not removed: %v", err)
	}
}

func TestRecoverUsesRecordedPostCommitExport(t *testing.T) {
	for _, alternate := range []bool{false, true} {
		name := "real"
		if alternate {
			name = "alternate"
		}
		t.Run(name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			j := f.Journal
			j.Original.IndexSHA256 = sha256Hex(fileBytes(t, filepath.Join(f.Dir, "index.backup")))
			target := f.Destination
			original := fileBytes(t, target)
			if alternate {
				target = filepath.Join(t.TempDir(), "alternate-index")
				if err := os.WriteFile(target, original, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			j.PostCommitIndex, j.PostCommitHead = target, f.Commit
			if err := persistJournal(f.JournalPath, j); err != nil {
				t.Fatal(err)
			}
			unrelated := runGitIndex(t, f.Repo, target, "ls-files", "-v", "-s", "--", postCommitUnrelated)
			got, err := Recover(t.Context(), f.Repo, false)
			if err != nil || got.State != "committed" {
				t.Fatalf("post-commit recovery = %+v, %v", got, err)
			}
			if value := runGitIndex(t, f.Repo, target, "show", ":"+postCommitPath); string(value) != postCommitFormatted {
				t.Fatalf("exported index entry = %q", value)
			}
			if value := runGitIndex(t, f.Repo, target, "ls-files", "-v", "-s", "--", postCommitUnrelated); !bytes.Equal(value, unrelated) {
				t.Fatalf("unrelated staging changed: %q -> %q", unrelated, value)
			}
			if alternate && !bytes.Equal(fileBytes(t, f.Destination), original) {
				t.Fatal("recovery changed the default index instead of the recorded alternate")
			}
		})
	}
}

func TestRecoverRefusesMissingPostCommitExportWithGuidance(t *testing.T) {
	f := newPostCommitFixture(t)
	before := fileBytes(t, f.Destination)
	journal := fileBytes(t, f.JournalPath)
	got, err := Recover(t.Context(), f.Repo, false)
	if got.State != "required" || !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "recorded post-commit index") {
		t.Fatalf("missing export = %+v, %v", got, err)
	}
	if !bytes.Equal(before, fileBytes(t, f.Destination)) || !bytes.Equal(journal, fileBytes(t, f.JournalPath)) {
		t.Fatal("missing export refusal changed destination or journal")
	}
}
