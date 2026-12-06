package txn

// Recovery guard coverage for Recover, recoverJournal, recoveryCleanup,
// recoverPostCommit, and the admission/proof half of recoverEffectiveIndex.
// Every fixture is a disposable repository below t.TempDir built with real Git;
// no live repository, hook, staging step, commit, index lock, or real
// activation is involved. Refusals must leave the journal, index backup, index,
// and worktree byte-identical.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/gitx"
)

// prepareRecoveryGuardFixture stops a transaction after Prepare, so the durable
// journal is a matched prepared checkpoint with its original index backup.
func prepareRecoveryGuardFixture(t *testing.T) (string, gitx.Repository, *Transaction) {
	t.Helper()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "staged\n")
	writeTestFile(t, root, "b.txt", "unrelated staged\n")
	stage(t, repo, "a.txt", "b.txt")
	tx, err := Begin(t.Context(), repo, "prepared-recovery-guard")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Prepare(t.Context(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	return root, repo, tx
}

func mutateRecoveryGuardJournal(t *testing.T, path string, mutate func(*Journal)) {
	t.Helper()
	journal := mustReadJournal(t, path)
	mutate(&journal)
	if err := persistJournal(path, journal); err != nil {
		t.Fatal(err)
	}
}

// preparePostCommitGuardJournal makes a post-commit fixture self-consistent:
// the recorded backup digest, export, and new HEAD all match the durable state
// before a test mutates one specific proof.
func preparePostCommitGuardJournal(t *testing.T, f postCommitFixture, mutate func(*Journal)) {
	t.Helper()
	backup := filepath.Join(f.Dir, "index.backup")
	mutateRecoveryGuardJournal(t, f.JournalPath, func(j *Journal) {
		j.Original.IndexSHA256 = sha256Hex(fileBytes(t, backup))
		j.PostCommitIndex = f.Destination
		j.PostCommitHead = f.Commit
		mutate(j)
	})
}

// requireRecoveryGuardPreserved asserts a refusal kept the journal and index
// backup while writing neither the effective index nor the worktree.
func requireRecoveryGuardPreserved(t *testing.T, journalPath, backupPath, indexPath string, journal, index []byte, worktreePath, worktree string) {
	t.Helper()
	if got := fileBytes(t, journalPath); !bytes.Equal(got, journal) {
		t.Fatal("refusal changed the journal")
	}
	if _, err := os.Lstat(backupPath); err != nil {
		t.Fatalf("refusal removed the index backup: %v", err)
	}
	if got := fileBytes(t, indexPath); !bytes.Equal(got, index) {
		t.Fatal("refusal changed the effective index")
	}
	if got := fileBytes(t, worktreePath); string(got) != worktree {
		t.Fatalf("refusal changed the worktree to %q", got)
	}
}

func TestRecoverRefusesPreparedStateDrift(t *testing.T) {
	parallelLeaseTest(t)
	for _, stageChange := range []bool{false, true} {
		name := "worktree"
		if stageChange {
			name = "index"
		}
		t.Run(name, func(t *testing.T) {
			root, repo, tx := prepareRecoveryGuardFixture(t)
			work := filepath.Join(root, "a.txt")
			writeTestFile(t, root, "a.txt", "foreign\n")
			want := "matched worktree content changed"
			if stageChange {
				stage(t, repo, "a.txt")
				want = "effective index changed"
			}
			index, journal := fileBytes(t, repo.IndexPath), fileBytes(t, tx.journalPath)
			_, err := Recover(t.Context(), repo, false)
			requireRecovery(t, err, want)
			requireRecoveryGuardPreserved(t, tx.journalPath, tx.backupPath, repo.IndexPath, journal, index, work, "foreign\n")
		})
	}
}

func TestRecoverRefusesUnusableRestagingEvidence(t *testing.T) {
	parallelLeaseTest(t)
	for _, mode := range []string{"index_lock", "backup_checksum", "missing_verified_oid"} {
		t.Run(mode, func(t *testing.T) {
			root, repo, tx := interruptedRestage(t)
			want := "Git index lock"
			lock := repo.IndexPath + ".lock"
			switch mode {
			case "index_lock":
				if err := os.WriteFile(lock, []byte("another Git writer"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "backup_checksum":
				if err := os.WriteFile(tx.backupPath, []byte("not the recorded index"), 0o600); err != nil {
					t.Fatal(err)
				}
				want = "does not match the original index"
			case "missing_verified_oid":
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { delete(j.Verified.OIDs, "a.txt") })
				want = "last verified index entry"
			}
			index, journal := fileBytes(t, repo.IndexPath), fileBytes(t, tx.journalPath)
			_, err := Recover(t.Context(), repo, false)
			requireRecovery(t, err, want)
			requireRecoveryGuardPreserved(t, tx.journalPath, tx.backupPath, repo.IndexPath, journal, index, filepath.Join(root, "a.txt"), "formatted\n")
			if mode == "index_lock" && string(fileBytes(t, lock)) != "another Git writer" {
				t.Fatal("recovery changed the Git writer's lock")
			}
		})
	}
}

func TestRecoverRefusesPostCommitWithoutProvenIndexBackup(t *testing.T) {
	f := newPostCommitFixture(t)
	preparePostCommitGuardJournal(t, f, func(j *Journal) { j.Original.IndexSHA256 = strings.Repeat("0", 64) })
	index, journal := fileBytes(t, f.Destination), fileBytes(t, f.JournalPath)
	_, err := Recover(t.Context(), f.Repo, false)
	requireRecovery(t, err, "does not match the original index")
	requireRecoveryGuardPreserved(t, f.JournalPath, filepath.Join(f.Dir, "index.backup"), f.Destination, journal, index, filepath.Join(f.Root, postCommitPath), postCommitFormatted)
}

func TestRecoverRefusesRedirectedTransactionRootWithoutJournal(t *testing.T) {
	requireSymlinks(t)
	_, repo := testRepo(t)
	root := filepath.Join(repo.GitDir, "outgit", "run-on-staged")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "txn")); err != nil {
		t.Fatal(err)
	}
	_, err := Recover(t.Context(), repo, true)
	requireRecovery(t, err, "symlink")
	if _, err := os.Lstat(filepath.Join(root, "lock")); !os.IsNotExist(err) {
		t.Fatalf("dry run opened the lease: %v", err)
	}
}

