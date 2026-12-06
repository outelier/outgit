package txn

// Tests-only coverage for the fail-closed outcomes in index.go and journal.go.
// Every fixture is a disposable Git repository or temporary directory; nothing
// here touches the repository that hosts the tests, an index lock, or a journal
// that belongs to a live transaction.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/gitx"
)

// runGitInput runs one Git command with explicit stdin for index-info fixtures.
// It uses the same explicit Git environment as gitx.Repository.Run.
func runGitInput(t *testing.T, repo gitx.Repository, input string, argv ...string) {
	t.Helper()
	args := append([]string{"--no-optional-locks", "-C", repo.Root}, argv...)
	command := exec.Command("git", args...)
	command.Env = []string{
		"GIT_DIR=" + repo.GitDir,
		"GIT_WORK_TREE=" + repo.Root,
		"GIT_INDEX_FILE=" + repo.IndexPath,
		"GIT_TERMINAL_PROMPT=0",
	}
	command.Stdin = strings.NewReader(input)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", argv, err, output)
	}
}

func TestParseIndexEntriesRejectsMalformedGitRecords(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		output []byte
	}{
		{
			name:   "missing tab",
			output: []byte("100644 abc123 0\x00"),
		},
		{
			name:   "missing stage",
			output: []byte("100644 abc123\tgood.txt\x00"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseIndexEntries(tc.output); err == nil {
				t.Fatalf("parseIndexEntries(%q) accepted a malformed record", tc.output)
			}
		})
	}
}

// TestValidateIndexFlagsRejectsMalformedRecords proves a malformed `ls-files -v`
// record fails closed instead of being skipped. The portable Git fixture returns
// the malformed record only for that command; every other invocation delegates
// to real Git.
func TestValidateIndexFlagsRejectsMalformedRecords(t *testing.T) {
	ctx := t.Context()
	_, repo := testRepo(t)
	tx := &Transaction{Repo: &repo, Root: repo.Root, IndexPath: repo.IndexPath}
	cases := []struct {
		name string
		oid  string
	}{
		{name: "record shorter than a tag and separator", oid: ""},
		{name: "missing separator after the tag", oid: "x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installFakeGit(t, "bogus-oid", fakeGitCommand("ls-files", "-v", "-z"), map[string]string{fakeGitOIDEnv: tc.oid})

			err := tx.validateIndexFlags(ctx, phaseMatched)
			if !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("validateIndexFlags = %v, want ErrRecoveryRequired", err)
			}
			if !strings.Contains(err.Error(), "malformed") {
				t.Fatalf("error = %q, want a malformed-record refusal", err)
			}
		})
	}
}

func TestWithoutEnvRemovesOnlyMatchingKeyName(t *testing.T) {
	t.Parallel()
	const caseVariant = "git_index_file=case-variant"
	want := []string{"GIT_INDEX_FILE_SUFFIX=keep", "NO_EQUALS"}
	if runtime.GOOS != "windows" {
		want = append([]string{caseVariant}, want...)
	}
	got := withoutEnv([]string{"GIT_INDEX_FILE=first", caseVariant, "GIT_INDEX_FILE_SUFFIX=keep", "NO_EQUALS"}, "GIT_INDEX_FILE")
	if !slices.Equal(got, want) {
		t.Fatalf("withoutEnv = %q, want %q", got, want)
	}
}

func TestValidateMatchedRejectsUnsafeSegments(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		path string
	}{
		{name: "backslash", path: `dir\file.txt`},
		{name: "absolute", path: "/absolute.txt"},
		{name: "empty segment", path: "dir//file.txt"},
		{name: "dot segment", path: "dir/./file.txt"},
		{name: "parent segment", path: "dir/../file.txt"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := validateMatched([]string{test.path}); err == nil {
				t.Fatalf("validateMatched(%q) = nil error, want a rejection", test.path)
			}
		})
	}
}

