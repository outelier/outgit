package txn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

func testRepo(t *testing.T) (string, gitx.Repository) {
	t.Helper()
	dir := txnTempDir(t)
	if out, err := exec.CommandContext(t.Context(), "git", "init", "--quiet", "--template=", dir).CombinedOutput(); err != nil {
		t.Fatalf("init transaction fixture: %v\n%s", err, out)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(root, ".git")
	// The fixture owns a fresh, ordinary repository. Set its known config in
	// one write to avoid repeated Git process startup on Windows runners.
	config, err := os.OpenFile(filepath.Join(gitDir, "config"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := config.WriteString("\n[user]\n\tname = Outgit Test Fixture\n\temail = fixture@outgit.invalid\n[core]\n\tautocrlf = false\n\tlongpaths = true\n")
	if err := errors.Join(writeErr, config.Close()); err != nil {
		t.Fatal(err)
	}
	return dir, gitx.Repository{Root: root, GitDir: gitDir, IndexPath: filepath.Join(gitDir, "index")}
}

func txnTempDir(t *testing.T) string {
	t.Helper()
	// Coverage builds nest named test directories deeply enough to exhaust
	// Git for Windows' path budget before a fixture reaches its assertion.
	dir, err := os.MkdirTemp("", "ogt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove transaction fixture: %v", err)
		}
	})
	return dir
}

func runGit(t *testing.T, repo gitx.Repository, argv ...string) []byte {
	t.Helper()
	output, err := repo.Run(context.Background(), argv...)
	if err != nil {
		t.Fatalf("git %v: %v", argv, err)
	}
	return output
}

func runGitIndex(t *testing.T, repo gitx.Repository, indexPath string, argv ...string) []byte {
	t.Helper()
	copy := repo
	copy.IndexPath = indexPath
	return runGit(t, copy, argv...)
}

func writeTestFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func stage(t *testing.T, repo gitx.Repository, names ...string) {
	t.Helper()
	argv := append([]string{"--literal-pathspecs", "add", "--"}, names...)
	runGit(t, repo, argv...)
}

func indexOID(t *testing.T, repo gitx.Repository, path string) string {
	t.Helper()
	output := runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", path)
	entries, err := parseIndexEntries(output)
	if err != nil {
		t.Fatalf("parse index entries: %v", err)
	}
	for _, entry := range entries {
		if entry.Path == path {
			return entry.OID
		}
	}
	return ""
}

func indexContent(t *testing.T, repo gitx.Repository, path string) string {
	t.Helper()
	oid := indexOID(t, repo, path)
	if oid == "" {
		return ""
	}
	return string(runGit(t, repo, "cat-file", "-p", oid))
}

func indexMode(t *testing.T, repo gitx.Repository, path string) string {
	t.Helper()
	output := runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", path)
	entries, err := parseIndexEntries(output)
	if err != nil {
		t.Fatalf("parse index entries: %v", err)
	}
	for _, entry := range entries {
		if entry.Path == path {
			return entry.Mode
		}
	}
	return ""
}

func requireFileMode(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not carry a meaningful executable bit")
	}
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func patchID(t *testing.T, root string, diff []byte) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", "-C", root, "patch-id", "--stable")
	cmd.Stdin = bytes.NewReader(diff)
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("git patch-id: %v", err)
	}
	fields := strings.Fields(string(output))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func unstagedDiff(t *testing.T, repo gitx.Repository, path string) []byte {
	t.Helper()
	return runGit(t, repo, "--literal-pathspecs", "diff", "--binary", "--no-ext-diff", "--no-textconv", "-U0", "--", path)
}

func journalPath(t *testing.T, repo gitx.Repository) string {
	t.Helper()
	path, err := gitPath(context.Background(), repo, "outgit/run-on-staged/journal.json")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func mustReadJournal(t *testing.T, path string) Journal {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var journal Journal
	if err := json.Unmarshal(data, &journal); err != nil {
		t.Fatal(err)
	}
	return journal
}

// completeTransaction finishes a clean, non-partial transaction so tests can
// exercise the journal/lease lifecycle without bypassing phase validation.
func completeTransaction(t *testing.T, txn *Transaction, matched []string) {
	t.Helper()
	ctx := context.Background()
	if txn.phase == PhasePrepared || txn.phase == PhaseIsolating {
		if err := txn.StartTasks(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if txn.phase == PhaseRunning {
		if err := txn.ObserveTasks(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if txn.phase == PhaseRunning {
		if err := txn.Restage(ctx, matched); err != nil {
			t.Fatal(err)
		}
	}
	if txn.phase == PhaseRestaging {
		if err := txn.RestoreUnstaged(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if txn.phase == PhaseRestoring {
		if err := txn.Verify(ctx, matched); err != nil {
			t.Fatal(err)
		}
	}
	if err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidIDRejected(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "x\x00y"} {
		if _, err := Begin(context.Background(), repo, id); err == nil {
			t.Fatalf("Begin(%q) succeeded, want error", id)
		}
	}
}

func TestDirectRunOnStagedRefusesTemporaryPatternIndex(t *testing.T) {
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	realIndex := repo.IndexPath
	before := fileSHA(t, realIndex)

	temp := filepath.Join(repo.GitDir, "next-index-123.lock")
	t.Setenv("GIT_INDEX_FILE", temp)

	if _, err := Begin(context.Background(), repo, "temp"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin error = %v, want ErrRecoveryRequired", err)
	}
	if _, err := os.Lstat(temp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary index was created: %v", err)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written: %v", err)
	}
	if got := fileSHA(t, realIndex); got != before {
		t.Fatalf("real index changed: %s -> %s", before, got)
	}
}

func TestJournalWrittenBeforeFirstMutation(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	realIndex := repo.IndexPath
	before := fileSHA(t, realIndex)

	txn, err := Begin(context.Background(), repo, "first")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })

	path := journalPath(t, repo)
	journal := mustReadJournal(t, path)
	if journal.Phase != PhasePrepared {
		t.Fatalf("phase = %q, want %q", journal.Phase, PhasePrepared)
	}
	if journal.PID != os.Getpid() {
		t.Fatalf("pid = %d, want %d", journal.PID, os.Getpid())
	}
	if journal.Original.IndexPath != repo.IndexPath {
		t.Fatalf("journal index = %q, want %q", journal.Original.IndexPath, repo.IndexPath)
	}
	if got := fileSHA(t, realIndex); got != before {
		t.Fatalf("index mutated by Begin: %s -> %s", before, got)
	}
}

func TestLockAcquiredBeforeJournalAndConcurrentContenderCannotChangeIt(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	winner, err := Begin(context.Background(), repo, "winner")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = winner.Close() })

	path := journalPath(t, repo)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Begin(context.Background(), repo, "loser"); !errors.Is(err, ErrRecoveryRequired) || !errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("contender error = %v, want ErrRecoveryRequired wrapping lockx.ErrHeld", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("losing contender changed the journal bytes")
	}
	if err := winner.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	completeTransaction(t, winner, []string{"a.txt"})
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal still exists after Commit: %v", err)
	}
}

func TestJournalRecordsOriginalIntendedAndVerifiedCheckpoints(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "checkpoints")
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	journal := mustReadJournal(t, journalPath(t, repo))
	if journal.Intended == nil || journal.Verified == nil {
		t.Fatal("Intended/Verified checkpoints were not recorded")
	}
	if !reflect.DeepEqual(journal.Files, []string{"a.txt"}) {
		t.Fatalf("Files = %q", journal.Files)
	}
	if journal.Original.Worktree["a.txt"] == "" {
		t.Fatal("Original worktree hash was not recorded")
	}
	if journal.Original.OIDs["a.txt"] == "" {
		t.Fatal("Original index OID was not recorded")
	}
	if !reflect.DeepEqual(*journal.Intended, journal.Original) || !reflect.DeepEqual(*journal.Verified, journal.Original) {
		t.Fatal("prepared Intended/Verified must equal Original")
	}
	completeTransaction(t, txn, []string{"a.txt"})
}

