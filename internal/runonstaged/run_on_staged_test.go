package runonstaged

import (
	"bytes"
	"context"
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
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

const helperEnabled = "GO_WANT_RUN_ON_STAGED_HELPER"

// TestRunOnStagedHelperProcess is a re-executed helper used as a task executable. It
// edits the {files} it is given so the run tests exercise real child processes
// without a shell. When the marker is absent it is an ordinary passing test.
func TestRunOnStagedHelperProcess(t *testing.T) {
	if os.Getenv(helperEnabled) != "1" {
		return
	}
	files := helperFiles()
	switch os.Getenv("RUN_ON_STAGED_HELPER_MODE") {
	case "format":
		for _, name := range files {
			data, err := os.ReadFile(name)
			if err != nil {
				os.Exit(2)
			}
			lines := strings.SplitAfter(string(data), "\n")
			if len(lines) > 0 && lines[0] != "" {
				lines[0] = "formatted " + lines[0]
			}
			if err := os.WriteFile(name, []byte(strings.Join(lines, "")), 0o644); err != nil {
				os.Exit(2)
			}
		}
	case "executable":
		for _, name := range files {
			if err := os.Chmod(name, 0o755); err != nil {
				os.Exit(2)
			}
		}
	case "delete":
		for _, name := range files {
			if err := os.Remove(name); err != nil {
				os.Exit(2)
			}
		}
	case "revert":
		for _, name := range files {
			if err := os.WriteFile(name, []byte("base\n"), 0o644); err != nil {
				os.Exit(2)
			}
		}
	case "fail":
		for _, name := range files {
			if err := os.WriteFile(name, []byte("corrupt output\n"), 0o644); err != nil {
				os.Exit(2)
			}
		}
		os.Exit(7)
	case "mark":
		helperWriteMarker()
	case "sleep":
		helperWriteMarker()
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func helperWriteMarker() {
	if marker := os.Getenv("RUN_ON_STAGED_HELPER_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte("started"), 0o644)
	}
}

func helperFiles() []string {
	for index, arg := range os.Args {
		if arg == "--" {
			return os.Args[index+1:]
		}
	}
	return nil
}

func helperRunOptions() RunOptions {
	return RunOptions{Stdout: os.Stderr, Stderr: os.Stderr}
}

func helperConfig(mode string, include []string, extraEnv map[string]string) config.Config {
	env := map[string]string{
		helperEnabled:               "1",
		"RUN_ON_STAGED_HELPER_MODE": mode,
	}
	for key, value := range extraEnv {
		env[key] = value
	}
	return config.Config{
		Version: 1,
		RunOnStaged: config.RunOnStaged{
			Concurrency: 4,
			Tasks: []config.RunOnStagedTask{{
				Name:     "helper",
				Include:  include,
				Env:      env,
				Commands: [][]string{{os.Args[0], "-test.run=TestRunOnStagedHelperProcess", "--", "{files}"}},
			}},
		},
	}
}

func writeStagedFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readStagedFile(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func stagePaths(t *testing.T, repo gitx.Repository, names ...string) {
	t.Helper()
	argv := append([]string{"--literal-pathspecs", "add", "--"}, names...)
	runGit(t, repo, argv...)
}

func repoAt(repo gitx.Repository, indexPath string) gitx.Repository {
	copy := repo
	copy.IndexPath = indexPath
	return copy
}

func gitPathOf(t *testing.T, repo gitx.Repository, name string) string {
	t.Helper()
	output := runGit(t, repo, "rev-parse", "--path-format=absolute", "--git-path", name)
	return filepath.Clean(strings.TrimRight(string(output), "\r\n"))
}

func indexOIDAt(t *testing.T, repo gitx.Repository, indexPath, path string) string {
	t.Helper()
	output := runGit(t, repoAt(repo, indexPath), "--literal-pathspecs", "ls-files", "-z", "-s", "--", path)
	for _, record := range strings.Split(string(output), "\x00") {
		if record == "" {
			continue
		}
		tab := strings.IndexByte(record, '\t')
		if tab < 0 {
			continue
		}
		fields := strings.Fields(record[:tab])
		if len(fields) == 3 && record[tab+1:] == path {
			return fields[1]
		}
	}
	return ""
}

func indexContentAt(t *testing.T, repo gitx.Repository, indexPath, path string) string {
	t.Helper()
	oid := indexOIDAt(t, repo, indexPath, path)
	if oid == "" {
		return ""
	}
	return string(runGit(t, repoAt(repo, indexPath), "cat-file", "-p", oid))
}

func identityDiff(t *testing.T, repo gitx.Repository, path string) []byte {
	t.Helper()
	return runGit(t, repo, "--literal-pathspecs", "diff", "--binary", "--no-ext-diff", "--no-textconv", "-U0", "--", path)
}

func stablePatchID(t *testing.T, root string, diff []byte) string {
	t.Helper()
	command := exec.Command("git", "-C", root, "patch-id", "--stable")
	command.Stdin = bytes.NewReader(diff)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git patch-id: %v", err)
	}
	fields := strings.Fields(string(output))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists, want absent: %v", path, err)
	}
}

func transactionEntries(t *testing.T, repo gitx.Repository) []string {
	t.Helper()
	base := gitPathOf(t, repo, "outgit/run-on-staged/txn")
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestRunEmptyAndDryRunAcquireNoLease(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		_ = root
		cfg := helperConfig("format", []string{"**/*.txt"}, nil)

		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if err != nil {
			t.Fatal(err)
		}
		if len(summary.Files) != 0 || len(summary.Tasks) != 0 || len(summary.Restaged) != 0 || summary.RolledBack {
			t.Fatalf("empty summary = %#v", summary)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/lock"))
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/txn"))
	})

	t.Run("dry_run", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "a\n")
		stagePaths(t, repo, "a.txt")
		before := indexContentAt(t, repo, repo.IndexPath, "a.txt")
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
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/lock"))
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/txn"))
	})
}