func TestCleanAbsoluteGitPathRejectsNonAbsoluteOutput(t *testing.T) {
	t.Parallel()
	absolute := filepath.Join(t.TempDir(), "git-index")
	want := absolute
	ending := "\n"
	if runtime.GOOS == "windows" {
		ending = "\r\n"
	} else {
		want += "\n\r"
	}
	value, err := cleanAbsoluteGitPath([]byte(want+ending), "test path")
	if err != nil || value != filepath.Clean(want) {
		t.Fatalf("cleanAbsoluteGitPath(absolute) = %q, %v; want %q, nil", value, err, filepath.Clean(want))
	}
	for _, output := range []string{"", "relative/index\n"} {
		if _, err := cleanAbsoluteGitPath([]byte(output), "test path"); err == nil {
			t.Fatalf("cleanAbsoluteGitPath(%q) = nil error, want a rejection", output)
		}
	}
}

func TestEffectiveIndexHonorsAbsoluteOverrideAndRefusesLockFiles(t *testing.T) {
	_, repo := testRepo(t)
	ctx := context.Background()

	alternate := filepath.Join(t.TempDir(), "alternate-index")
	if err := os.WriteFile(alternate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", alternate)
	path, role, err := effectiveIndex(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if path != alternate {
		t.Fatalf("effective index = %q, want absolute override %q", path, alternate)
	}
	if role != IndexAlternateStandalone {
		t.Fatalf("effective index role = %q, want %q", role, IndexAlternateStandalone)
	}

	t.Setenv("GIT_INDEX_FILE", repo.IndexPath)
	path, role, err = effectiveIndex(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Clean(repo.IndexPath) {
		t.Fatalf("effective index = %q, want repository index %q", path, repo.IndexPath)
	}
	if role != IndexReal {
		t.Fatalf("effective index role = %q, want %q", role, IndexReal)
	}

	relative := "relative-index"
	t.Setenv("GIT_INDEX_FILE", relative)
	path, role, err = effectiveIndex(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(filepath.Clean(repo.Root), relative) {
		t.Fatalf("effective index = %q, want worktree-relative %q", path, filepath.Join(repo.Root, relative))
	}
	if role != IndexAlternateStandalone {
		t.Fatalf("effective index role = %q, want %q", role, IndexAlternateStandalone)
	}

	lockShaped := filepath.Join(t.TempDir(), "locked-index.lock")
	if err := os.WriteFile(lockShaped, []byte("held by Git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", lockShaped)
	if _, _, err := effectiveIndex(ctx, repo); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("lock-shaped effective index error = %v, want ErrRecoveryRequired", err)
	}
}

func TestEffectiveIndexPropagatesRealIndexFailures(t *testing.T) {
	t.Parallel()
	t.Run("canceled_context", func(t *testing.T) {
		_, repo := testRepo(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := effectiveIndex(ctx, repo); !errors.Is(err, context.Canceled) {
			t.Fatalf("effective index error = %v, want context.Canceled", err)
		}
	})

	t.Run("unresolvable_repository", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "missing")
		repo := gitx.Repository{
			Root:      missing,
			GitDir:    filepath.Join(missing, "git"),
			IndexPath: filepath.Join(missing, "index"),
		}
		if _, _, err := effectiveIndex(context.Background(), repo); err == nil {
			t.Fatal("effective index resolved a repository whose root does not exist")
		}
	})
}

func TestEntriesForReportsMissingAndMalformedIndexes(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	ctx := context.Background()

	missing := filepath.Join(t.TempDir(), "absent-index")
	empty := &Transaction{Repo: &repo, Root: root, IndexPath: missing}
	if list, err := empty.entriesFor(ctx, missing, []string{"a.txt"}); err != nil || list != nil {
		t.Fatalf("entriesFor(missing) = %#v, %v; want nil, nil", list, err)
	}
	if got, err := empty.allEntries(ctx, missing); err != nil || len(got) != 0 {
		t.Fatalf("allEntries(missing) = %#v, %v; want empty map", got, err)
	}
	if got, err := empty.indexOIDs(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("indexOIDs(empty) = %#v, %v; want empty map", got, err)
	}
	if got, err := empty.validateIndexedPaths(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("validateIndexedPaths(empty) = %#v, %v; want empty map", got, err)
	}
	if err := empty.validateIndexFlags(ctx, nil); err != nil {
		t.Fatalf("validateIndexFlags(empty) = %v, want nil", err)
	}

	corrupt := filepath.Join(t.TempDir(), "corrupt-index")
	if err := os.WriteFile(corrupt, []byte("not-a-git-index"), 0o600); err != nil {
		t.Fatal(err)
	}
	malformed := &Transaction{Repo: &repo, Root: root, IndexPath: corrupt}
	if _, err := malformed.entriesFor(ctx, corrupt, []string{"a.txt"}); err == nil {
		t.Fatal("entriesFor accepted a malformed effective index")
	}
	if _, err := malformed.allEntries(ctx, corrupt); err == nil {
		t.Fatal("allEntries accepted a malformed effective index")
	}
	if _, err := malformed.indexOIDs(ctx, []string{"a.txt"}); err == nil {
		t.Fatal("indexOIDs accepted a malformed effective index")
	}
	if _, err := malformed.validateIndexedPaths(ctx, []string{"a.txt"}); err == nil {
		t.Fatal("validateIndexedPaths accepted a malformed effective index")
	}
	if err := malformed.validateIndexFlags(ctx, []string{"a.txt"}); err == nil {
		t.Fatal("validateIndexFlags accepted a malformed effective index")
	}
}

func TestValidateIndexedPathsRejectsSoleUnmergedStage(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	writeTestFile(t, root, "conflict.txt", "base\n")
	stage(t, repo, "conflict.txt")
	runGit(t, repo, "commit", "-m", "base")

	oid := strings.TrimSpace(string(runGit(t, repo, "rev-parse", ":conflict.txt")))
	if oid == "" {
		t.Fatal("rev-parse returned no stage-0 object ID")
	}
	// --index-info documents removing the stage-0 entry first, then feeding the
	// higher-stage entry in the same input stream: mode SP sha1 SP stage TAB path.
	input := fmt.Sprintf("0 %s\tconflict.txt\n100644 %s 1\tconflict.txt\n", oid, oid)
	runGitInput(t, repo, input, "update-index", "--index-info")

	txn := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}
	if _, err := txn.validateIndexedPaths(context.Background(), []string{"conflict.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateIndexedPaths(sole stage 1) = %v, want ErrRecoveryRequired", err)
	}
}

func TestValidateIndexFlagsRejectsMissingAndFlaggedPaths(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	ctx := context.Background()
	writeTestFile(t, root, "a.txt", "base\n")
	stage(t, repo, "a.txt")
	txn := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}

	if err := txn.validateIndexFlags(ctx, []string{"a.txt"}); err != nil {
		t.Fatalf("validateIndexFlags(clean) = %v, want nil", err)
	}
	if err := txn.validateIndexFlags(ctx, []string{"absent.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateIndexFlags(missing) = %v, want ErrRecoveryRequired", err)
	}

	runGit(t, repo, "update-index", "--assume-unchanged", "--", "a.txt")
	if err := txn.validateIndexFlags(ctx, []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateIndexFlags(assume-unchanged) = %v, want ErrRecoveryRequired", err)
	}
	runGit(t, repo, "update-index", "--no-assume-unchanged", "--", "a.txt")
	runGit(t, repo, "update-index", "--skip-worktree", "--", "a.txt")
	if err := txn.validateIndexFlags(ctx, []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateIndexFlags(skip-worktree) = %v, want ErrRecoveryRequired", err)
	}
}

func TestEntriesForReportsStatFailures(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a non-directory path component as os.ErrNotExist")
	}
	root, repo := testRepo(t)
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(blocker, "index")
	txn := &Transaction{Repo: &repo, Root: root, IndexPath: blocked}
	if _, err := txn.entriesFor(context.Background(), blocked, nil); err == nil {
		t.Fatal("entriesFor accepted an index path below a regular file")
	}
	if _, err := txn.allEntries(context.Background(), blocked); err == nil {
		t.Fatal("allEntries accepted an index path below a regular file")
	}
}

