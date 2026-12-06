package txn

// Guard coverage for the post-commit companion entry points that G3.1 leaves
// unexercised: PostCommit, openJournalTransaction, admitJournal, and
// verifyPostCommitHead. Every case runs against the disposable real-Git
// path-limited-commit fixture in run_on_staged_post_commit_test.go; no live
// repository, hook, staging area, or journal outside t.TempDir is touched. A
// refusal must leave the fixture's destination index and journal byte-identical.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPostCommitJournalProbeFailures(t *testing.T) {
	for _, step := range []string{"resolved_root", "stranded", "unreadable_journal", "unwritable_destination_record"} {
		t.Run(step, func(t *testing.T) {
			f := newPostCommitFixture(t)
			root := filepath.Dir(f.JournalPath)
			authorize := postCommitAllow
			switch step {
			case "resolved_root":
				installFakeGit(t, "path", fakeGitCommand("--git-path", "outgit/run-on-staged"), map[string]string{fakeGitPathOutputEnv: t.TempDir()})
			case "stranded":
				if err := os.Remove(f.JournalPath); err != nil {
					t.Fatal(err)
				}
			case "unreadable_journal":
				if err := os.Chmod(root, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
				if _, err := os.Lstat(f.JournalPath); !os.IsPermission(err) {
					t.Skip("the runtime does not enforce directory search permissions")
				}
			case "unwritable_destination_record":
				authorize = func() error {
					if err := os.Chmod(root, 0o500); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
					file, err := os.CreateTemp(root, "writable-probe-")
					if err == nil {
						_ = file.Close()
						_ = os.Remove(file.Name())
						t.Skip("the runtime does not enforce directory write permissions")
					}
					return nil
				}
			}
			before := fileBytes(t, f.Destination)
			err := PostCommit(t.Context(), f.Repo, f.Destination, authorize)
			if !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("%s returned %v, want recovery required", step, err)
			}
			if !bytes.Equal(before, fileBytes(t, f.Destination)) {
				t.Fatal("post-commit inspection failure changed the destination")
			}
		})
	}
}

func TestPostCommitRefusesGitRefCommandFailures(t *testing.T) {
	for _, probe := range []struct {
		name  string
		match fakeGitMatcher
		call  int
	}{
		{"branch", fakeGitCommand("symbolic-ref", "--quiet", "--short", "HEAD"), 1},
		{"tree", fakeGitCommand("show", "-s", "--format=%T%n%P"), 1},
		{"children", fakeGitCommand("show", "-s", "--format=%P"), 1},
		{"reconcile", fakeGitCommand("symbolic-ref", "--quiet", "--short", "HEAD"), 2},
	} {
		t.Run(probe.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			if probe.name == "children" {
				amend := strings.TrimSpace(string(runGit(t, f.Repo, "commit-tree", f.Tree, "-m", "amend")))
				runGit(t, f.Repo, "update-ref", "refs/heads/"+f.Branch, amend, f.Commit)
			}
			if probe.name == "branch" {
				installFakeGit(t, "exit", probe.match, map[string]string{fakeGitExitEnv: "128"})
			} else {
				fakeGitAt(t, "fail-at", probe.match, probe.call, nil)
			}
			before := fileBytes(t, f.Destination)
			if err := PostCommit(t.Context(), f.Repo, f.Destination, postCommitAllow); !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("%s returned %v, want recovery required", probe.name, err)
			}
			if !bytes.Equal(before, fileBytes(t, f.Destination)) {
				t.Fatal("Git probe failure changed the destination")
			}
		})
	}
}

func mutatePostCommitGuardJournal(t *testing.T, f postCommitFixture, mutate func(*Journal)) {
	t.Helper()
	journal := mustReadJournal(t, f.JournalPath)
	mutate(&journal)
	if err := persistJournal(f.JournalPath, journal); err != nil {
		t.Fatal(err)
	}
}

