package runonstaged

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

// holdOutgitLease takes the per-worktree Outgit lease so tests can prove that
// dry and empty runs return before Begin while a real run is refused. lockx
// leaves the lock file in place after Close, matching production.
func holdOutgitLease(t *testing.T, repo gitx.Repository) {
	t.Helper()
	lockPath := gitPathOf(t, repo, "outgit/run-on-staged/lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
}

// TestRunDryAndEmptyWithHeldLease covers the two early-success outcomes while a
// foreign lease is held: neither may acquire, contend for, or write transaction
// state.
func TestRunDryAndEmptyWithHeldLease(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		_ = root
		holdOutgitLease(t, repo)

		cfg := helperConfig("format", []string{"**/*.txt"}, nil)
		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if err != nil {
			t.Fatal(err)
		}
		if len(summary.Files) != 0 || len(summary.Tasks) != 0 || len(summary.Restaged) != 0 || summary.RolledBack {
			t.Fatalf("empty summary = %#v", summary)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/txn"))
	})

	t.Run("dry_run", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "a\n")
		stagePaths(t, repo, "a.txt")
		before := indexContentAt(t, repo, repo.IndexPath, "a.txt")
		holdOutgitLease(t, repo)

		cfg := helperConfig("format", []string{"**/*.txt"}, nil)
		options := helperRunOptions()
		options.DryRun = true
		summary, err := Run(context.Background(), repo, cfg, options)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(summary.Files, []string{"a.txt"}) {
			t.Fatalf("Files = %q", summary.Files)
		}
		if len(summary.Tasks) != 0 || len(summary.Restaged) != 0 || summary.RolledBack {
			t.Fatalf("dry-run summary = %#v", summary)
		}
		if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != before {
			t.Fatalf("index changed: %q -> %q", before, got)
		}
		if got := readStagedFile(t, root, "a.txt"); got != "a\n" {
			t.Fatalf("worktree changed: %q", got)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/txn"))
	})
}

// TestRunHeldLeaseRefusesRealRun covers the Begin failure path: a real run must
// report the held lease as recovery-required and leave no journal behind.
func TestRunHeldLeaseRefusesRealRun(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "a\n")
	stagePaths(t, repo, "a.txt")
	holdOutgitLease(t, repo)

	cfg := helperConfig("format", []string{"a.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) || !errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Run error = %v, want ErrRecoveryRequired wrapping lockx.ErrHeld", err)
	}
	if len(summary.Files) != 0 || len(summary.Tasks) != 0 || len(summary.Restaged) != 0 || summary.RolledBack {
		t.Fatalf("refused summary = %#v", summary)
	}
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	if entries := transactionEntries(t, repo); len(entries) != 0 {
		t.Fatalf("transaction directories remain: %v", entries)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != "a\n" {
		t.Fatalf("index changed: %q", got)
	}
}

// TestRunRejectsActiveIndexLock covers the Git index lock refusal. The lock is a
// disposable fixture in a temporary repository and must survive untouched.
func TestRunRejectsActiveIndexLock(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "a\n")
	stagePaths(t, repo, "a.txt")
	before := indexContentAt(t, repo, repo.IndexPath, "a.txt")

	lockPath := repo.IndexPath + ".lock"
	if err := os.WriteFile(lockPath, []byte("held by Git\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := helperConfig("format", []string{"a.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
	}
	if len(summary.Files) != 0 || len(summary.Tasks) != 0 || summary.RolledBack {
		t.Fatalf("refused summary = %#v", summary)
	}
	if _, err := os.Lstat(lockPath); err != nil {
		t.Fatalf("index lock was removed: %v", err)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != before {
		t.Fatalf("index changed: %q -> %q", before, got)
	}
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	if entries := transactionEntries(t, repo); len(entries) != 0 {
		t.Fatalf("transaction directories remain: %v", entries)
	}
}

// TestRunInvalidPlanAndDiscoveryFailures covers the pre-lease planning errors:
// invalid scopes fail as ErrInvalidPlan and a corrupt effective index fails as
// an operational discovery error. Neither may acquire the lease.
func TestRunInvalidPlanAndDiscoveryFailures(t *testing.T) {
	t.Run("invalid_scope", func(t *testing.T) {
		for _, scope := range []string{"../escape", "/absolute", "a//b"} {
			t.Run(scope, func(t *testing.T) {
				root, repo := runOnStagedRepository(t)
				writeStagedFile(t, root, "a.txt", "a\n")
				stagePaths(t, repo, "a.txt")

				options := helperRunOptions()
				options.Scopes = []string{scope}
				cfg := helperConfig("format", []string{"**/*.txt"}, nil)
				_, err := Run(context.Background(), repo, cfg, options)
				if !errors.Is(err, ErrInvalidPlan) {
					t.Fatalf("Run error = %v, want ErrInvalidPlan", err)
				}
				mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/lock"))
				mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
				mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/txn"))
			})
		}
	})

	t.Run("discovery_failure", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "a\n")
		stagePaths(t, repo, "a.txt")
		if err := os.WriteFile(repo.IndexPath, []byte("not a git index"), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg := helperConfig("format", []string{"**/*.txt"}, nil)
		_, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if err == nil || errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("Run error = %v, want an operational discovery failure", err)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/lock"))
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/txn"))
	})
}