func TestNormalAndAlternateEffectiveIndexTransactions(t *testing.T) {
	t.Run("normal_commit", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		realIndex := repo.IndexPath
		t.Setenv("GIT_INDEX_FILE", realIndex)
		before := fileSHA(t, realIndex)

		txn, err := Begin(context.Background(), repo, "normal")
		if err != nil {
			t.Fatal(err)
		}
		if txn.IndexRole != IndexReal {
			t.Fatalf("role = %q, want %q", txn.IndexRole, IndexReal)
		}
		if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
			t.Fatal(err)
		}
		completeTransaction(t, txn, []string{"a.txt"})
		if got := fileSHA(t, realIndex); got != before {
			t.Fatalf("real index changed: %s -> %s", before, got)
		}
	})

	t.Run("alternate_standalone", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		runGit(t, repo, "commit", "-m", "base")

		alternate := filepath.Join(repo.GitDir, "alt-index")
		runGitIndex(t, repo, alternate, "read-tree", "HEAD")
		writeTestFile(t, root, "b.txt", "b\n")
		runGitIndex(t, repo, alternate, "add", "--", "b.txt")

		realIndex := repo.IndexPath
		realBefore := fileSHA(t, realIndex)
		alternateBefore := fileSHA(t, alternate)
		t.Setenv("GIT_INDEX_FILE", alternate)

		txn, err := Begin(context.Background(), repo, "alternate")
		if err != nil {
			t.Fatal(err)
		}
		if txn.IndexRole != IndexAlternateStandalone {
			t.Fatalf("role = %q, want %q", txn.IndexRole, IndexAlternateStandalone)
		}
		if txn.IndexPath != alternate {
			t.Fatalf("index = %q, want %q", txn.IndexPath, alternate)
		}
		if err := txn.Prepare(context.Background(), []string{"b.txt"}); err != nil {
			t.Fatal(err)
		}
		completeTransaction(t, txn, []string{"b.txt"})
		if got := fileSHA(t, realIndex); got != realBefore {
			t.Fatalf("default index changed: %s -> %s", realBefore, got)
		}
		if got := fileSHA(t, alternate); got != alternateBefore {
			t.Fatalf("alternate index changed: %s -> %s", alternateBefore, got)
		}
	})
}

func TestPreservesUnstagedHunksInPartiallyStagedFile(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	base := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	formatted := "formatted line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	writeTestFile(t, root, "a.txt", base)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", base+"unstaged\n")
	originalPatchID := patchID(t, root, unstagedDiff(t, repo, "a.txt"))

	txn, err := Begin(context.Background(), repo, "partial")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(txn.Partial, []string{"a.txt"}) {
		t.Fatalf("Partial = %q, want [a.txt]", txn.Partial)
	}
	if len(txn.partials) != 1 {
		t.Fatalf("partials = %d, want 1", len(txn.partials))
	}
	if txn.partials[0].BaseOID == "" || txn.partials[0].OriginalOID == "" || txn.partials[0].BaseFile == "" {
		t.Fatalf("partial evidence = %#v", txn.partials[0])
	}

	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "a.txt"); got != base {
		t.Fatalf("worktree after isolation = %q, want staged content", got)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The formatter changes line 1, far outside the three-line context of the
	// unstaged append at the end of the file.
	writeTestFile(t, root, "a.txt", formatted)
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := indexContent(t, repo, "a.txt"); got != formatted {
		t.Fatalf("index content = %q, want formatted staged content", got)
	}
	if got := readTestFile(t, root, "a.txt"); got != formatted+"unstaged\n" {
		t.Fatalf("worktree = %q, want formatted content plus the unstaged append", got)
	}
	if got := patchID(t, root, unstagedDiff(t, repo, "a.txt")); got != originalPatchID {
		t.Fatalf("unstaged patch ID = %q, want %q", got, originalPatchID)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatalf("second Commit = %v, want idempotent nil", err)
	}
}