func TestRecoverRejectsUnknownPhase(t *testing.T) {
	parallelLeaseTest(t)
	for _, dry := range []bool{false, true} {
		name := "live"
		if dry {
			name = "dry"
		}
		t.Run(name, func(t *testing.T) {
			_, repo, tx := interruptedRestage(t)
			mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Phase = "unknown-phase" })
			journal := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, dry)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
				t.Fatalf("unknown phase = %+v, %v; want recovery required", got, err)
			}
			if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
				t.Fatal("unknown-phase refusal changed the journal")
			}
		})
	}
}

func TestRecoverRejectsMissingJournalWithTransactionDirectory(t *testing.T) {
	_, repo := testRepo(t)
	txnRoot, err := gitPath(t.Context(), repo, "outgit/run-on-staged/txn")
	if err != nil {
		t.Fatal(err)
	}
	stranded := filepath.Join(txnRoot, "stranded-run")
	if err := os.MkdirAll(stranded, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(stranded, "index.backup")
	if err := os.WriteFile(sentinel, []byte("stranded bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Recover(t.Context(), repo, false)
	if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "stranded entries") {
		t.Fatalf("missing journal with transaction directory = %+v, %v", got, err)
	}
	if value := string(fileBytes(t, sentinel)); value != "stranded bytes\n" {
		t.Fatalf("stranded backup = %q, want unchanged", value)
	}
}

func TestRecoverRejectsInvalidJournalDiagnostics(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name   string
		mutate func(*Journal)
	}{
		{"missing_pid", func(j *Journal) { j.PID = 0 }},
		{"negative_pid", func(j *Journal) { j.PID = -1 }},
		{"missing_start", func(j *Journal) { j.StartedAt = time.Time{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, repo, tx := interruptedRestage(t)
			mutateRecoveryGuardJournal(t, tx.journalPath, tc.mutate)
			journal := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "lacks transaction diagnostics") {
				t.Fatalf("invalid diagnostics = %+v, %v", got, err)
			}
			if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
				t.Fatal("diagnostics refusal changed the journal")
			}
		})
	}
}

