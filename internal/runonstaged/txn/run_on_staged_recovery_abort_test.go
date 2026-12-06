package txn

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

func verifiedAbortFixture(t *testing.T) (gitx.Repository, *Transaction, Journal) {
	t.Helper()
	root, repo := testRepo(t)
	paths := []string{"a.txt", "b.txt"}
	for _, path := range paths {
		writeTestFile(t, root, path, "base\n")
	}
	stage(t, repo, paths...)
	runGit(t, repo, "commit", "-m", "base")
	for _, path := range paths {
		writeTestFile(t, root, path, "original\n")
	}
	stage(t, repo, paths...)
	temp := filepath.Join(repo.GitDir, "next-index-8239.lock")
	if err := os.WriteFile(temp, fileBytes(t, repo.IndexPath), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", temp)
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "1")
	tx, err := Begin(t.Context(), repo, "just-aborted")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(t.Context(), paths); err != nil {
		t.Fatal(err)
	}
	if err := tx.IsolateUnstaged(t.Context(), paths); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		writeTestFile(t, root, path, "formatted\n")
	}
	for _, step := range []func() error{
		func() error { return tx.ObserveTasks(t.Context()) },
		func() error { return tx.Restage(t.Context(), paths) },
		func() error { return tx.RestoreUnstaged(t.Context()) },
		func() error { return tx.Verify(t.Context(), paths) },
		func() error { return tx.Commit(t.Context()) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GIT_INDEX_FILE", repo.IndexPath)
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "")
	if err := os.Remove(temp); err != nil {
		t.Fatal(err)
	}
	return repo, tx, mustReadJournal(t, tx.journalPath)
}

func TestRecoverAbortedCommitRefusesUnprovenState(t *testing.T) {
	cases := []string{"git_active", "git_writer_active", "foreign_worktree", "bad_handoff", "missing_verified", "wrong_index", "bad_tree", "no_paths", "invalid_paths", "unsorted_paths", "corrupt_backup", "missing_blob", "missing_permission", "missing_verified_oid", "missing_verified_permission", "foreign_mode", "path_is_directory", "cannot_hash"}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			repo, tx, j := verifiedAbortFixture(t)
			var obstruction string
			switch name {
			case "git_active":
				obstruction = tx.IndexPath
			case "git_writer_active":
				obstruction = tx.IndexPath + ".lock"
			case "foreign_worktree":
				writeTestFile(t, tx.Root, "b.txt", "foreign user edit\n")
			case "bad_handoff":
				j.ParentPrepared = false
			case "missing_verified":
				j.Verified = nil
			case "wrong_index":
				j.Verified.IndexPath = repo.IndexPath
			case "bad_tree":
				j.CommitTree = "invalid"
			case "no_paths":
				j.Files = nil
			case "invalid_paths":
				j.Files = []string{"../a.txt"}
			case "unsorted_paths":
				j.Files = []string{"b.txt", "a.txt"}
			case "corrupt_backup":
				j.Original.IndexSHA256 = strings.Repeat("0", 64)
			case "missing_blob":
				j.Original.Worktree["a.txt"] = strings.Repeat("0", 40)
			case "missing_permission":
				delete(j.Original.Perms, "a.txt")
			case "missing_verified_oid":
				delete(j.Verified.Worktree, "a.txt")
			case "missing_verified_permission":
				delete(j.Verified.Perms, "a.txt")
			case "foreign_mode":
				j.Original.Worktree["a.txt"] = j.Verified.Worktree["a.txt"]
				j.Original.Perms["a.txt"] = "777"
				j.Verified.Perms["a.txt"] = "777"
			case "path_is_directory":
				path := filepath.Join(tx.Root, "b.txt")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "cannot_hash":
				installFakeGit(t, "fail", fakeGitCommand("hash-object", "--no-filters"), nil)
			}
			if obstruction != "" {
				if err := os.WriteFile(obstruction, []byte("Git owns this"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := persistJournal(tx.journalPath, j); err != nil {
				t.Fatal(err)
			}
			beforeJournal, beforeIndex := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
			for _, dry := range []bool{true, false} {
				got, err := Recover(t.Context(), repo, dry)
				requireRecovery(t, err, "")
				if got.State != "required" || !bytes.Equal(fileBytes(t, tx.journalPath), beforeJournal) ||
					!bytes.Equal(fileBytes(t, repo.IndexPath), beforeIndex) || readTestFile(t, tx.Root, "a.txt") != "formatted\n" {
					t.Fatalf("refusal changed recovery evidence, index or matched worktree: %+v", got)
				}
			}
			if obstruction != "" && string(fileBytes(t, obstruction)) != "Git owns this" {
				t.Fatal("recovery changed Git's temporary files")
			}
		})
	}
}

func TestRecoverAbortedCommitRetainsEvidenceOnRestoreFailures(t *testing.T) {
	for _, name := range []string{"first_ref_check", "second_ref_check", "object_removed_before_restore", "final_worktree_check", "final_ref_check", "journal_sync"} {
		t.Run(name, func(t *testing.T) {
			repo, tx, _ := verifiedAbortFixture(t)
			refProbe := fakeGitCommand("rev-parse", "--verify", "HEAD^{commit}")
			wantBytes := "formatted\n"
			switch name {
			case "first_ref_check":
				fakeGitAt(t, "bogus-at", refProbe, 1, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
			case "second_ref_check":
				fakeGitAt(t, "bogus-at", refProbe, 2, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
			case "object_removed_before_restore":
				fakeGitAt(t, "fail-at", fakeGitCommand("cat-file", "-e"), 3, nil)
			case "final_worktree_check":
				fakeGitAt(t, "bogus-at", fakeGitCommand("hash-object", "--no-filters", "--", "a.txt"), 2, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
				wantBytes = "original\n"
			case "final_ref_check":
				fakeGitAt(t, "bogus-at", refProbe, 3, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
				wantBytes = "original\n"
			case "journal_sync":
				dir := filepath.Dir(tx.journalPath)
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				if probe, err := os.CreateTemp(dir, "write-probe-"); err == nil {
					_ = probe.Close()
					_ = os.Remove(probe.Name())
					t.Skip("the runtime does not enforce directory write permissions")
				}
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				fakeGitAt(t, "chmod-at", refProbe, 3, map[string]string{fakeGitChmodEnv: "0500", fakeGitChmodPathEnv: dir})
				wantBytes = "original\n"
			}
			beforeJournal, beforeIndex := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
			got, err := Recover(t.Context(), repo, false)
			requireRecovery(t, err, "")
			if got.State != "required" || !bytes.Equal(fileBytes(t, tx.journalPath), beforeJournal) ||
				!bytes.Equal(fileBytes(t, repo.IndexPath), beforeIndex) || readTestFile(t, tx.Root, "a.txt") != wantBytes {
				t.Fatalf("unexpected state after recovery fault: %+v, %v", got, err)
			}
		})
	}
}

func TestRecoverResumesPartlyRestoredAbortedCommit(t *testing.T) {
	repo, tx, _ := verifiedAbortFixture(t)
	writeTestFile(t, tx.Root, "a.txt", "original\n")
	before := fileBytes(t, repo.IndexPath)
	result, err := Recover(t.Context(), repo, false)
	if err != nil || result.State != "restored" || readTestFile(t, tx.Root, "a.txt") != "original\n" ||
		readTestFile(t, tx.Root, "b.txt") != "original\n" || !bytes.Equal(fileBytes(t, repo.IndexPath), before) {
		t.Fatalf("resumed recovery: %+v, %v", result, err)
	}
}