func TestRestagesOnlyMatchedOutputsWithLiteralPathspecs(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "[a].txt", "bracket\n")
	writeTestFile(t, root, "a.txt", "plain\n")
	stage(t, repo, "[a].txt", "a.txt")
	bracketBefore := indexOID(t, repo, "[a].txt")
	plainBefore := indexOID(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "literal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"[a].txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "[a].txt", "bracket formatted\n")
	writeTestFile(t, root, "a.txt", "plain task output\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"[a].txt"}); err != nil {
		t.Fatal(err)
	}
	if got := indexOID(t, repo, "[a].txt"); got == bracketBefore {
		t.Fatal("matched magic-name path was not restaged")
	}
	if got := indexOID(t, repo, "a.txt"); got != plainBefore {
		t.Fatal("unmatched path was restaged")
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"[a].txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestTaskFailureRollsBackIndexAndWorktree(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	before := indexOID(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "rollback")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "bad output\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Rollback(context.Background(), errors.New("task failed")); err != nil {
		t.Fatal(err)
	}
	if got := indexOID(t, repo, "a.txt"); got != before {
		t.Fatalf("index OID = %q, want %q", got, before)
	}
	if got := readTestFile(t, root, "a.txt"); got != "base\n" {
		t.Fatalf("worktree = %q, want original", got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal exists after successful rollback: %v", err)
	}
}

func TestRestoreConflictFailsClosedBeforeIndexWriteAndRollsBack(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", "a\nunstaged\n")
	before := fileSHA(t, repo.IndexPath)

	txn, err := Begin(context.Background(), repo, "conflict")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRestoreConflict) {
		t.Fatalf("Restage error = %v, want ErrRestoreConflict", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != before {
		t.Fatalf("index changed before the conflict was reported: %s -> %s", before, got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); err != nil {
		t.Fatalf("journal was not preserved: %v", err)
	}
	if err := txn.Rollback(context.Background(), errors.New("restore conflict")); err != nil {
		t.Fatalf("Rollback after safe conflict = %v", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != "a\nunstaged\n" {
		t.Fatalf("worktree = %q, want exact original", got)
	}
	if got := fileSHA(t, repo.IndexPath); got != before {
		t.Fatalf("rollback changed the index: %s -> %s", before, got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal survives verified rollback: %v", err)
	}
	if _, err := os.Lstat(txn.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory survives verified rollback: %v", err)
	}
}

func TestRollbackRefusesConcurrentChange(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "foreign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "bad output\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}

	writeTestFile(t, root, "b.txt", "foreign\n")
	stage(t, repo, "b.txt")
	indexBefore := fileSHA(t, repo.IndexPath)

	if err := txn.Rollback(context.Background(), errors.New("task failed")); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Rollback error = %v, want ErrRecoveryRequired", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("rollback replaced the foreign index: %s -> %s", indexBefore, got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); err != nil {
		t.Fatalf("journal was removed: %v", err)
	}
	if _, err := os.Lstat(txn.backupPath); err != nil {
		t.Fatalf("backup was removed: %v", err)
	}
	if got := indexOID(t, repo, "b.txt"); got == "" {
		t.Fatal("foreign staged entry was overwritten")
	}
}

func TestObserveTasksRejectsIndexMutation(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "index-mutation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "b.txt", "b\n")
	stage(t, repo, "b.txt")
	if err := txn.ObserveTasks(context.Background()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("ObserveTasks error = %v, want ErrRecoveryRequired", err)
	}
}

func TestVerifyRejectsForeignIndexChange(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "verify-foreign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "b.txt", "foreign\n")
	stage(t, repo, "b.txt")
	if err := txn.Verify(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Verify error = %v, want ErrRecoveryRequired", err)
	}
}

func TestValidateMatchedRejectsUnsafePaths(t *testing.T) {
	t.Parallel()
	for _, paths := range [][]string{
		{""},
		{"/absolute"},
		{"../escape"},
		{"dir/../../escape"},
		{"nul\x00path"},
	} {
		if _, err := validateMatched(paths); err == nil {
			t.Fatalf("validateMatched(%q) succeeded, want error", paths)
		}
	}
	got, err := validateMatched([]string{"b.txt", "a.txt", "a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"a.txt", "b.txt"}) {
		t.Fatalf("validateMatched = %q", got)
	}
}

func TestParseIndexEntriesPreservesRawPaths(t *testing.T) {
	t.Parallel()
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 64)
	output := []byte("100644 " + sha1 + " 0\tdir/a b.txt\x00100755 " + sha2 + " 0\tdir/line\nbreak.txt\x00")
	entries, err := parseIndexEntries(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Path != "dir/a b.txt" || entries[0].Mode != "100644" || entries[0].OID != sha1 || entries[0].Stage != "0" {
		t.Fatalf("entry 0 = %#v", entries[0])
	}
	if entries[1].Path != "dir/line\nbreak.txt" {
		t.Fatalf("entry 1 path = %q", entries[1].Path)
	}
}

func TestBeginRefusesInterruptedJournalWithoutDeletingIt(t *testing.T) {
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "interrupted")
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Close(); err != nil {
		t.Fatal(err)
	}
	path := journalPath(t, repo)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Begin(context.Background(), repo, "second"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin error = %v, want ErrRecoveryRequired", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("interrupted journal was changed or deleted")
	}
}

func TestBeginRefusesOrphanTransactionDirectory(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	dir, err := gitPath(context.Background(), repo, "outgit/run-on-staged/txn/orphan")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Begin(context.Background(), repo, "orphan"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin error = %v, want ErrRecoveryRequired", err)
	}
}

// This test closes and reopens the lease, so it stays sequential: concurrent
// test forks can transiently retain the closed lease descriptor.
func TestCloseReleasesLeaseWithoutCleanup(t *testing.T) {
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "close-only")
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(journalPath(t, repo)); err != nil {
		t.Fatalf("Close removed the journal: %v", err)
	}
	if _, err := os.Lstat(txn.backupPath); err != nil {
		t.Fatalf("Close removed the backup: %v", err)
	}
	if _, err := Begin(context.Background(), repo, "after-close"); !errors.Is(err, ErrRecoveryRequired) || errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Begin error = %v, want journal refusal with the lease released", err)
	}
}

func TestReadJournalValidatesSchemaAndJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")

	valid := Journal{SchemaVersion: JournalSchemaVersion, ID: "x", Phase: PhasePrepared}
	data, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readJournal(path)
	if err != nil || got.ID != "x" {
		t.Fatalf("readJournal = %#v, %v", got, err)
	}

	if err := os.WriteFile(path, []byte(`{"schema_version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readJournal(path); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("schema error = %v, want ErrRecoveryRequired", err)
	}

	if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readJournal(path); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("JSON error = %v, want ErrRecoveryRequired", err)
	}

	if err := os.WriteFile(path, []byte(`{"schema_version":1,"phase":"bogus"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readJournal(path); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("phase error = %v, want ErrRecoveryRequired", err)
	}

	awaiting, err := json.Marshal(Journal{SchemaVersion: JournalSchemaVersion, ID: "g31", Phase: PhaseAwaitingPostCommit})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, awaiting, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readJournal(path); err != nil {
		t.Fatalf("awaiting-post-commit journal rejected: %v", err)
	}
}

func TestRestageRejectsMatchedSetChange(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	writeTestFile(t, root, "b.txt", "b\n")
	stage(t, repo, "a.txt", "b.txt")

	txn, err := Begin(context.Background(), repo, "set-change")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"b.txt"}); err == nil {
		t.Fatal("Restage accepted a changed matched set")
	}
}

func TestVerifyRejectsBranchChange(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "branch-change")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.git(context.Background(), nil, "", "symbolic-ref", "HEAD", "refs/heads/other"); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Verify error = %v, want ErrRecoveryRequired", err)
	}
}