func TestRecoverRejectsMismatchedJournalIdentity(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name   string
		mutate func(*Journal)
	}{
		{"worktree_root", func(j *Journal) { j.Root = filepath.Join(j.Root, "other-worktree") }},
		{"transaction_directory", func(j *Journal) { j.Dir = filepath.Join(j.Dir, "other-run") }},
		{"invalid_id", func(j *Journal) { j.ID = "bad id" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, repo, tx := interruptedRestage(t)
			mutateRecoveryGuardJournal(t, tx.journalPath, tc.mutate)
			journal := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
				t.Fatalf("mismatched identity = %+v, %v", got, err)
			}
			if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
				t.Fatal("identity refusal changed the journal")
			}
		})
	}
}

func TestRecoverCommittedCleanup(t *testing.T) {
	parallelLeaseTest(t)
	t.Run("dry", func(t *testing.T) {
		_, repo, tx := interruptedRestage(t)
		mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Phase = PhaseCommitted })
		journal := fileBytes(t, tx.journalPath)
		got, err := Recover(t.Context(), repo, true)
		if err != nil || got.State != "committed" {
			t.Fatalf("committed dry run = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
			t.Fatal("committed dry run changed the journal")
		}
		if _, err := os.Lstat(tx.Dir); err != nil {
			t.Fatalf("committed dry run removed the transaction directory: %v", err)
		}
	})

	t.Run("live", func(t *testing.T) {
		_, repo, tx := interruptedRestage(t)
		mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Phase = PhaseCommitted })
		got, err := Recover(t.Context(), repo, false)
		if err != nil || got.State != "committed" {
			t.Fatalf("committed live run = %+v, %v", got, err)
		}
		if _, err := os.Lstat(tx.journalPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("committed cleanup kept the journal: %v", err)
		}
		if _, err := os.Lstat(tx.Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("committed cleanup kept the transaction directory: %v", err)
		}
	})
}

func TestRecoverPreparedCleanup(t *testing.T) {
	parallelLeaseTest(t)
	t.Run("dry", func(t *testing.T) {
		root, repo, tx := prepareRecoveryGuardFixture(t)
		journal, index := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
		got, err := Recover(t.Context(), repo, true)
		if err != nil || got.State != "restored" {
			t.Fatalf("prepared dry run = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) || !bytes.Equal(index, fileBytes(t, repo.IndexPath)) {
			t.Fatal("prepared dry run changed durable state")
		}
		if _, err := os.Lstat(tx.Dir); err != nil {
			t.Fatalf("prepared dry run removed the transaction directory: %v", err)
		}
		if got := readTestFile(t, root, "a.txt"); got != "staged\n" {
			t.Fatalf("prepared dry run changed a.txt to %q", got)
		}
	})

	t.Run("live", func(t *testing.T) {
		root, repo, tx := prepareRecoveryGuardFixture(t)
		got, err := Recover(t.Context(), repo, false)
		if err != nil || got.State != "restored" {
			t.Fatalf("prepared live run = %+v, %v", got, err)
		}
		if _, err := os.Lstat(tx.journalPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("prepared cleanup kept the journal: %v", err)
		}
		if _, err := os.Lstat(tx.Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("prepared cleanup kept the transaction directory: %v", err)
		}
		if got := readTestFile(t, root, "a.txt"); got != "staged\n" {
			t.Fatalf("prepared cleanup changed a.txt to %q", got)
		}
	})
}

func TestRecoverPreparedRefusesBackupDamage(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name     string
		damage   func(t *testing.T, backupPath string)
		fragment string
	}{
		{
			name: "missing",
			damage: func(t *testing.T, backupPath string) {
				if err := os.Remove(backupPath); err != nil {
					t.Fatal(err)
				}
			},
			fragment: "is missing",
		},
		{
			name: "corrupt",
			damage: func(t *testing.T, backupPath string) {
				if err := os.WriteFile(backupPath, []byte("corrupt backup\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			fragment: "does not match the original index",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, repo, tx := prepareRecoveryGuardFixture(t)
			tc.damage(t, tx.backupPath)
			journal := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), tc.fragment) {
				t.Fatalf("damaged backup = %+v, %v; want %q", got, err, tc.fragment)
			}
			if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
				t.Fatal("backup refusal changed the journal")
			}
			if got := readTestFile(t, root, "a.txt"); got != "staged\n" {
				t.Fatalf("backup refusal changed a.txt to %q", got)
			}
		})
	}
}