func TestIndexStateReportsShapeAndLockFailures(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index-directory")
	if err := os.Mkdir(indexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	txn := &Transaction{IndexPath: indexDir}
	if err := txn.checkIndexState(); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("checkIndexState(directory) = %v, want ErrRecoveryRequired", err)
	}

	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a non-directory path component as os.ErrNotExist")
	}
	blocker := filepath.Join(dir, "regular-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(blocker, "index")
	if err := checkIndexFile(blocked); err == nil {
		t.Fatal("checkIndexFile ignored a stat failure below a regular file")
	}
	if err := checkIndexLock(blocked); err == nil {
		t.Fatal("checkIndexLock ignored a stat failure below a regular file")
	}
}

func TestValidateWorktreePathsAllowsMissingParent(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	txn := &Transaction{Repo: &repo, Root: root}
	if err := txn.validateWorktreePaths([]string{"missing-dir/file.txt"}); err != nil {
		t.Fatalf("validateWorktreePaths(missing parent) = %v, want nil", err)
	}
}

func TestValidateWorktreePathsReportsUnresolvableRoot(t *testing.T) {
	t.Parallel()
	txn := &Transaction{Root: filepath.Join(t.TempDir(), "removed-root")}
	if err := txn.validateWorktreePaths([]string{"a.txt"}); err == nil {
		t.Fatal("validateWorktreePaths accepted a transaction root that no longer resolves")
	}
}