func TestRestoreRejectsTamperedCandidateFingerprint(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	base := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	formatted := "formatted line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	writeTestFile(t, root, "a.txt", base)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", base+"unstaged\n")

	txn, err := Begin(context.Background(), repo, "candidate-tamper")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", formatted)
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	txn.partials[0].CandidateOID = "0000000000000000000000000000000000000000"
	if err := txn.RestoreUnstaged(context.Background()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("RestoreUnstaged error = %v, want ErrRecoveryRequired", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != formatted {
		t.Fatalf("worktree = %q, want unchanged task output", got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); err != nil {
		t.Fatalf("journal was not preserved: %v", err)
	}
}

func TestMergeMetadataIsProtected(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	mergeHead := filepath.Join(repo.GitDir, "MERGE_HEAD")
	mergeMsg := filepath.Join(repo.GitDir, "MERGE_MSG")
	if err := os.WriteFile(mergeHead, []byte(strings.Repeat("a", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mergeMsg, []byte("merge in progress\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	txn, err := Begin(context.Background(), repo, "merge")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if len(txn.Original.Merge) != 2 {
		t.Fatalf("merge checkpoint = %#v, want MERGE_HEAD and MERGE_MSG", txn.Original.Merge)
	}
	if err := os.WriteFile(mergeMsg, []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("StartTasks error = %v, want ErrRecoveryRequired", err)
	}
}

func TestValidateIDRejectsUnsafeSegments(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a b", "x\x00y", strings.Repeat("a", 129)} {
		if err := validateID(id); err == nil {
			t.Fatalf("validateID(%q) succeeded, want error", id)
		}
	}
	for _, id := range []string{"ok", "ok-id_1.2", "ABC123"} {
		if err := validateID(id); err != nil {
			t.Fatalf("validateID(%q) = %v", id, err)
		}
	}
}

func requireSymlinks(t *testing.T) {
	t.Helper()
	if os.PathSeparator == '\\' {
		t.Skip("symlinks require privileges on Windows")
	}
}

func TestRestoreRejectsWorktreeChangedAfterRestage(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	staged := "A\n"
	unstaged := "A\nU\n"
	taskOutput := "U\nA\nU\n"

	writeTestFile(t, root, "a.txt", staged)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", unstaged)

	txn, err := Begin(context.Background(), repo, "post-restage-change")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", taskOutput)
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", taskOutput+"foreign\n")

	if err := txn.RestoreUnstaged(context.Background()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("RestoreUnstaged error = %v, want ErrRecoveryRequired", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != taskOutput+"foreign\n" {
		t.Fatalf("worktree = %q, want unchanged foreign output", got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); err != nil {
		t.Fatalf("journal was not preserved: %v", err)
	}
}

func TestRollbackRestoresExactOriginalPartialFingerprint(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	base := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	formatted := "formatted line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	writeTestFile(t, root, "a.txt", base)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", base+"unstaged\n")
	originalOID := strings.TrimSpace(string(runGit(t, repo, "hash-object", "--no-filters", "--", "a.txt")))

	txn, err := Begin(context.Background(), repo, "rollback-partial")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", formatted)
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Rollback(context.Background(), errors.New("task failed")); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "a.txt"); got != base+"unstaged\n" {
		t.Fatalf("worktree = %q, want exact original fingerprint", got)
	}
	restoredOID := strings.TrimSpace(string(runGit(t, repo, "hash-object", "--no-filters", "--", "a.txt")))
	if restoredOID != originalOID {
		t.Fatalf("rollback worktree object ID = %q, want %q", restoredOID, originalOID)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal exists after exact rollback: %v", err)
	}
}

func TestCheckoutIndexUsesNULForMagicNames(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "[a].txt", "bracket\n")
	writeTestFile(t, root, "a.txt", "plain\n")
	stage(t, repo, "[a].txt", "a.txt")

	txn, err := Begin(context.Background(), repo, "magic-checkout")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"[a].txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "[a].txt", "task output\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An unrelated worktree change must not be glob-matched by checkout-index.
	writeTestFile(t, root, "a.txt", "changed by task or user\n")
	if err := txn.Rollback(context.Background(), errors.New("task failed")); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "[a].txt"); got != "bracket\n" {
		t.Fatalf("[a].txt = %q, want exact staged content", got)
	}
	if got := readTestFile(t, root, "a.txt"); got != "changed by task or user\n" {
		t.Fatalf("a.txt = %q, want untouched unmatched file", got)
	}
}

func TestIndexLockIsRefusedAndPreserved(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "index-lock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	lockPath := txn.IndexPath + ".lock"
	if err := os.WriteFile(lockPath, []byte("held by Git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("StartTasks error = %v, want ErrRecoveryRequired", err)
	}
	if _, err := os.Lstat(lockPath); err != nil {
		t.Fatalf("index lock was removed: %v", err)
	}
}

func TestIndexPathSymlinkRefusedBeforeLease(t *testing.T) {
	requireSymlinks(t)
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	realIndex := repo.IndexPath
	link := filepath.Join(repo.GitDir, "linked-index")
	if err := os.Symlink(realIndex, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", link)

	if _, err := Begin(context.Background(), repo, "symlink-index"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin error = %v, want ErrRecoveryRequired", err)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written before rejection: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("symlink index was removed: %v", err)
	}
}

func TestIndexPathNonregularRefusedBeforeLease(t *testing.T) {
	_, repo := testRepo(t)
	directoryIndex := filepath.Join(repo.GitDir, "directory-index")
	if err := os.Mkdir(directoryIndex, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", directoryIndex)

	if _, err := Begin(context.Background(), repo, "directory-index"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin error = %v, want ErrRecoveryRequired", err)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written before rejection: %v", err)
	}
}

func TestPrepareRejectsStagedDelete(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "rm", "-f", "--", "a.txt")
	before := fileSHA(t, repo.IndexPath)

	txn, err := Begin(context.Background(), repo, "staged-delete")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != before {
		t.Fatalf("index changed by rejected Prepare: %s -> %s", before, got)
	}
}

func TestPrepareRejectsSymlinkAndTypechange(t *testing.T) {
	t.Parallel()
	t.Run("staged_symlink", func(t *testing.T) {
		requireSymlinks(t)
		root, repo := testRepo(t)
		if err := os.Symlink("target", filepath.Join(root, "link.txt")); err != nil {
			t.Fatal(err)
		}
		stage(t, repo, "link.txt")

		txn, err := Begin(context.Background(), repo, "symlink-entry")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = txn.Close() })
		if err := txn.Prepare(context.Background(), []string{"link.txt"}); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
		}
	})

	t.Run("typechange", func(t *testing.T) {
		requireSymlinks(t)
		root, repo := testRepo(t)
		writeTestFile(t, root, "file.txt", "regular\n")
		stage(t, repo, "file.txt")
		if err := os.Remove(filepath.Join(root, "file.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target", filepath.Join(root, "file.txt")); err != nil {
			t.Fatal(err)
		}
		stage(t, repo, "file.txt")

		txn, err := Begin(context.Background(), repo, "typechange")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = txn.Close() })
		if err := txn.Prepare(context.Background(), []string{"file.txt"}); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
		}
	})
}

