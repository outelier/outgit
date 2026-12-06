package txn

// Deterministic, skip-free coverage for metadata, index, pipe, journal, and
// post-commit failure branches that previously depended on POSIX-only
// permissions or symlink privileges. Every fault is produced portably: an
// invalid path component, a regular file where a directory is required, a
// caller-supplied failing stat/create seam, or real Git index entries.

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidatePhysicalDirectoriesReportsInspectFailure(t *testing.T) {
	t.Parallel()
	err := validatePhysicalDirectories(t.TempDir(), "\x00")
	if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "inspect directory") {
		t.Fatalf("validatePhysicalDirectories(invalid entry) = %v, want an inspect refusal", err)
	}
}

func TestValidateDirectoryModeRefusesLinkAndIrregular(t *testing.T) {
	t.Parallel()
	for _, mode := range []os.FileMode{os.ModeSymlink, os.ModeIrregular} {
		err := validateDirectoryMode("entry", mode)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "symlink, junction, or reparse point") {
			t.Fatalf("validateDirectoryMode(%v) = %v, want a reparse refusal", mode, err)
		}
	}
	if err := validateDirectoryMode("entry", os.ModeDir|0o700); err != nil {
		t.Fatalf("validateDirectoryMode(directory) = %v, want nil", err)
	}
}

func TestValidateIndexMode(t *testing.T) {
	t.Parallel()
	if err := validateIndexMode("index", os.ModeSymlink); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateIndexMode(symlink) = %v, want recovery required", err)
	}
	if err := validateIndexMode("index", os.ModeDir); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateIndexMode(directory) = %v, want recovery required", err)
	}
	if err := validateIndexMode("index", 0); err != nil {
		t.Fatalf("validateIndexMode(regular) = %v, want nil", err)
	}
}

func TestValidateWorktreeMode(t *testing.T) {
	t.Parallel()
	if err := validateWorktreeMode("path", os.ModeSymlink); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateWorktreeMode(symlink) = %v, want recovery required", err)
	}
	if err := validateWorktreeMode("path", os.ModeDir); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateWorktreeMode(directory) = %v, want recovery required", err)
	}
	if err := validateWorktreeMode("path", 0); err != nil {
		t.Fatalf("validateWorktreeMode(regular) = %v, want nil", err)
	}
}

func TestIndexInspectionReportsNonMissingStatFailures(t *testing.T) {
	t.Parallel()
	invalid := "\x00"
	if err := checkIndexFile(invalid); err == nil || errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("checkIndexFile(invalid path) = %v, want a plain stat failure", err)
	}
	if err := checkIndexLock(invalid); err == nil || errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("checkIndexLock(invalid path) = %v, want a plain stat failure", err)
	}
}

func TestEntryReadersReportNonMissingStatFailures(t *testing.T) {
	t.Parallel()
	tx := &Transaction{}
	if _, err := tx.entriesFor(t.Context(), "\x00", nil); err == nil {
		t.Fatal("entriesFor accepted an invalid index path")
	}
	if _, err := tx.allEntries(t.Context(), "\x00"); err == nil {
		t.Fatal("allEntries accepted an invalid index path")
	}
}

func TestValidateIndexedPathsRejectsGitlinkMode(t *testing.T) {
	t.Parallel()
	root, repo := testRepo(t)
	indexPath := filepath.Join(t.TempDir(), "index")
	record := "160000," + strings.Repeat("1", 40) + ",gitlink"
	runGitIndex(t, repo, indexPath, "update-index", "--add", "--cacheinfo", record)

	tx := &Transaction{Repo: &repo, Root: root, IndexPath: indexPath}
	_, err := tx.validateIndexedPaths(t.Context(), []string{"gitlink"})
	if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "unsupported index mode") {
		t.Fatalf("validateIndexedPaths(gitlink) = %v, want an unsupported mode refusal", err)
	}
}

func TestValidateWorktreePathsRefusesRedirectedParentWithoutSymlink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "blocked"), []byte("not a directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tx := &Transaction{Root: root}
	err := tx.validateWorktreePaths([]string{"blocked/a.txt"})
	if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("validateWorktreePaths(blocked parent) = %v, want a directory refusal", err)
	}
}

func TestValidateWorktreePathsReportsNonMissingStatFailures(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	tx := &Transaction{Root: root}
	err := tx.validateWorktreePaths([]string{"dir/\x00"})
	if err == nil || errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("validateWorktreePaths(invalid leaf) = %v, want a plain stat failure", err)
	}
}