func TestValidateWorktreePathsReportsWorktreeStatFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a non-directory path component as os.ErrNotExist")
	}
	root := filepath.Join(t.TempDir(), "root-file")
	if err := os.WriteFile(root, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	txn := &Transaction{Root: root}
	if err := txn.validateWorktreePaths([]string{"a.txt"}); err == nil {
		t.Fatal("validateWorktreePaths ignored a worktree stat failure below a regular file")
	}
}

func TestValidateWorktreePathsRejectsWorktreeTypeChanges(t *testing.T) {
	t.Parallel()
	t.Run("symlink", func(t *testing.T) {
		requireSymlinks(t)
		root, repo := testRepo(t)
		writeTestFile(t, root, "file.txt", "content\n")
		stage(t, repo, "file.txt")
		if err := os.Remove(filepath.Join(root, "file.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target", filepath.Join(root, "file.txt")); err != nil {
			t.Fatal(err)
		}
		txn := &Transaction{Repo: &repo, Root: root}
		if err := txn.validateWorktreePaths([]string{"file.txt"}); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("validateWorktreePaths(symlink) = %v, want ErrRecoveryRequired", err)
		}
	})

	t.Run("directory", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "file.txt", "content\n")
		stage(t, repo, "file.txt")
		if err := os.Remove(filepath.Join(root, "file.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(root, "file.txt"), 0o755); err != nil {
			t.Fatal(err)
		}
		txn := &Transaction{Repo: &repo, Root: root}
		if err := txn.validateWorktreePaths([]string{"file.txt"}); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("validateWorktreePaths(directory) = %v, want ErrRecoveryRequired", err)
		}
	})
}

func TestHashFileTreatsMissingAsEmptyAndReportsReadFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent")
	if got, err := hashFile(missing); err != nil || got != sha256Hex(nil) {
		t.Fatalf("hashFile(missing) = %q, %v; want the empty-index hash", got, err)
	}
	if hash, exists, err := hashFileIfExists(missing); err != nil || exists || hash != "" {
		t.Fatalf("hashFileIfExists(missing) = %q, %v, %v; want absent", hash, exists, err)
	}
	if _, err := hashFile(dir); err == nil {
		t.Fatal("hashFile accepted a directory")
	}
	if _, _, err := hashFileIfExists(dir); err == nil {
		t.Fatal("hashFileIfExists accepted a directory")
	}
}