func TestPrepareAllowsStagedRename(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "old.txt", "content\n")
	stage(t, repo, "old.txt")
	runGit(t, repo, "commit", "-m", "base")
	runGit(t, repo, "mv", "old.txt", "new.txt")

	txn, err := Begin(context.Background(), repo, "rename")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"new.txt"}); err != nil {
		t.Fatal(err)
	}
	completeTransaction(t, txn, []string{"new.txt"})
	if got := indexOID(t, repo, "new.txt"); got == "" {
		t.Fatal("renamed path is not staged")
	}
	if got := indexOID(t, repo, "old.txt"); got != "" {
		t.Fatal("old path still exists in the index")
	}
}

func TestPrepareRejectsSymlinkParentEscape(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	root, repo := testRepo(t)
	outside := t.TempDir()
	writeTestFile(t, outside, "evil.txt", "outside\n")
	writeTestFile(t, root, "dir/evil.txt", "inside\n")
	stage(t, repo, "dir/evil.txt")
	if err := os.RemoveAll(filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	before := fileSHA(t, repo.IndexPath)

	txn, err := Begin(context.Background(), repo, "symlink-parent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"dir/evil.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != before {
		t.Fatalf("index changed by rejected Prepare: %s -> %s", before, got)
	}
}

func TestUnsupportedPhaseTransitions(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "phases")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("early RestoreUnstaged error = %v, want ErrRecoveryRequired", err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("early Verify error = %v, want ErrRecoveryRequired", err)
	}
	if err := txn.Commit(context.Background()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("early Commit error = %v, want ErrRecoveryRequired", err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Rollback(context.Background(), errors.New("late")); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("post-restage Rollback error = %v, want ErrRecoveryRequired", err)
	}
}

func TestBeginRefusesAwaitingPostCommitJournal(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	path := journalPath(t, repo)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(Journal{SchemaVersion: JournalSchemaVersion, ID: "g31", Phase: PhaseAwaitingPostCommit})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Begin(context.Background(), repo, "after-g31"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin error = %v, want ErrRecoveryRequired", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("awaiting-post-commit journal was removed: %v", err)
	}
}

func TestCommittedPhaseCleanupIsIdempotent(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "committed-cleanup")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	// Simulate a durable committed phase whose cleanup did not finish.
	txn.phase = PhaseCommitted
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal exists after committed cleanup: %v", err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatalf("repeated committed cleanup = %v, want nil", err)
	}
}

func TestSnapshotWorktreeDifferentiatesMissingAndUnsupported(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	observed, err := txn.snapshotWorktree(context.Background(), []string{"a.txt"})
	if err != nil {
		t.Fatalf("missing snapshot error = %v", err)
	}
	if observed.Worktree["a.txt"] != "" {
		t.Fatalf("missing worktree = %q, want empty", observed.Worktree["a.txt"])
	}
	if observed.Modes["a.txt"] != "" {
		t.Fatalf("missing mode = %q, want empty", observed.Modes["a.txt"])
	}
	if observed.Perms["a.txt"] != "" {
		t.Fatalf("missing permission = %q, want empty", observed.Perms["a.txt"])
	}

	if err := os.Mkdir(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.snapshotWorktree(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("directory snapshot error = %v, want ErrRecoveryRequired", err)
	}

	if os.PathSeparator != '\\' {
		if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target", filepath.Join(root, "a.txt")); err != nil {
			t.Fatal(err)
		}
		if _, err := txn.snapshotWorktree(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("symlink snapshot error = %v, want ErrRecoveryRequired", err)
		}
	}
}

func TestRestoresCRLFCheckoutWithoutCorruptingLineEndings(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, ".gitattributes", "*.txt text eol=crlf\n")
	stage(t, repo, ".gitattributes")
	runGit(t, repo, "commit", "-m", "attributes")
	writeTestFile(t, root, "a.txt", "line1\nline2\n")
	stage(t, repo, "a.txt")
	// Force the checkout conversion that the task will see.
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "checkout-index", "-f", "--", "a.txt")
	if got := readTestFile(t, root, "a.txt"); got != "line1\r\nline2\r\n" {
		t.Fatalf("checkout did not produce CRLF: %q", got)
	}
	writeTestFile(t, root, "a.txt", "line1\r\nline2\r\nunstaged\r\n")

	txn, err := Begin(context.Background(), repo, "crlf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if len(txn.partials) != 1 {
		t.Fatalf("partials = %d, want 1", len(txn.partials))
	}
	if txn.partials[0].BaseOID == txn.Original.OIDs["a.txt"] {
		t.Fatal("checkout conversion was not accounted for in the staged base fingerprint")
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "a.txt"); got != "line1\r\nline2\r\n" {
		t.Fatalf("isolated worktree = %q, want CRLF checkout", got)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted line1\r\nline2\r\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := indexContent(t, repo, "a.txt"); got != "formatted line1\nline2\n" {
		t.Fatalf("index content = %q, want normalized LF", got)
	}
	if got := readTestFile(t, root, "a.txt"); got != "formatted line1\r\nline2\r\nunstaged\r\n" {
		t.Fatalf("worktree = %q, want CRLF task output plus the CRLF unstaged line", got)
	}
}

func TestReconciliationDoesNotPublishUnstagedObject(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	base := "line1\nline2\nline3\nline4\nline5\n"
	writeTestFile(t, root, "a.txt", base)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", base+"unstaged\n")
	originalOID := strings.TrimSpace(string(runGit(t, repo, "hash-object", "--no-filters", "--", "a.txt")))
	if _, err := repo.Run(context.Background(), "cat-file", "-e", originalOID+"^{blob}"); err == nil {
		t.Fatal("fixture already contains the raw unstaged blob")
	}

	txn, err := Begin(context.Background(), repo, "no-leak")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted line1\nline2\nline3\nline4\nline5\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.Run(context.Background(), "cat-file", "-e", originalOID+"^{blob}"); err == nil {
		t.Fatalf("raw unstaged blob %s leaked into the repository object database", originalOID)
	}
	if _, err := os.Lstat(txn.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory survives success: %v", err)
	}
}