// TestRecoverPreparedWithoutMatchedPathsCleansUp exercises the short-circuit
// where zero matched paths let recovery skip a backup that never mattered.
func TestRecoverPreparedWithoutMatchedPathsCleansUp(t *testing.T) {
	parallelLeaseTest(t)
	_, repo := testRepo(t)
	tx, err := Begin(t.Context(), repo, "empty-prepared-recovery-guard")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Prepare(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tx.backupPath); err != nil {
		t.Fatal(err)
	}
	got, err := Recover(t.Context(), repo, false)
	if err != nil || got.State != "restored" {
		t.Fatalf("empty prepared recovery = %+v, %v", got, err)
	}
	if _, err := os.Lstat(tx.journalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty prepared recovery kept the journal: %v", err)
	}
}

func TestRecoverEffectiveIndexRoleGuard(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name string
		role string
	}{
		{"temporary_commit", IndexTemporaryCommit},
		{"parent_prepared", IndexParentPrepared},
		{"unknown", "not-a-role"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, repo, tx := interruptedRestage(t)
			mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.IndexRole = tc.role })
			journal := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "not a standalone recovery target") {
				t.Fatalf("role %q = %+v, %v", tc.role, got, err)
			}
			if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
				t.Fatal("role refusal changed the journal")
			}
		})
	}
}

func TestRecoverEffectiveIndexPathGuards(t *testing.T) {
	parallelLeaseTest(t)
	unsafe := []struct {
		name string
		path func(string) string
	}{
		{"relative", func(string) string { return filepath.Join("relative", "index") }},
		{"unclean", func(current string) string {
			return filepath.Dir(current) + string(filepath.Separator) + ".." + string(filepath.Separator) + filepath.Base(current)
		}},
		{"lock", func(current string) string { return current + ".lock" }},
		{"empty", func(string) string { return "" }},
	}
	for _, tc := range unsafe {
		t.Run("unsafe_"+tc.name, func(t *testing.T) {
			_, repo, tx := interruptedRestage(t)
			mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
				j.Original.IndexPath = tc.path(j.Original.IndexPath)
			})
			journal := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "unsafe recorded effective index") {
				t.Fatalf("unsafe index path = %+v, %v", got, err)
			}
			if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
				t.Fatal("unsafe-index refusal changed the journal")
			}
		})
	}

	t.Run("inconsistent_verified_index", func(t *testing.T) {
		_, repo, tx := interruptedRestage(t)
		mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
			j.Verified.IndexPath = filepath.Join(t.TempDir(), "other-index")
		})
		journal := fileBytes(t, tx.journalPath)
		got, err := Recover(t.Context(), repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "verified checkpoint does not describe") {
			t.Fatalf("inconsistent verified index = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
			t.Fatal("inconsistent-checkpoint refusal changed the journal")
		}
	})
}

func TestRecoverEffectiveIndexMatchedPathGuards(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name  string
		files []string
	}{
		{"escaping", []string{"../a.txt"}},
		{"absolute", []string{"/a.txt"}},
		{"duplicate", []string{"a.txt", "a.txt"}},
		{"unsorted", []string{"b.txt", "a.txt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, repo, tx := interruptedRestage(t)
			mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Files = tc.files })
			journal := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "invalid matched paths") {
				t.Fatalf("matched paths %v = %+v, %v", tc.files, got, err)
			}
			if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
				t.Fatal("matched-path refusal changed the journal")
			}
		})
	}
}

func TestRecoverEffectiveIndexCheckpointGuards(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name   string
		mutate func(*Journal)
	}{
		{"missing_verified", func(j *Journal) { j.Verified = nil }},
		{"missing_files", func(j *Journal) { j.Files = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, repo, tx := interruptedRestage(t)
			mutateRecoveryGuardJournal(t, tx.journalPath, tc.mutate)
			journal := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "missing the last verified checkpoint") {
				t.Fatalf("checkpoint guard = %+v, %v", got, err)
			}
			if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
				t.Fatal("checkpoint refusal changed the journal")
			}
		})
	}
}