func writePostCommitGuardJournal(t *testing.T, f postCommitFixture, data []byte) {
	t.Helper()
	if err := os.WriteFile(f.JournalPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// requirePostCommitGuardPreserved asserts a refusal wrote neither the exported
// destination index nor the journal, and left the transaction backup in place.
func requirePostCommitGuardPreserved(t *testing.T, f postCommitFixture, index, journal []byte) {
	t.Helper()
	if got := fileBytes(t, f.Destination); !bytes.Equal(got, index) {
		t.Fatal("destination index changed after a refusal")
	}
	if got := fileBytes(t, f.JournalPath); !bytes.Equal(got, journal) {
		t.Fatal("journal changed after a refusal")
	}
	requirePostCommitJournalPresent(t, f)
}

func TestPostCommitGuardAuthorizeRefusal(t *testing.T) {
	t.Parallel()
	f := newPostCommitFixture(t)
	index := fileBytes(t, f.Destination)
	journal := fileBytes(t, f.JournalPath)

	denied := errors.New("authorization denied")
	err := PostCommit(context.Background(), f.Repo, ".git/index", func() error { return denied })
	requirePostCommitError(t, err, "authorization denied", "preserved journal")

	requirePostCommitGuardPreserved(t, f, index, journal)
	if recorded := mustReadJournal(t, f.JournalPath).PostCommitIndex; recorded != "" {
		t.Fatalf("refused authorization recorded PostCommitIndex = %q, want none", recorded)
	}
}

func TestPostCommitGuardRejectsUnreadableJournal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		write    func(t *testing.T, f postCommitFixture)
		fragment string
	}{
		{
			name: "invalid_json",
			write: func(t *testing.T, f postCommitFixture) {
				writePostCommitGuardJournal(t, f, []byte(`{"schema_version":`))
			},
			fragment: "read post-commit journal",
		},
		{
			name: "unsupported_schema",
			write: func(t *testing.T, f postCommitFixture) {
				mutatePostCommitGuardJournal(t, f, func(j *Journal) { j.SchemaVersion = JournalSchemaVersion + 1 })
			},
			fragment: "unsupported journal schema",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			tc.write(t, f)
			index := fileBytes(t, f.Destination)
			journal := fileBytes(t, f.JournalPath)

			err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
			requirePostCommitError(t, err, tc.fragment)

			requirePostCommitGuardPreserved(t, f, index, journal)
		})
	}
}

func TestPostCommitGuardRejectsMismatchedJournalIdentity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		mutate   func(*Journal)
		fragment string
	}{
		{
			name:     "invalid_id",
			mutate:   func(j *Journal) { j.ID = "bad id" },
			fragment: "invalid journal transaction ID",
		},
		{
			name:     "transaction_dir_mismatch",
			mutate:   func(j *Journal) { j.Dir = filepath.Join(j.Root, "elsewhere") },
			fragment: "journal paths do not identify this worktree",
		},
		{
			name:     "worktree_root_mismatch",
			mutate:   func(j *Journal) { j.Root = filepath.Join(j.Root, "other-worktree") },
			fragment: "journal paths do not identify this worktree",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			mutatePostCommitGuardJournal(t, f, tc.mutate)
			index := fileBytes(t, f.Destination)
			journal := fileBytes(t, f.JournalPath)

			err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
			requirePostCommitError(t, err, tc.fragment)

			requirePostCommitGuardPreserved(t, f, index, journal)
		})
	}

	t.Run("symlinked_transaction_dir", func(t *testing.T) {
		requireSymlinks(t)
		f := newPostCommitFixture(t)
		runRoot := filepath.Dir(f.JournalPath)
		txnRoot := filepath.Join(runRoot, "txn")
		realTxnRoot := filepath.Join(t.TempDir(), "txn-real")
		if err := os.Rename(txnRoot, realTxnRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTxnRoot, txnRoot); err != nil {
			t.Fatal(err)
		}
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "symlink")

		requirePostCommitGuardPreserved(t, f, index, journal)
	})
}

func TestPostCommitGuardRejectsWrongJournalPhase(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(*Journal)
	}{
		{
			name:   "phase_not_awaiting",
			mutate: func(j *Journal) { j.Phase = PhaseCommitted },
		},
		{
			name:   "parent_not_prepared",
			mutate: func(j *Journal) { j.ParentPrepared = false },
		},
		{
			name:   "index_role_not_temporary",
			mutate: func(j *Journal) { j.IndexRole = IndexReal },
		},
		{
			name:   "original_index_not_temporary",
			mutate: func(j *Journal) { j.Original.IndexPath = j.Verified.IndexPath },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			mutatePostCommitGuardJournal(t, f, tc.mutate)
			index := fileBytes(t, f.Destination)
			journal := fileBytes(t, f.JournalPath)

			err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
			requirePostCommitError(t, err, "not a verified path-limited handoff")

			requirePostCommitGuardPreserved(t, f, index, journal)
		})
	}
}