func TestRunRestagesFormattedOutputAndPreservesUnstagedHunk(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	base := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	formatted := "formatted line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"
	writeStagedFile(t, root, "a.txt", base)
	stagePaths(t, repo, "a.txt")
	writeStagedFile(t, root, "a.txt", base+"unstaged\n")
	originalPatchID := stablePatchID(t, root, identityDiff(t, repo, "a.txt"))

	cfg := helperConfig("format", []string{"**/*.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if err != nil {
		t.Fatal(err)
	}
	if summary.RolledBack {
		t.Fatal("run rolled back on success")
	}
	if !reflect.DeepEqual(summary.Restaged, []string{"a.txt"}) {
		t.Fatalf("Restaged = %q, want [a.txt]", summary.Restaged)
	}
	if summary.Tasks[0].Status != StatusPassed {
		t.Fatalf("task status = %q", summary.Tasks[0].Status)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != formatted {
		t.Fatalf("index content = %q, want %q", got, formatted)
	}
	if got := readStagedFile(t, root, "a.txt"); got != formatted+"unstaged\n" {
		t.Fatalf("worktree = %q, want formatted content plus the unstaged line", got)
	}
	if got := stablePatchID(t, root, identityDiff(t, repo, "a.txt")); got != originalPatchID {
		t.Fatalf("unstaged patch ID = %q, want %q", got, originalPatchID)
	}
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	if entries := transactionEntries(t, repo); len(entries) != 0 {
		t.Fatalf("transaction directories remain: %v", entries)
	}
}

func TestRunFailedTaskRestoresBytesAndCleansUp(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "base\n")
	stagePaths(t, repo, "a.txt")
	beforeOID := indexOIDAt(t, repo, repo.IndexPath, "a.txt")

	cfg := helperConfig("fail", []string{"a.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if err == nil {
		t.Fatal("Run succeeded, want task failure")
	}
	if !summary.RolledBack {
		t.Fatalf("RolledBack = false, want verified rollback; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusFailed {
		t.Fatalf("task summary = %#v, want one failed task", summary.Tasks)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != beforeOID {
		t.Fatalf("index OID = %q, want %q", got, beforeOID)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "base\n" {
		t.Fatalf("worktree = %q, want original bytes", got)
	}
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	if entries := transactionEntries(t, repo); len(entries) != 0 {
		t.Fatalf("transaction directories remain: %v", entries)
	}
}

func TestRunRestoreConflictRollsBackAndCleansUp(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "a\n")
	stagePaths(t, repo, "a.txt")
	writeStagedFile(t, root, "a.txt", "a\nunstaged\n")
	before, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg := helperConfig("delete", []string{"a.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRestoreConflict) || !summary.RolledBack {
		t.Fatalf("Run = %#v, %v; want reconciliation conflict with verified rollback", summary, err)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "a\nunstaged\n" {
		t.Fatalf("worktree = %q, want exact original bytes", got)
	}
	after, err := os.ReadFile(repo.IndexPath)
	if err != nil || string(after) != string(before) {
		t.Fatalf("conflict changed the index: %v", err)
	}
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	if entries := transactionEntries(t, repo); len(entries) != 0 {
		t.Fatalf("transaction directories remain: %v", entries)
	}
	if stashes := runGit(t, repo, "stash", "list"); len(stashes) != 0 {
		t.Fatalf("unexpected stash: %s", stashes)
	}
}

func TestRunReportsModeOnlyRestage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not have a worktree executable bit")
	}
	root, repo := runOnStagedRepository(t)
	runGit(t, repo, "config", "core.filemode", "true")
	writeStagedFile(t, root, "a.txt", "a\n")
	stagePaths(t, repo, "a.txt")
	before := indexOIDAt(t, repo, repo.IndexPath, "a.txt")

	summary, err := Run(context.Background(), repo, helperConfig("executable", []string{"a.txt"}, nil), helperRunOptions())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary.Restaged, []string{"a.txt"}) {
		t.Fatalf("restaged = %v, want [a.txt]", summary.Restaged)
	}
	if got := string(runGit(t, repo, "ls-files", "--stage", "--", "a.txt")); got != "100755 "+before+" 0\ta.txt\n" {
		t.Fatalf("unexpected index entry: %q", got)
	}
}

func TestRunAlternateIndexTransaction(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "default.txt", "default\n")
	stagePaths(t, repo, "default.txt")
	defaultBefore := readStagedFile(t, root, "default.txt")

	alternate := filepath.Join(repo.GitDir, "alt-index")
	runGit(t, repoAt(repo, alternate), "read-tree", "--empty")
	writeStagedFile(t, root, "alt.txt", "alt\n")
	runGit(t, repoAt(repo, alternate), "add", "--", "alt.txt")
	runGit(t, repoAt(repo, alternate), "ls-files", "--", "alt.txt")
	t.Setenv("GIT_INDEX_FILE", alternate)

	cfg := helperConfig("format", []string{"**/*.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary.Files, []string{"alt.txt"}) {
		t.Fatalf("Files = %q", summary.Files)
	}
	if !reflect.DeepEqual(summary.Restaged, []string{"alt.txt"}) {
		t.Fatalf("Restaged = %q", summary.Restaged)
	}
	if got := indexContentAt(t, repo, alternate, "alt.txt"); got != "formatted alt\n" {
		t.Fatalf("alternate index content = %q", got)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "default.txt"); got != defaultBefore {
		t.Fatalf("default index changed: %q -> %q", defaultBefore, got)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "alt.txt"); got != "" {
		t.Fatalf("default index gained alt.txt: %q", got)
	}
	mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
}

func TestRunRestagesOnlyMatchedPaths(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "alpha\n")
	writeStagedFile(t, root, "b.txt", "beta\n")
	stagePaths(t, repo, "a.txt", "b.txt")
	bOID := indexOIDAt(t, repo, repo.IndexPath, "b.txt")

	cfg := helperConfig("format", []string{"a.txt"}, nil)
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary.Files, []string{"a.txt", "b.txt"}) {
		t.Fatalf("Files = %q", summary.Files)
	}
	if !reflect.DeepEqual(summary.Restaged, []string{"a.txt"}) {
		t.Fatalf("Restaged = %q, want [a.txt]", summary.Restaged)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != "formatted alpha\n" {
		t.Fatalf("a.txt index content = %q", got)
	}
	if got := indexOIDAt(t, repo, repo.IndexPath, "b.txt"); got != bOID {
		t.Fatalf("unmatched b.txt index changed: %q -> %q", bOID, got)
	}
	if got := readStagedFile(t, root, "b.txt"); got != "beta\n" {
		t.Fatalf("unmatched b.txt worktree changed: %q", got)
	}
}

func TestRunNoOpAndCanceledOutcomes(t *testing.T) {
	t.Run("noop", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "same\n")
		stagePaths(t, repo, "a.txt")
		before := indexOIDAt(t, repo, repo.IndexPath, "a.txt")

		cfg := helperConfig("noop", []string{"a.txt"}, nil)
		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if err != nil {
			t.Fatal(err)
		}
		if summary.RolledBack {
			t.Fatal("no-op run rolled back")
		}
		if len(summary.Restaged) != 0 {
			t.Fatalf("Restaged = %q, want empty", summary.Restaged)
		}
		if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != before {
			t.Fatalf("no-op changed the index: %q -> %q", before, got)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	})

	t.Run("deletion", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "gone\n")
		stagePaths(t, repo, "a.txt")
		runGit(t, repo, "commit", "-m", "base")
		writeStagedFile(t, root, "a.txt", "gone\nstaged\n")
		stagePaths(t, repo, "a.txt")

		cfg := helperConfig("delete", []string{"a.txt"}, nil)
		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(summary.Restaged, []string{"a.txt"}) {
			t.Fatalf("Restaged = %q, want the deleted path", summary.Restaged)
		}
		if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != "" {
			t.Fatalf("deletion was not staged: index OID = %q", got)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	})

	t.Run("canceled", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "base\n")
		stagePaths(t, repo, "a.txt")
		marker := filepath.Join(t.TempDir(), "started")

		cfg := helperConfig("sleep", []string{"a.txt"}, map[string]string{"RUN_ON_STAGED_HELPER_MARKER": marker})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type outcome struct {
			summary Summary
			err     error
		}
		done := make(chan outcome, 1)
		go func() {
			summary, err := Run(ctx, repo, cfg, helperRunOptions())
			done <- outcome{summary: summary, err: err}
		}()

		waitForMarker(t, marker, 10*time.Second)
		cancel()

		result := <-done
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", result.err)
		}
		if !result.summary.RolledBack {
			t.Fatalf("RolledBack = false, want cancellation rollback; summary = %#v", result.summary)
		}
		for _, task := range result.summary.Tasks {
			if task.Status != StatusCanceled {
				t.Fatalf("task status = %q, want %q", task.Status, StatusCanceled)
			}
		}
		if got := readStagedFile(t, root, "a.txt"); got != "base\n" {
			t.Fatalf("worktree = %q, want original bytes after cancellation", got)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	})
}

func waitForMarker(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("task did not start within %s", timeout)
}