// TestRecoverEffectiveIndexComparisonPreparation covers the durable proof
// checked before a rollback comparator can be returned.
func TestRecoverEffectiveIndexComparisonPreparation(t *testing.T) {
	parallelLeaseTest(t)
	t.Run("backup_missing_matched_entry", func(t *testing.T) {
		_, repo, tx := interruptedRestage(t)
		if err := os.Remove(tx.backupPath); err != nil {
			t.Fatal(err)
		}
		runGitIndex(t, repo, tx.backupPath, "read-tree", "--empty")
		mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
			j.Original.IndexSHA256 = sha256Hex(fileBytes(t, tx.backupPath))
		})
		journal := fileBytes(t, tx.journalPath)
		got, err := Recover(t.Context(), repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "does not contain every original matched path") {
			t.Fatalf("empty backup = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
			t.Fatal("backup-content refusal changed the journal")
		}
	})

	t.Run("backup_journal_disagree", func(t *testing.T) {
		_, repo, tx := interruptedRestage(t)
		other := indexOID(t, repo, "b.txt")
		if other == "" {
			t.Fatal("fixture b.txt has no index entry")
		}
		runGitIndex(t, repo, tx.backupPath, "update-index", "--cacheinfo", "100644,"+other+",a.txt")
		mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
			j.Original.IndexSHA256 = sha256Hex(fileBytes(t, tx.backupPath))
		})
		journal := fileBytes(t, tx.journalPath)
		got, err := Recover(t.Context(), repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "index backup and journal disagree") {
			t.Fatalf("disagreeing backup = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
			t.Fatal("disagreement refusal changed the journal")
		}
	})

	t.Run("missing_recorded_permission", func(t *testing.T) {
		_, repo, tx := interruptedRestage(t)
		mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
			delete(j.Original.Perms, "a.txt")
		})
		journal := fileBytes(t, tx.journalPath)
		got, err := Recover(t.Context(), repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "no recorded permission") {
			t.Fatalf("missing permission = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) {
			t.Fatal("permission refusal changed the journal")
		}
	})
}

func TestRecoverEffectiveIndexOriginalObjectGuards(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name     string
		mutate   func(*Journal)
		fragment string
	}{
		{
			name:     "missing_entry",
			mutate:   func(j *Journal) { delete(j.Original.Worktree, "a.txt") },
			fragment: "no recorded original object",
		},
		{
			name:     "missing_object",
			mutate:   func(j *Journal) { j.Original.Worktree["a.txt"] = strings.Repeat("1", 40) },
			fragment: "unavailable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, repo, tx := interruptedRestage(t)
			mutateRecoveryGuardJournal(t, tx.journalPath, tc.mutate)
			journal, index := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
			worktree := readTestFile(t, root, "a.txt")
			got, err := Recover(t.Context(), repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), tc.fragment) {
				t.Fatalf("original object guard = %+v, %v; want %q", got, err, tc.fragment)
			}
			requireRecoveryGuardPreserved(t, tx.journalPath, tx.backupPath, repo.IndexPath, journal, index, filepath.Join(root, "a.txt"), worktree)
		})
	}
}

func TestRecoverRefusesForeignWorktreeAndProtectedState(t *testing.T) {
	parallelLeaseTest(t)
	t.Run("foreign_worktree", func(t *testing.T) {
		root, repo, tx := interruptedRestage(t)
		writeTestFile(t, root, "a.txt", "foreign worktree\n")
		journal, index := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
		got, err := Recover(t.Context(), repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "matched worktree content changed") {
			t.Fatalf("foreign worktree = %+v, %v", got, err)
		}
		requireRecoveryGuardPreserved(t, tx.journalPath, tx.backupPath, repo.IndexPath, journal, index, filepath.Join(root, "a.txt"), "foreign worktree\n")
	})

	t.Run("protected_head", func(t *testing.T) {
		root, repo, tx := interruptedRestage(t)
		journal := mustReadJournal(t, tx.journalPath)
		if journal.Original.Branch == "" {
			t.Fatal("fixture is not on a branch")
		}
		// Build the foreign commit from a private index copy so the journaled
		// effective index stays byte-identical; only HEAD changes.
		treeIndex := filepath.Join(t.TempDir(), "tree-index")
		if err := os.WriteFile(treeIndex, fileBytes(t, repo.IndexPath), 0o600); err != nil {
			t.Fatal(err)
		}
		tree := strings.TrimSpace(string(runGitIndex(t, repo, treeIndex, "write-tree")))
		next := strings.TrimSpace(string(runGit(t, repo, "commit-tree", tree, "-m", "foreign head")))
		runGit(t, repo, "update-ref", "refs/heads/"+journal.Original.Branch, next)

		journalBytes, index := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
		worktree := readTestFile(t, root, "a.txt")
		got, err := Recover(t.Context(), repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "HEAD changed") {
			t.Fatalf("foreign HEAD = %+v, %v", got, err)
		}
		requireRecoveryGuardPreserved(t, tx.journalPath, tx.backupPath, repo.IndexPath, journalBytes, index, filepath.Join(root, "a.txt"), worktree)
	})
}