func TestPostCommitGuardRecordedDestination(t *testing.T) {
	t.Parallel()
	t.Run("same_location_resumes_and_completes", func(t *testing.T) {
		f := newPostCommitFixture(t)
		mutatePostCommitGuardJournal(t, f, func(j *Journal) { j.PostCommitIndex = f.Destination })

		if err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow); err != nil {
			t.Fatal(err)
		}
		requirePostCommitJournalRemoved(t, f)
		if content := indexContent(t, f.Repo, postCommitPath); content != postCommitFormatted {
			t.Fatalf("destination a.txt = %q, want the formatted HEAD bytes", content)
		}
	})

	t.Run("recorded_head_resumes_and_completes", func(t *testing.T) {
		f := newPostCommitFixture(t)
		mutatePostCommitGuardJournal(t, f, func(j *Journal) {
			j.PostCommitIndex = f.Destination
			j.PostCommitHead = f.Commit
		})

		if err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow); err != nil {
			t.Fatal(err)
		}
		requirePostCommitJournalRemoved(t, f)
		if oid := indexOID(t, f.Repo, postCommitPath); oid != f.Formatted {
			t.Fatalf("destination a.txt OID = %q, want %q", oid, f.Formatted)
		}
	})

	t.Run("different_location_refused", func(t *testing.T) {
		f := newPostCommitFixture(t)
		mutatePostCommitGuardJournal(t, f, func(j *Journal) {
			j.PostCommitIndex = filepath.Join(t.TempDir(), "recorded-index")
		})
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "differs from recorded destination")

		requirePostCommitGuardPreserved(t, f, index, journal)
	})

	t.Run("different_directory_refused", func(t *testing.T) {
		f := newPostCommitFixture(t)
		mutatePostCommitGuardJournal(t, f, func(j *Journal) {
			j.PostCommitIndex = filepath.Join(t.TempDir(), filepath.Base(f.Destination))
		})
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "differs from recorded destination")

		requirePostCommitGuardPreserved(t, f, index, journal)
	})
}

func TestOpenJournalTransactionGuardMetadataLayout(t *testing.T) {
	t.Parallel()
	t.Run("escaped_outgit_symlink", func(t *testing.T) {
		requireSymlinks(t)
		f := newPostCommitFixture(t)
		outgit := filepath.Join(f.Repo.GitDir, "outgit")
		realOutgit := filepath.Join(t.TempDir(), "outgit-real")
		if err := os.Rename(outgit, realOutgit); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realOutgit, outgit); err != nil {
			t.Fatal(err)
		}
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "symlink")

		requirePostCommitGuardPreserved(t, f, index, journal)
	})

	t.Run("git_path_failure", func(t *testing.T) {
		f := newPostCommitFixture(t)
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)
		broken := f.Repo
		broken.GitDir = t.TempDir() // exists, but is not a Git directory

		err := PostCommit(context.Background(), broken, ".git/index", postCommitAllow)
		if err == nil || !strings.Contains(err.Error(), "not a git repository") {
			t.Fatalf("PostCommit error = %v, want a Git path resolution failure", err)
		}

		requirePostCommitGuardPreserved(t, f, index, journal)
	})
}

func TestOpenJournalTransactionGuardJournalShape(t *testing.T) {
	t.Parallel()
	t.Run("journal_not_regular", func(t *testing.T) {
		f := newPostCommitFixture(t)
		realJournal := f.JournalPath + ".real"
		if err := os.Rename(f.JournalPath, realJournal); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(f.JournalPath, 0o755); err != nil {
			t.Fatal(err)
		}
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, realJournal)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "cannot inspect regular journal")

		if got := fileBytes(t, f.Destination); !bytes.Equal(got, index) {
			t.Fatal("destination index changed after refusing a non-regular journal")
		}
		if got := fileBytes(t, realJournal); !bytes.Equal(got, journal) {
			t.Fatal("preserved journal bytes changed after refusing a non-regular journal")
		}
		if info, statErr := os.Stat(f.JournalPath); statErr != nil || !info.IsDir() {
			t.Fatalf("journal directory was replaced: %v", statErr)
		}
	})

	t.Run("lock_path_is_directory", func(t *testing.T) {
		f := newPostCommitFixture(t)
		lockPath := filepath.Join(filepath.Dir(f.JournalPath), "lock")
		if err := os.Mkdir(lockPath, 0o755); err != nil {
			t.Fatal(err)
		}
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "acquire transaction lease")

		requirePostCommitGuardPreserved(t, f, index, journal)
		if info, statErr := os.Stat(lockPath); statErr != nil || !info.IsDir() {
			t.Fatalf("lock directory was replaced: %v", statErr)
		}
	})
}