// contextual hunk inside it matches several places, which is exactly what a
// stable patch ID cannot distinguish.
func TestPrepareRefusesMissingMatchedPathAndCleansUp(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	before := fileSHA(t, repo.IndexPath)

	txn, err := Begin(context.Background(), repo, "missing-before-effects")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("aborting preparation recreated the worktree file: %v", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != before {
		t.Fatalf("index changed during aborted preparation: %s -> %s", before, got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal survives unmutated preparation abort: %v", err)
	}
	if _, err := os.Lstat(txn.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory survives unmutated preparation abort: %v", err)
	}
	if err := txn.Rollback(context.Background(), errors.New("aborted")); err == nil {
		t.Fatal("Rollback after aborted preparation succeeded, want closed transaction")
	}
}

func TestTaskDeletionOfNonpartialFileIsStaged(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	runGit(t, repo, "commit", "-m", "base")
	writeTestFile(t, root, "a.txt", "staged\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "task-delete")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if got := txn.RestagedPaths(); !reflect.DeepEqual(got, []string{"a.txt"}) {
		t.Fatalf("RestagedPaths = %v, want [a.txt] for a task deletion", got)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := indexOID(t, repo, "a.txt"); got != "" {
		t.Fatalf("intentional task deletion was not staged: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(root, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree file was recreated: %v", err)
	}
}

func TestRestoreReplacesPathWithoutModifyingOtherHardLinks(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	base := "line1\nline2\nline3\nline4\nline5\n"
	writeTestFile(t, root, "a.txt", base)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", base+"unstaged\n")

	txn, err := Begin(context.Background(), repo, "hardlink")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	formatted := "formatted line1\nline2\nline3\nline4\nline5\n"
	writeTestFile(t, root, "a.txt", formatted)
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "hardlink-copy.txt")
	if err := os.Link(filepath.Join(root, "a.txt"), other); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := readTestFile(t, root, "a.txt"); got != formatted+"unstaged\n" {
		t.Fatalf("a.txt = %q, want formatted plus unstaged", got)
	}
	if got := readTestFile(t, root, "hardlink-copy.txt"); got != formatted {
		t.Fatalf("hard link content changed to %q; live inode was modified", got)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".run-on-staged-restore-") {
			t.Fatalf("restore temp file left behind: %s", entry.Name())
		}
	}
}

func TestPrepareRefusesUnstagedModeChange(t *testing.T) {
	t.Parallel()
	requireFileMode(t)
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}

	txn, err := Begin(context.Background(), repo, "mode-change")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal survives mode refusal: %v", err)
	}
}

func TestTaskModeIsRestagedAndPreserved(t *testing.T) {
	t.Parallel()
	requireFileMode(t)
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "task-mode")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if got := txn.RestagedPaths(); !reflect.DeepEqual(got, []string{"a.txt"}) {
		t.Fatalf("RestagedPaths = %v, want [a.txt]", got)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := indexMode(t, repo, "a.txt"); got != "100755" {
		t.Fatalf("index mode = %q, want 100755", got)
	}
	info, err := os.Lstat(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if worktreeMode(info.Mode()) != "100755" {
		t.Fatalf("worktree mode = %s, want task executable mode", info.Mode())
	}
}

func TestRollbackRestoresOriginalMode(t *testing.T) {
	t.Parallel()
	requireFileMode(t)
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", "base\nunstaged\n")

	txn, err := Begin(context.Background(), repo, "rollback-mode")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Rollback(context.Background(), errors.New("task failed")); err != nil {
		t.Fatal(err)
	}

	if got := readTestFile(t, root, "a.txt"); got != "base\nunstaged\n" {
		t.Fatalf("worktree = %q, want original bytes", got)
	}
	info, err := os.Lstat(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if worktreeMode(info.Mode()) != "100644" {
		t.Fatalf("rollback mode = %s, want non-executable", info.Mode())
	}
}

func TestCoreFilemodeFalseIgnoresModeDrift(t *testing.T) {
	t.Parallel()
	requireFileMode(t)
	root, repo := testRepo(t)
	runGit(t, repo, "config", "core.filemode", "false")
	writeTestFile(t, root, "a.txt", "base\n")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "filemode-off")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	completeTransaction(t, txn, []string{"a.txt"})
	if got := indexMode(t, repo, "a.txt"); got != "100644" {
		t.Fatalf("index mode = %q, want core.filemode=false to ignore the executable bit", got)
	}
}

func duplicateBlock(lines int) string {
	return strings.Repeat("ABCDE\n", lines)
}

func TestRestorePlacesDuplicateBlockAtExactPosition(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	block := duplicateBlock(12)
	writeTestFile(t, root, "a.txt", block)
	stage(t, repo, "a.txt")
	// Insert X after the eighth identical line as an unstaged change.
	worktree := duplicateBlock(8) + "X\n" + duplicateBlock(4)
	writeTestFile(t, root, "a.txt", worktree)

	txn, err := Begin(context.Background(), repo, "duplicate-placement")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The task prepends a line, so line numbers alone cannot place the hidden
	// edit; the three-way merge must use the staged base to keep it after line 8.
	taskOutput := "HEADER\n" + block
	writeTestFile(t, root, "a.txt", taskOutput)
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := "HEADER\n" + duplicateBlock(8) + "X\n" + duplicateBlock(4)
	if got := readTestFile(t, root, "a.txt"); got != want {
		t.Fatalf("worktree = %q, want exact duplicate-block placement", got)
	}
	if got := indexContent(t, repo, "a.txt"); got != taskOutput {
		t.Fatalf("index content = %q, want exact task output", got)
	}
}

func TestRestorePreflightsEveryCandidateBeforeWriting(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	mergeable := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	writeTestFile(t, root, "a.txt", mergeable)
	writeTestFile(t, root, "b.txt", "same\n")
	stage(t, repo, "a.txt", "b.txt")
	writeTestFile(t, root, "a.txt", mergeable+"unstaged-a\n")
	writeTestFile(t, root, "b.txt", "same\nunstaged-b\n")
	indexBefore := fileSHA(t, repo.IndexPath)

	txn, err := Begin(context.Background(), repo, "preflight-all")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	matched := []string{"a.txt", "b.txt"}
	if err := txn.Prepare(context.Background(), matched); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), matched); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	aOutput := "formatted line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	bOutput := "same\nchanged-by-task\n"
	writeTestFile(t, root, "a.txt", aOutput)
	writeTestFile(t, root, "b.txt", bOutput)
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := txn.Restage(context.Background(), matched); !errors.Is(err, ErrRestoreConflict) {
		t.Fatalf("Restage error = %v, want ErrRestoreConflict", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("index changed before all candidates were proven: %s -> %s", indexBefore, got)
	}
	if got := readTestFile(t, root, "a.txt"); got != aOutput {
		t.Fatalf("earlier candidate was written before the later conflict: %q", got)
	}
	if got := readTestFile(t, root, "b.txt"); got != bOutput {
		t.Fatalf("conflicting file changed: %q", got)
	}
	if err := txn.Rollback(context.Background(), errors.New("preflight conflict")); err != nil {
		t.Fatalf("Rollback after safe preflight conflict = %v", err)
	}
	if got := readTestFile(t, root, "a.txt"); got != mergeable+"unstaged-a\n" {
		t.Fatalf("a.txt = %q, want exact original", got)
	}
	if got := readTestFile(t, root, "b.txt"); got != "same\nunstaged-b\n" {
		t.Fatalf("b.txt = %q, want exact original", got)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal survives verified rollback: %v", err)
	}
}