func TestRecoverPostCommitExportGuards(t *testing.T) {
	cases := []struct {
		name     string
		write    func(t *testing.T, f postCommitFixture) string
		fragment string
	}{
		{
			name:     "missing_record",
			write:    func(t *testing.T, f postCommitFixture) string { return "" },
			fragment: "no usable recorded post-commit index",
		},
		{
			name:     "relative",
			write:    func(t *testing.T, f postCommitFixture) string { return filepath.Join("relative", "index") },
			fragment: "no usable recorded post-commit index",
		},
		{
			name: "unclean",
			write: func(t *testing.T, f postCommitFixture) string {
				return f.Destination + string(filepath.Separator) + ".." + string(filepath.Separator) + filepath.Base(f.Destination)
			},
			fragment: "no usable recorded post-commit index",
		},
		{
			name: "missing_file",
			write: func(t *testing.T, f postCommitFixture) string {
				return filepath.Join(t.TempDir(), "absent-index")
			},
			fragment: "is unreadable",
		},
		{
			name: "unreadable_file",
			write: func(t *testing.T, f postCommitFixture) string {
				path := filepath.Join(t.TempDir(), "unreadable-index")
				if err := os.WriteFile(path, []byte("index bytes\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatal(err)
				}
				if file, err := os.Open(path); err == nil {
					_ = file.Close()
					t.Skip("the runtime does not enforce file read permissions")
				}
				return path
			},
			fragment: "is unreadable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			export := tc.write(t, f)
			preparePostCommitGuardJournal(t, f, func(j *Journal) { j.PostCommitIndex = export })
			journal, destination := fileBytes(t, f.JournalPath), fileBytes(t, f.Destination)
			got, err := Recover(t.Context(), f.Repo, true)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), tc.fragment) {
				t.Fatalf("export guard = %+v, %v; want %q", got, err, tc.fragment)
			}
			if !bytes.Equal(journal, fileBytes(t, f.JournalPath)) || !bytes.Equal(destination, fileBytes(t, f.Destination)) {
				t.Fatal("export refusal changed the journal or destination")
			}
		})
	}
}

func TestRecoverPostCommitAdmissionGuards(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Journal)
	}{
		{"parent_not_prepared", func(j *Journal) { j.ParentPrepared = false }},
		{"index_role_not_temporary", func(j *Journal) { j.IndexRole = IndexReal }},
		{"original_not_temporary", func(j *Journal) { j.Original.IndexPath = j.Verified.IndexPath }},
		{"invalid_post_commit_head", func(j *Journal) { j.PostCommitHead = "not-an-object-id" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			preparePostCommitGuardJournal(t, f, tc.mutate)
			journal, destination := fileBytes(t, f.JournalPath), fileBytes(t, f.Destination)
			got, err := Recover(t.Context(), f.Repo, true)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "does not prove an owned post-commit destination and HEAD") {
				t.Fatalf("admission guard = %+v, %v", got, err)
			}
			if !bytes.Equal(journal, fileBytes(t, f.JournalPath)) || !bytes.Equal(destination, fileBytes(t, f.Destination)) {
				t.Fatal("admission refusal changed the journal or destination")
			}
		})
	}
}

func TestRecoverPostCommitHeadGuards(t *testing.T) {
	t.Run("head_reset_to_parent", func(t *testing.T) {
		f := newPostCommitFixture(t)
		preparePostCommitGuardJournal(t, f, func(j *Journal) {
			j.PostCommitIndex = f.Destination
			j.PostCommitHead = f.Commit
		})
		runGit(t, f.Repo, "update-ref", "refs/heads/"+f.Branch, f.ParentHead, f.Commit)
		journal, destination := fileBytes(t, f.JournalPath), fileBytes(t, f.Destination)
		got, err := Recover(t.Context(), f.Repo, true)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "cannot verify a new HEAD") {
			t.Fatalf("reset head = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, f.JournalPath)) || !bytes.Equal(destination, fileBytes(t, f.Destination)) {
			t.Fatal("head refusal changed the journal or destination")
		}
	})

	t.Run("recorded_head_differs", func(t *testing.T) {
		f := newPostCommitFixture(t)
		preparePostCommitGuardJournal(t, f, func(j *Journal) {
			j.PostCommitIndex = f.Destination
			j.PostCommitHead = f.ParentHead
		})
		journal, destination := fileBytes(t, f.JournalPath), fileBytes(t, f.Destination)
		got, err := Recover(t.Context(), f.Repo, true)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "HEAD changed after the post-commit export was recorded") {
			t.Fatalf("recorded head mismatch = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, f.JournalPath)) || !bytes.Equal(destination, fileBytes(t, f.Destination)) {
			t.Fatal("recorded-head refusal changed the journal or destination")
		}
	})
}