func TestVerifyPostCommitHeadGuardNewHead(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		prepare  func(t *testing.T, f postCommitFixture)
		fragment string
	}{
		{
			name: "unborn_head",
			prepare: func(t *testing.T, f postCommitFixture) {
				runGit(t, f.Repo, "update-ref", "-d", "refs/heads/"+f.Branch)
			},
			fragment: "cannot verify a new HEAD",
		},
		{
			name: "head_resolution_failure",
			prepare: func(t *testing.T, f postCommitFixture) {
				head := filepath.Join(f.Repo.GitDir, "HEAD")
				if err := os.WriteFile(head, []byte(strings.Repeat("a", 40)+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			fragment: "cannot verify a new HEAD",
		},
		{
			name: "head_unchanged",
			prepare: func(t *testing.T, f postCommitFixture) {
				runGit(t, f.Repo, "update-ref", "refs/heads/"+f.Branch, f.ParentHead, f.Commit)
			},
			fragment: "cannot verify a new HEAD",
		},
		{
			name: "branch_changed",
			prepare: func(t *testing.T, f postCommitFixture) {
				head := filepath.Join(f.Repo.GitDir, "HEAD")
				if err := os.WriteFile(head, []byte(f.Commit+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			fragment: "branch differs from the recorded branch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			tc.prepare(t, f)
			index := fileBytes(t, f.Destination)
			journal := fileBytes(t, f.JournalPath)

			err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
			requirePostCommitError(t, err, tc.fragment)

			requirePostCommitGuardPreserved(t, f, index, journal)
		})
	}
}

func TestVerifyPostCommitHeadGuardRecordedAndTree(t *testing.T) {
	t.Parallel()
	t.Run("recorded_head_changed", func(t *testing.T) {
		f := newPostCommitFixture(t)
		mutatePostCommitGuardJournal(t, f, func(j *Journal) { j.PostCommitHead = f.ParentHead })
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "HEAD changed after the post-commit export was recorded")

		requirePostCommitGuardPreserved(t, f, index, journal)
	})

	t.Run("commit_tree_mismatch", func(t *testing.T) {
		f := newPostCommitFixture(t)
		parentTree := strings.TrimSpace(string(runGit(t, f.Repo, "rev-parse", f.ParentHead+"^{tree}")))
		mutatePostCommitGuardJournal(t, f, func(j *Journal) { j.CommitTree = parentTree })
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "does not match the verified path-limited commit tree")

		requirePostCommitGuardPreserved(t, f, index, journal)
	})
}

func TestVerifyPostCommitHeadGuardAmend(t *testing.T) {
	t.Parallel()
	t.Run("amend_keeps_original_parents", func(t *testing.T) {
		f := newPostCommitFixture(t)
		// A path-limited amend keeps the original commit's parents. The fixture's
		// parent is a root commit, so an amended commit also has no parents.
		amended := strings.TrimSpace(string(runGit(t, f.Repo, "commit-tree", "-m", "amended path-limited", f.Tree)))
		runGit(t, f.Repo, "update-ref", "refs/heads/"+f.Branch, amended, f.Commit)

		if err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow); err != nil {
			t.Fatal(err)
		}
		requirePostCommitJournalRemoved(t, f)
		if content := indexContent(t, f.Repo, postCommitPath); content != postCommitFormatted {
			t.Fatalf("destination a.txt = %q, want the formatted HEAD bytes", content)
		}
	})

	t.Run("amend_with_unexpected_parents", func(t *testing.T) {
		f := newPostCommitFixture(t)
		amended := strings.TrimSpace(string(runGit(t, f.Repo, "commit-tree", "-p", f.Commit, "-m", "wrong parents", f.Tree)))
		runGit(t, f.Repo, "update-ref", "refs/heads/"+f.Branch, amended, f.Commit)
		index := fileBytes(t, f.Destination)
		journal := fileBytes(t, f.JournalPath)

		err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "unexpected parents")

		requirePostCommitGuardPreserved(t, f, index, journal)
	})
}