// TestRunRelativeAlternateIndexHonorsScopesAndSerial covers discoveryRepository's
// relative GIT_INDEX_FILE branch together with RunOptions scopes, serial
// selection, and explicit writers.
func TestRunRelativeAlternateIndexHonorsScopesAndSerial(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	alternate := filepath.Join(repo.GitDir, "alt-index")
	runGit(t, repoAt(repo, alternate), "read-tree", "--empty")
	writeStagedFile(t, root, "src/a.txt", "alpha\n")
	writeStagedFile(t, root, "other/b.txt", "beta\n")
	runGit(t, repoAt(repo, alternate), "add", "--", "src/a.txt", "other/b.txt")

	relative, err := filepath.Rel(repo.Root, alternate)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", relative)

	var stdout, stderr bytes.Buffer
	options := helperRunOptions()
	options.Serial = true
	options.Concurrency = 8
	options.Scopes = []string{"src"}
	options.Stdout = &stdout
	options.Stderr = &stderr

	cfg := helperConfig("format", []string{"**/*.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary.Files, []string{"src/a.txt"}) {
		t.Fatalf("Files = %q, want [src/a.txt]", summary.Files)
	}
	if !reflect.DeepEqual(summary.Restaged, []string{"src/a.txt"}) {
		t.Fatalf("Restaged = %q, want [src/a.txt]", summary.Restaged)
	}
	if summary.RolledBack {
		t.Fatal("run rolled back")
	}
	if got := indexContentAt(t, repo, alternate, "src/a.txt"); got != "formatted alpha\n" {
		t.Fatalf("alternate index src/a.txt = %q", got)
	}
	if got := indexContentAt(t, repo, alternate, "other/b.txt"); got != "beta\n" {
		t.Fatalf("out-of-scope alternate index other/b.txt = %q", got)
	}
	if got := readStagedFile(t, root, "src/a.txt"); got != "formatted alpha\n" {
		t.Fatalf("worktree src/a.txt = %q", got)
	}
	if got := readStagedFile(t, root, "other/b.txt"); got != "beta\n" {
		t.Fatalf("out-of-scope worktree other/b.txt = %q", got)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "src/a.txt"); got != "" {
		t.Fatalf("default index gained src/a.txt: %q", got)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "other/b.txt"); got != "" {
		t.Fatalf("default index gained other/b.txt: %q", got)
	}
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
}

// TestRunProtectedIndexDriftRetainsRecoveryData covers both post-task
// observation failures: an untracked index write from a task is protected drift,
// so the append-only outcome is retained instead of rolled back.
func TestRunProtectedIndexDriftRetainsRecoveryData(t *testing.T) {
	t.Run("after_task_failure", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "base\n")
		stagePaths(t, repo, "a.txt")
		writeStagedFile(t, root, "b.txt", "drift\n")

		cfg := helperConfig("fail", []string{"a.txt"}, nil)
		// Prepend a real Git index write to the failing task so the protected
		// index has already drifted when ObserveTasks runs.
		cfg.RunOnStaged.Tasks[0].Commands = append(
			[][]string{{"git", "add", "--", "b.txt"}},
			cfg.RunOnStaged.Tasks[0].Commands...,
		)

		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if !errors.Is(err, txn.ErrRecoveryRequired) {
			t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
		}
		if summary.RolledBack {
			t.Fatalf("RolledBack = true, want retention; summary = %#v", summary)
		}
		if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusFailed {
			t.Fatalf("task summary = %#v, want one failed task", summary.Tasks)
		}
		if got := indexOIDAt(t, repo, repo.IndexPath, "b.txt"); got == "" {
			t.Fatal("drift write was not retained in the index")
		}
		if got := readStagedFile(t, root, "a.txt"); got != "corrupt output\n" {
			t.Fatalf("worktree = %q, want the unrestored task output", got)
		}
		if _, err := os.Lstat(gitPathOf(t, repo, "outgit/run-on-staged/journal.json")); err != nil {
			t.Fatalf("journal was removed: %v", err)
		}
		if entries := transactionEntries(t, repo); len(entries) != 1 {
			t.Fatalf("transaction entries = %v, want one retained directory", entries)
		}
	})

	t.Run("after_task_success", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "base\n")
		stagePaths(t, repo, "a.txt")
		writeStagedFile(t, root, "b.txt", "drift\n")

		cfg := config.Config{
			Version: 1,
			RunOnStaged: config.RunOnStaged{
				Concurrency: 4,
				Tasks: []config.RunOnStagedTask{{
					Name:     "drift",
					Include:  []string{"a.txt"},
					Commands: [][]string{{"git", "add", "--", "b.txt"}},
				}},
			},
		}

		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if !errors.Is(err, txn.ErrRecoveryRequired) {
			t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
		}
		if summary.RolledBack {
			t.Fatalf("RolledBack = true, want retention; summary = %#v", summary)
		}
		if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusPassed {
			t.Fatalf("task summary = %#v, want one passed task", summary.Tasks)
		}
		if got := indexOIDAt(t, repo, repo.IndexPath, "b.txt"); got == "" {
			t.Fatal("drift write was not retained in the index")
		}
		if _, err := os.Lstat(gitPathOf(t, repo, "outgit/run-on-staged/journal.json")); err != nil {
			t.Fatalf("journal was removed: %v", err)
		}
		if entries := transactionEntries(t, repo); len(entries) != 1 {
			t.Fatalf("transaction entries = %v, want one retained directory", entries)
		}
	})
}