func TestRecoverPostCommitDryRun(t *testing.T) {
	t.Run("valid_writes_nothing", func(t *testing.T) {
		f := newPostCommitFixture(t)
		preparePostCommitGuardJournal(t, f, func(*Journal) {})
		journal, destination := fileBytes(t, f.JournalPath), fileBytes(t, f.Destination)
		got, err := Recover(t.Context(), f.Repo, true)
		if err != nil || got.State != "committed" || got.Journal != f.JournalPath {
			t.Fatalf("valid post-commit dry run = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, f.JournalPath)) || !bytes.Equal(destination, fileBytes(t, f.Destination)) {
			t.Fatal("valid post-commit dry run wrote durable state")
		}
		if _, err := os.Lstat(filepath.Join(f.Dir, "index.backup")); err != nil {
			t.Fatalf("valid post-commit dry run removed the backup: %v", err)
		}
	})

	t.Run("refusal_writes_nothing", func(t *testing.T) {
		f := newPostCommitFixture(t)
		preparePostCommitGuardJournal(t, f, func(j *Journal) {
			j.PostCommitIndex = f.Destination
			j.PostCommitHead = f.ParentHead
		})
		journal, destination := fileBytes(t, f.JournalPath), fileBytes(t, f.Destination)
		got, err := Recover(t.Context(), f.Repo, true)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
			t.Fatalf("refused post-commit dry run = %+v, %v", got, err)
		}
		if !bytes.Equal(journal, fileBytes(t, f.JournalPath)) || !bytes.Equal(destination, fileBytes(t, f.Destination)) {
			t.Fatal("refused post-commit dry run wrote durable state")
		}
		if _, err := os.Lstat(filepath.Join(f.Dir, "index.backup")); err != nil {
			t.Fatalf("refused post-commit dry run removed the backup: %v", err)
		}
	})
}

// TestRecoverPostCommitComparisonPreparation covers the proof checks that gate
// the post-commit comparator before any destination byte changes.
func TestRecoverPostCommitComparisonPreparation(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*Journal, postCommitFixture)
		fragment string
	}{
		{
			name:     "missing_commit_tree",
			mutate:   func(j *Journal, f postCommitFixture) { j.CommitTree = "" },
			fragment: "lacks a verified commit tree",
		},
		{
			name: "invalid_matched_paths",
			mutate: func(j *Journal, f postCommitFixture) {
				j.Files = []string{"../" + postCommitPath}
			},
			fragment: "invalid matched paths",
		},
		{
			name: "missing_original_entry",
			mutate: func(j *Journal, f postCommitFixture) {
				delete(j.Original.OIDs, postCommitPath)
			},
			fragment: "invalid journal index entry",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			preparePostCommitGuardJournal(t, f, func(j *Journal) { tc.mutate(j, f) })
			journal, destination := fileBytes(t, f.JournalPath), fileBytes(t, f.Destination)
			got, err := Recover(t.Context(), f.Repo, true)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), tc.fragment) {
				t.Fatalf("comparison preparation = %+v, %v; want %q", got, err, tc.fragment)
			}
			if !bytes.Equal(journal, fileBytes(t, f.JournalPath)) || !bytes.Equal(destination, fileBytes(t, f.Destination)) {
				t.Fatal("comparison refusal changed the journal or destination")
			}
		})
	}
}

// TestRecoverJournalCommittedCleanupDirect calls the phase switch and cleanup
// helper directly, proving the committed branch never reads a journaled backup.
func TestRecoverJournalCommittedCleanupDirect(t *testing.T) {
	parallelLeaseTest(t)
	_, _, tx := interruptedRestage(t)
	if err := os.Remove(tx.backupPath); err != nil {
		t.Fatal(err)
	}
	journal := mustReadJournal(t, tx.journalPath)
	journal.Phase = PhaseCommitted
	state, err := tx.recoverJournal(t.Context(), journal, true)
	if err != nil || state != "committed" {
		t.Fatalf("direct committed cleanup = %q, %v", state, err)
	}
}