func TestUnmergedIndexEntriesFailClosed(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	ctx := context.Background()
	writeTestFile(t, root, "conflict.txt", "base\n")
	stage(t, repo, "conflict.txt")
	runGit(t, repo, "commit", "-m", "base")

	branch := strings.TrimSpace(string(runGit(t, repo, "branch", "--show-current")))
	runGit(t, repo, "checkout", "-b", "other")
	writeTestFile(t, root, "conflict.txt", "other\n")
	stage(t, repo, "conflict.txt")
	runGit(t, repo, "commit", "-m", "other")
	runGit(t, repo, "checkout", branch)
	writeTestFile(t, root, "conflict.txt", "current\n")
	stage(t, repo, "conflict.txt")
	runGit(t, repo, "commit", "-m", "current")
	if _, err := repo.Run(ctx, "merge", "other"); err == nil {
		t.Fatal("merge did not leave the fixture unmerged")
	}

	txn := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}
	if _, err := txn.validateIndexedPaths(ctx, []string{"conflict.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateIndexedPaths(unmerged) = %v, want ErrRecoveryRequired", err)
	}
	if _, err := txn.allEntries(ctx, repo.IndexPath); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("allEntries(unmerged) = %v, want ErrRecoveryRequired", err)
	}
	if _, err := txn.indexOIDs(ctx, []string{"conflict.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("indexOIDs(unmerged) = %v, want ErrRecoveryRequired", err)
	}
}

func TestEqualMapsDetectsMismatches(t *testing.T) {
	t.Parallel()
	if equalMaps(map[string]string{"a": "1"}, map[string]string{"a": "1", "b": "2"}) {
		t.Fatal("equalMaps ignored a length mismatch")
	}
	if equalMaps(map[string]string{"a": "1"}, map[string]string{"a": "2"}) {
		t.Fatal("equalMaps ignored a value mismatch")
	}
	if !equalMaps(map[string]string{"a": "1"}, map[string]string{"a": "1"}) {
		t.Fatal("equalMaps rejected identical maps")
	}
}

func TestWriteFileAtomicReportsParentAndTargetFailures(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentFile := filepath.Join(dir, "parent")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(parentFile, "journal.json"), []byte("{}\n")); err == nil {
		t.Fatal("writeFileAtomic accepted a journal parent below a regular file")
	}

	targetDir := filepath.Join(t.TempDir(), "journal.json")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(targetDir, []byte("{}\n")); err == nil {
		t.Fatal("writeFileAtomic renamed a journal over an existing directory")
	}
}

func TestWriteFileAtomicReportsTempCreateFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	probe, err := os.CreateTemp(dir, "probe-*")
	if err == nil {
		name := probe.Name()
		_ = probe.Close()
		_ = os.Remove(name)
		t.Skip("current user can create files in a directory without write permission")
	}
	path := filepath.Join(dir, "journal.json")
	if err := writeFileAtomic(path, []byte("{}\n")); err == nil {
		t.Fatal("writeFileAtomic accepted an unwritable journal directory")
	}
}

func TestPersistJournalRejectsUnrepresentableTime(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "journal.json")
	journal := Journal{
		SchemaVersion: JournalSchemaVersion,
		ID:            "time-boundary",
		Phase:         PhasePrepared,
		StartedAt:     time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := persistJournal(path, journal); err == nil {
		t.Fatal("persistJournal accepted a timestamp outside RFC 3339")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("persistJournal wrote %q before marshaling failed", path)
	}
}

func TestSyncDirReportsMissingDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	if err := syncDir(missing); err == nil {
		t.Fatal("syncDir accepted a missing directory")
	}
	if err := syncDirIfExists(missing); err != nil {
		t.Fatalf("syncDirIfExists(missing) = %v, want nil", err)
	}

	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a non-directory path component as os.ErrNotExist")
	}
	blocker := filepath.Join(dir, "regular-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syncDirIfExists(filepath.Join(blocker, "child")); err == nil {
		t.Fatal("syncDirIfExists ignored a stat failure below a regular file")
	}
}

func TestReadJournalReportsMissingFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing-journal.json")
	if _, err := readJournal(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readJournal(missing) = %v, want os.ErrNotExist", err)
	}
}

func TestGitPathReportsGitFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	repo := gitx.Repository{
		Root:      missing,
		GitDir:    filepath.Join(missing, "git"),
		IndexPath: filepath.Join(missing, "index"),
	}
	if _, err := gitPath(context.Background(), repo, "outgit/run-on-staged/journal.json"); err == nil {
		t.Fatal("gitPath resolved metadata for a repository whose root does not exist")
	}
}