func TestRestoreAllowsUniqueDisjointChanges(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	baseA := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	baseB := "b1\nb2\nb3\nb4\nb5\nb6\nb7\nb8\n"
	writeTestFile(t, root, "a.txt", baseA)
	writeTestFile(t, root, "b.txt", baseB)
	stage(t, repo, "a.txt", "b.txt")
	writeTestFile(t, root, "a.txt", baseA+"unstaged-a\n")
	writeTestFile(t, root, "b.txt", "unstaged-b\n"+baseB)

	txn, err := Begin(context.Background(), repo, "unique-disjoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	matched := []string{"a.txt", "b.txt"}
	if err := txn.Prepare(context.Background(), matched); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), matched); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	aOutput := "formatted line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	bOutput := "b1\nb2\nb3\nb4\nb5\nb6\nb7\nformatted b8\n"
	writeTestFile(t, root, "a.txt", aOutput)
	writeTestFile(t, root, "b.txt", bOutput)
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), matched); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), matched); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := readTestFile(t, root, "a.txt"); got != aOutput+"unstaged-a\n" {
		t.Fatalf("a.txt = %q, want formatted content plus its unstaged line", got)
	}
	if got := readTestFile(t, root, "b.txt"); got != "unstaged-b\n"+bOutput {
		t.Fatalf("b.txt = %q, want its unstaged line plus formatted content", got)
	}
}

func TestBinaryPartialReconciliation(t *testing.T) {
	t.Parallel()
	staged := "bin\x00one\n"
	unstaged := "bin\x00two\n"

	t.Run("unchanged_task_uses_original_snapshot", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.bin", staged)
		stage(t, repo, "a.bin")
		writeTestFile(t, root, "a.bin", unstaged)

		txn, err := Begin(context.Background(), repo, "binary-safe")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = txn.Close() })
		if err := txn.Prepare(context.Background(), []string{"a.bin"}); err != nil {
			t.Fatal(err)
		}
		if err := txn.IsolateUnstaged(context.Background(), []string{"a.bin"}); err != nil {
			t.Fatal(err)
		}
		if err := txn.StartTasks(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := txn.ObserveTasks(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := txn.Restage(context.Background(), []string{"a.bin"}); err != nil {
			t.Fatal(err)
		}
		if err := txn.RestoreUnstaged(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := txn.Verify(context.Background(), []string{"a.bin"}); err != nil {
			t.Fatal(err)
		}
		if err := txn.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := readTestFile(t, root, "a.bin"); got != unstaged {
			t.Fatalf("a.bin = %q, want the original unstaged bytes", got)
		}
	})

	t.Run("changed_binary_is_a_safe_conflict", func(t *testing.T) {
		root, repo := testRepo(t)
		runGit(t, repo, "config", "core.trustctime", "false")
		path := filepath.Join(root, "a.bin")
		stamp := time.Unix(1600000000, 0)
		writeTestFile(t, root, "a.bin", staged)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		stage(t, repo, "a.bin")
		// Match the cached stat data but make Git check contents when the staged
		// file and the index have the same modification time.
		writeTestFile(t, root, "a.bin", unstaged)
		for _, name := range []string{path, repo.IndexPath} {
			if err := os.Chtimes(name, stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}
		indexBefore := fileSHA(t, repo.IndexPath)

		txn, err := Begin(context.Background(), repo, "binary-refuse")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = txn.Close() })
		if err := txn.Prepare(context.Background(), []string{"a.bin"}); err != nil {
			t.Fatal(err)
		}
		if err := txn.IsolateUnstaged(context.Background(), []string{"a.bin"}); err != nil {
			t.Fatal(err)
		}
		if got := readTestFile(t, root, "a.bin"); got != staged {
			t.Fatalf("isolated a.bin = %q, want staged bytes %q", got, staged)
		}
		if err := txn.StartTasks(context.Background()); err != nil {
			t.Fatal(err)
		}
		taskOutput := "bin\x00three\n"
		writeTestFile(t, root, "a.bin", taskOutput)
		if err := txn.ObserveTasks(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := txn.Restage(context.Background(), []string{"a.bin"}); !errors.Is(err, ErrRestoreConflict) {
			t.Fatalf("Restage error = %v, want ErrRestoreConflict", err)
		}
		if got := fileSHA(t, repo.IndexPath); got != indexBefore {
			t.Fatalf("index changed before the binary conflict: %s -> %s", indexBefore, got)
		}
		if got := readTestFile(t, root, "a.bin"); got != taskOutput {
			t.Fatalf("a.bin = %q, want unchanged task output", got)
		}
		if err := txn.Rollback(context.Background(), errors.New("binary conflict")); err != nil {
			t.Fatalf("Rollback after safe binary conflict = %v", err)
		}
		if got := readTestFile(t, root, "a.bin"); got != unstaged {
			t.Fatalf("a.bin = %q, want exact original", got)
		}
	})
}

func TestWorktreeModeUsesOwnerExecuteOnly(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not carry a meaningful execute bit")
	}
	cases := map[os.FileMode]string{
		0o644: "100644",
		0o600: "100644",
		0o010: "100644", // group execute only must not select 100755
		0o001: "100644", // other execute only must not select 100755
		0o700: "100755",
		0o100: "100755",
		0o755: "100755",
	}
	for mode, want := range cases {
		if got := worktreeMode(mode); got != want {
			t.Fatalf("worktreeMode(%04o) = %q, want %q", mode, got, want)
		}
	}
}

// A restrictive user file must never be normalized to 0644 by isolation or by
// restoring its private postimage. The task leaves the isolated base untouched,
// so the exact original permission is the expected final permission.
func TestRestrictivePermissionsPreservedThroughSuccess(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not carry full POSIX permissions")
	}
	root, repo := testRepo(t)
	base := "line1\nline2\nline3\n"
	writeTestFile(t, root, "a.txt", base)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", base+"unstaged\n")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o600); err != nil {
		t.Fatal(err)
	}

	txn, err := Begin(context.Background(), repo, "restrictive-success")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("isolated worktree permission = %04o, want 0600", info.Mode().Perm())
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := readTestFile(t, root, "a.txt"); got != base+"unstaged\n" {
		t.Fatalf("worktree = %q, want original bytes", got)
	}
	info, err := os.Lstat(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("worktree permission = %04o, want restrictive 0600 to survive success", info.Mode().Perm())
	}
}

// Rollback must restore the exact original permission, not a 0644 built from
// the Git mode.
func TestRollbackPreservesRestrictivePermissions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not carry full POSIX permissions")
	}
	root, repo := testRepo(t)
	base := "line1\nline2\nline3\n"
	writeTestFile(t, root, "a.txt", base)
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", base+"unstaged\n")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o600); err != nil {
		t.Fatal(err)
	}

	txn, err := Begin(context.Background(), repo, "restrictive-rollback")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The task rewrites the file with a default 0644 mode.
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Rollback(context.Background(), errors.New("task failed")); err != nil {
		t.Fatal(err)
	}

	if got := readTestFile(t, root, "a.txt"); got != base+"unstaged\n" {
		t.Fatalf("worktree = %q, want exact original", got)
	}
	info, err := os.Lstat(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("rollback permission = %04o, want exact original 0600", info.Mode().Perm())
	}
}