// TestRunRefusesMissingWorktreeBeforeTasks covers the Prepare failure path: a
// matched path that is already gone from the worktree is refused before any task
// starts, and the unmutated preparation is cleaned up.
func TestRunRefusesMissingWorktreeBeforeTasks(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "base\n")
	stagePaths(t, repo, "a.txt")
	before := indexOIDAt(t, repo, repo.IndexPath, "a.txt")
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}

	cfg := helperConfig("format", []string{"a.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
	}
	if summary.RolledBack || len(summary.Tasks) != 0 {
		t.Fatalf("summary = %#v, want no tasks or rollback", summary)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != before {
		t.Fatalf("index OID = %q, want %q", got, before)
	}
	mustNotExist(t, filepath.Join(root, "a.txt"))
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	if entries := transactionEntries(t, repo); len(entries) != 0 {
		t.Fatalf("transaction directories remain: %v", entries)
	}
}

// TestConcurrencyForSelection covers every RunOptions/Config branch of the
// worker-count selection without spawning real tasks.
func TestConcurrencyForSelection(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		opts RunOptions
		want int
	}{
		{"serial", config.Config{RunOnStaged: config.RunOnStaged{Concurrency: 4}}, RunOptions{Serial: true, Concurrency: 8}, 1},
		{"explicit", config.Config{RunOnStaged: config.RunOnStaged{Concurrency: 4}}, RunOptions{Concurrency: 3}, 3},
		{"configured", config.Config{RunOnStaged: config.RunOnStaged{Concurrency: 4}}, RunOptions{}, 4},
		{"default", config.Config{}, RunOptions{}, 1},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := concurrencyFor(testCase.cfg, testCase.opts); got != testCase.want {
				t.Fatalf("concurrencyFor = %d, want %d", got, testCase.want)
			}
		})
	}
}