func TestIndexUpdatePipesReportSetupFailures(t *testing.T) {
	t.Parallel()
	if _, _, err := indexUpdatePipes(&exec.Cmd{Stdin: strings.NewReader("")}); err == nil {
		t.Fatal("indexUpdatePipes accepted a command with stdin already set")
	}
	input, trace, err := indexUpdatePipes(&exec.Cmd{Stderr: io.Discard})
	if err == nil {
		t.Fatal("indexUpdatePipes accepted a command with stderr already set")
	}
	if input != nil || trace != nil {
		t.Fatal("indexUpdatePipes returned a pipe after a setup failure")
	}
}

func TestCheckTemporaryCommitIndexReportsNonregularIndex(t *testing.T) {
	_, repo := testRepo(t)
	path := filepath.Join(repo.GitDir, "next-index-1.lock")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "1")
	t.Setenv("GIT_INDEX_FILE", path)

	err := CheckTemporaryCommitIndex(repo)
	if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("CheckTemporaryCommitIndex(directory index) = %v, want a regular-file refusal", err)
	}
}

func TestWriteFileAtomicWithReportsCreateFailure(t *testing.T) {
	t.Parallel()
	injected := errors.New("injected temporary-file failure")
	err := writeFileAtomicWith(filepath.Join(t.TempDir(), "journal.json"), []byte("{}\n"),
		func(string, string) (*os.File, error) { return nil, injected })
	if !errors.Is(err, injected) {
		t.Fatalf("writeFileAtomicWith(create failure) = %v, want %v", err, injected)
	}
}

func TestSyncDirIfExistsReportsStatFailure(t *testing.T) {
	t.Parallel()
	err := syncDirIfExists(filepath.Join(t.TempDir(), "\x00"))
	if err == nil || errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("syncDirIfExists(invalid path) = %v, want a plain stat failure", err)
	}
}

func TestPostCommitReportsDestinationRecordFailure(t *testing.T) {
	// Sequential: it replaces the package journal writer to prove the failure
	// path without relying on an unwritable directory.
	f := newPostCommitFixture(t)
	injected := errors.New("injected journal write failure")
	original := writePostCommitJournal
	writePostCommitJournal = func(string, Journal) error { return injected }
	t.Cleanup(func() { writePostCommitJournal = original })

	index := fileBytes(t, f.Destination)
	err := PostCommit(t.Context(), f.Repo, f.Destination, postCommitAllow)
	requirePostCommitError(t, err, "record post-commit destination")
	if got := fileBytes(t, f.Destination); !bytes.Equal(got, index) {
		t.Fatal("destination index changed after a journal write refusal")
	}
}

func TestRequireRegularJournalReportsStatFailure(t *testing.T) {
	t.Parallel()
	err := requireRegularJournal("journal.json", nil, errors.New("injected inspect failure"))
	if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "cannot inspect regular journal") {
		t.Fatalf("requireRegularJournal(stat failure) = %v, want an inspect refusal", err)
	}
}

func TestPostCommitRefusesNonDirectoryMetadataPortably(t *testing.T) {
	t.Parallel()
	t.Run("outgit_regular_file", func(t *testing.T) {
		f := newPostCommitFixture(t)
		outgit := filepath.Join(f.Repo.GitDir, "outgit")
		if err := os.RemoveAll(outgit); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outgit, []byte("not a directory\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := PostCommit(t.Context(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "is not a directory")
	})

	t.Run("txn_regular_file", func(t *testing.T) {
		f := newPostCommitFixture(t)
		if err := os.Remove(f.JournalPath); err != nil {
			t.Fatal(err)
		}
		txnRoot := filepath.Join(filepath.Dir(f.JournalPath), "txn")
		if err := os.RemoveAll(txnRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(txnRoot, []byte("not a directory\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := PostCommit(t.Context(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "is not a directory")
	})

	t.Run("transaction_regular_file", func(t *testing.T) {
		f := newPostCommitFixture(t)
		txnDir := filepath.Join(filepath.Dir(f.JournalPath), "txn", f.Journal.ID)
		if err := os.RemoveAll(txnDir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(txnDir, []byte("not a directory\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := PostCommit(t.Context(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "is not a directory")
	})
}