// A non-partial path can still hold raw bytes that differ from the index under
// checkout conversion (here core.autocrlf normalizes mixed CRLF/LF on add). Git
// reports the path clean, so it is not partial, yet rollback must restore the
// exact original bytes instead of the normalized checkout.
func TestRollbackPreservesMixedLineEndingsForNonPartial(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	runGit(t, repo, "config", "core.autocrlf", "true")
	original := "a\r\nb\n"
	writeTestFile(t, root, "a.txt", original)
	stage(t, repo, "a.txt")
	// Force stale stat data without making an unstaged content change.
	runGit(t, repo, "config", "diff.autoRefreshIndex", "true")
	stamp := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(root, "a.txt"), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	before := fileSHA(t, repo.IndexPath)

	txn, err := Begin(context.Background(), repo, "mixed-eol")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if len(txn.partials) != 0 {
		t.Fatalf("partials = %d, want 0 for a clean-but-converted path", len(txn.partials))
	}
	if got := fileSHA(t, repo.IndexPath); got != before {
		t.Fatalf("preparation refreshed the effective index: %s -> %s", before, got)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "changed\r\nb\n")
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Rollback(context.Background(), errors.New("task failed")); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "a.txt"); got != original {
		t.Fatalf("rollback worktree = %q, want exact original mixed EOL %q", got, original)
	}
}

func TestPrepareRefusesAssumeUnchanged(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", "base\nunstaged\n")
	runGit(t, repo, "update-index", "--assume-unchanged", "--", "a.txt")
	indexBefore := fileSHA(t, repo.IndexPath)

	txn, err := Begin(context.Background(), repo, "assume-unchanged")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("refusal changed the index: %s -> %s", indexBefore, got)
	}
	tag := strings.Fields(string(runGit(t, repo, "--literal-pathspecs", "ls-files", "-v", "--", "a.txt")))
	if len(tag) == 0 || tag[0] != "h" {
		t.Fatalf("assume-unchanged flag was not preserved: %q", tag)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal survives refusal: %v", err)
	}
	if _, err := os.Lstat(txn.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory survives refusal: %v", err)
	}
}

func TestPrepareRefusesSkipWorktree(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	writeTestFile(t, root, "a.txt", "base\nunstaged\n")
	runGit(t, repo, "update-index", "--skip-worktree", "--", "a.txt")
	indexBefore := fileSHA(t, repo.IndexPath)

	txn, err := Begin(context.Background(), repo, "skip-worktree")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Prepare error = %v, want ErrRecoveryRequired", err)
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("refusal changed the index: %s -> %s", indexBefore, got)
	}
	tag := strings.Fields(string(runGit(t, repo, "--literal-pathspecs", "ls-files", "-v", "--", "a.txt")))
	if len(tag) == 0 || tag[0] != "S" {
		t.Fatalf("skip-worktree flag was not preserved: %q", tag)
	}
	if _, err := os.Lstat(journalPath(t, repo)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal survives refusal: %v", err)
	}
	if _, err := os.Lstat(txn.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory survives refusal: %v", err)
	}
}

// A no-op task must not restage a path whose checkout went through a
// noninvertible smudge filter. Restaging would run the identity clean filter on
// the smudged bytes and rewrite the index blob; the index must stay
// byte-identical and the original unstaged bytes must come back exactly.
func TestRestageSkipsUntouchedSmudgedCheckout(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, ".gitattributes", "*.demo filter=demo\n")
	runGit(t, repo, "config", "filter.demo.smudge", "git hash-object --stdin")
	runGit(t, repo, "config", "filter.demo.clean", "cat")
	stage(t, repo, ".gitattributes")
	writeTestFile(t, root, "a.demo", "staged\n")
	stage(t, repo, "a.demo")
	if got := indexContent(t, repo, "a.demo"); got != "staged\n" {
		t.Fatalf("fixture index content = %q, want %q", got, "staged\n")
	}
	originalWorktree := "staged\nunstaged\n"
	writeTestFile(t, root, "a.demo", originalWorktree)
	indexBefore, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}

	txn, err := Begin(context.Background(), repo, "smudged-noop")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.demo"}); err != nil {
		t.Fatal(err)
	}
	if len(txn.partials) != 1 {
		t.Fatalf("partials = %d, want 1", len(txn.partials))
	}
	if txn.partials[0].BaseOID == txn.Original.OIDs["a.demo"] {
		t.Fatal("fixture did not apply the noninvertible smudge to the staged base")
	}
	if err := txn.IsolateUnstaged(context.Background(), []string{"a.demo"}); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "a.demo"); got == "staged\n" {
		t.Fatal("isolation bypassed the configured smudge filter")
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.demo"}); err != nil {
		t.Fatal(err)
	}
	if got := txn.RestagedPaths(); got == nil || len(got) != 0 {
		t.Fatalf("RestagedPaths = %#v, want non-nil empty for a no-op task", got)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.demo"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	indexAfter, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexAfter, indexBefore) {
		t.Fatal("no-op restage changed the effective index bytes")
	}
	if got := readTestFile(t, root, "a.demo"); got != originalWorktree {
		t.Fatalf("worktree = %q, want exact original unstaged bytes %q", got, originalWorktree)
	}
	if got := indexContent(t, repo, "a.demo"); got != "staged\n" {
		t.Fatalf("index content = %q, want the untouched staged blob", got)
	}
}

// A mode-only change has the same content OID but a different joined Git mode;
// RestagedPaths must still report it so the controller can surface the update.
func TestRestagedPathsReportsModeOnlyChange(t *testing.T) {
	t.Parallel()
	requireFileMode(t)
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")

	txn, err := Begin(context.Background(), repo, "mode-only")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txn.Close() })
	if err := txn.Prepare(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.StartTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := txn.ObserveTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Restage(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if got := txn.RestagedPaths(); !reflect.DeepEqual(got, []string{"a.txt"}) {
		t.Fatalf("RestagedPaths = %v, want [a.txt] for a mode-only change", got)
	}
	if got := indexMode(t, repo, "a.txt"); got != "100755" {
		t.Fatalf("index mode = %q, want 100755", got)
	}
	if got := indexContent(t, repo, "a.txt"); got != "base\n" {
		t.Fatalf("index content = %q, want unchanged content", got)
	}
	if err := txn.RestoreUnstaged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := txn.Verify(context.Background(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
}
