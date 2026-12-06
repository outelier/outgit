package runonstaged

// These tests-only fixtures cover the remaining Run orchestration refusals:
// a failed or empty re-plan under the lease, a failed cleanup rollback, and the
// isolate/start/final-verify boundaries. The re-plan and protected-state refusals
// need a Git command fault, so a portable fixture re-executes this test binary as
// git (or git.exe) from a temp directory and delegates unmatched commands to the
// absolute real Git with a cleaned environment. The isolate refusal uses only
// real filesystem permissions. Every fixture lives in a disposable repository.
//
// Injection is selected by the durable journal phase, never by an absolute Git
// invocation count. The first plan runs before Begin writes a journal, so only the
// under-lease re-plan observes phase "prepared". StartTasks alone observes phase
// "isolating" before its running write, and Verify alone observes "verifying".
// No sleeps or timing races are involved, and no production seam is added.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/outelier/core/execx"
	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/runonstaged/txn"
	"github.com/outelier/outgit/internal/testgit"
)

const (
	runnerFakeGitFixtureEnv      = "OUTGIT_RUNNER_FAKE_GIT"
	runnerFakeGitRealEnv         = "OUTGIT_RUNNER_FAKE_GIT_REAL"
	runnerFakeGitModeEnv         = "OUTGIT_RUNNER_FAKE_GIT_MODE"
	runnerFakeGitMatchEnv        = "OUTGIT_RUNNER_FAKE_GIT_MATCH"
	runnerFakeGitJournalEnv      = "OUTGIT_RUNNER_FAKE_GIT_JOURNAL"
	runnerFakeGitPhaseEnv        = "OUTGIT_RUNNER_FAKE_GIT_PHASE"
	runnerFakeGitOriginalPathEnv = "OUTGIT_RUNNER_FAKE_GIT_ORIGINAL_PATH"
)

var (
	runnerFakeGitOnce sync.Once
	runnerFakeGitDir  string
	runnerFakeGitReal string
	runnerFakeGitErr  error
)

// TestMain handles the re-executed fixture branch only when this binary was
// invoked under the shim name, so an ordinary helper-process child never
// mistakes its test arguments for Git arguments. The fixture is built lazily by
// installRunnerFakeGit.
func TestMain(m *testing.M) {
	if os.Getenv(runnerFakeGitFixtureEnv) == "1" && runnerShimInvocation() {
		os.Exit(runRunnerFakeGit(os.Args[1:]))
	}
	if err := testgit.IsolateHookEnvironment(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if runnerFakeGitDir != "" {
		_ = os.RemoveAll(runnerFakeGitDir)
	}
	os.Exit(code)
}

func runnerShimInvocation() bool {
	name := filepath.Base(os.Args[0])
	return name == "git" || name == "git.exe"
}

func installRunnerFakeGit(t *testing.T, mode string, tokens []string, env map[string]string) {
	t.Helper()
	runnerFakeGitOnce.Do(func() { runnerFakeGitErr = setupRunnerFakeGit() })
	if runnerFakeGitErr != nil {
		t.Fatalf("fake git fixture: %v", runnerFakeGitErr)
	}
	originalPath := os.Getenv("PATH")
	t.Setenv(runnerFakeGitOriginalPathEnv, originalPath)
	t.Setenv("PATH", runnerFakeGitDir+string(os.PathListSeparator)+originalPath)
	t.Setenv(runnerFakeGitFixtureEnv, "1")
	t.Setenv(runnerFakeGitRealEnv, runnerFakeGitReal)
	t.Setenv(runnerFakeGitModeEnv, mode)
	t.Setenv(runnerFakeGitMatchEnv, strings.Join(tokens, "\x1f"))
	for key, value := range env {
		t.Setenv(key, value)
	}
}

func setupRunnerFakeGit() error {
	path, err := exec.LookPath("git")
	if err != nil {
		return err
	}
	runnerFakeGitReal, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "outgit-runner-fake-git-")
	if err != nil {
		return err
	}
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	if err := copyRunnerFile(executable, filepath.Join(dir, name)); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	runnerFakeGitDir = dir
	return nil
}

func copyRunnerFile(source, dest string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func runRunnerFakeGit(args []string) int {
	mode := os.Getenv(runnerFakeGitModeEnv)
	if mode == "" || !runnerTokensMatch(args, strings.Split(os.Getenv(runnerFakeGitMatchEnv), "\x1f")) {
		return delegateRunnerGit(args)
	}
	if !runnerJournalHasPhase(os.Getenv(runnerFakeGitJournalEnv), os.Getenv(runnerFakeGitPhaseEnv)) {
		return delegateRunnerGit(args)
	}
	switch mode {
	case "fail":
		fmt.Fprintln(os.Stderr, "injected git failure")
		return 1
	case "empty":
		return 0
	case "corrupt", "empty-corrupt":
		index := os.Getenv("GIT_INDEX_FILE")
		if index == "" {
			fmt.Fprintln(os.Stderr, "fake git: no effective index to corrupt")
			return 1
		}
		file, err := os.OpenFile(index, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fake git corrupt index: %v\n", err)
			return 1
		}
		_, writeErr := file.Write([]byte("injected-index-drift"))
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			fmt.Fprintf(os.Stderr, "fake git corrupt index: %v %v\n", writeErr, closeErr)
			return 1
		}
		if mode == "empty-corrupt" {
			return 0
		}
		return 1
	case "wrong-head":
		if _, err := fmt.Fprintln(os.Stdout, "0123456789abcdef0123456789abcdef01234567"); err != nil {
			return 1
		}
		return 0
	case "journal-dir":
		journal := os.Getenv(runnerFakeGitJournalEnv)
		if journal == "" {
			fmt.Fprintln(os.Stderr, "fake git: no journal path to obstruct")
			return 1
		}
		if err := os.RemoveAll(journal); err != nil {
			fmt.Fprintf(os.Stderr, "fake git obstruct journal: %v\n", err)
			return 1
		}
		if err := os.Mkdir(journal, 0o700); err != nil {
			fmt.Fprintf(os.Stderr, "fake git obstruct journal: %v\n", err)
			return 1
		}
		return delegateRunnerGit(args)
	}
	return delegateRunnerGit(args)
}

func runnerTokensMatch(args, tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	for start := 0; start+len(tokens) <= len(args); start++ {
		matched := true
		for offset, token := range tokens {
			if args[start+offset] != token {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func runnerJournalHasPhase(path, want string) bool {
	if path == "" || want == "" {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var journal struct {
		Phase string `json:"phase"`
	}
	if err := json.Unmarshal(data, &journal); err != nil {
		return false
	}
	return journal.Phase == want
}

func delegateRunnerGit(args []string) int {
	command := exec.Command(os.Getenv(runnerFakeGitRealEnv), args...)
	command.Env = runnerDelegatedEnv()
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "fake git: %v\n", err)
		return 1
	}
	return 0
}

// runnerDelegatedEnv removes every fixture key and restores the pre-fixture PATH
// so delegated real Git and its children see a normal repository environment.
func runnerDelegatedEnv() []string {
	env := os.Environ()
	result := make([]string, 0, len(env))
	for _, entry := range env {
		key := entry
		if index := strings.IndexByte(entry, '='); index >= 0 {
			key = entry[:index]
		}
		if key == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			continue
		}
		if runnerFixtureEnvKey(key) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, "PATH="+os.Getenv(runnerFakeGitOriginalPathEnv))
}

func runnerFixtureEnvKey(key string) bool {
	for _, candidate := range []string{
		runnerFakeGitFixtureEnv,
		runnerFakeGitRealEnv,
		runnerFakeGitModeEnv,
		runnerFakeGitMatchEnv,
		runnerFakeGitJournalEnv,
		runnerFakeGitPhaseEnv,
		runnerFakeGitOriginalPathEnv,
	} {
		if key == candidate || (runtime.GOOS == "windows" && strings.EqualFold(key, candidate)) {
			return true
		}
	}
	return false
}

func readRunnerJournal(t *testing.T, repo gitx.Repository) txn.Journal {
	t.Helper()
	path := gitPathOf(t, repo, "outgit/run-on-staged/journal.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var journal txn.Journal
	if err := json.Unmarshal(data, &journal); err != nil {
		t.Fatalf("parse journal: %v", err)
	}
	return journal
}

func requireRunnerBackup(t *testing.T, repo gitx.Repository, want []byte) {
	t.Helper()
	entries := transactionEntries(t, repo)
	if len(entries) != 1 {
		t.Fatalf("transaction entries = %v, want one retained directory", entries)
	}
	path := filepath.Join(gitPathOf(t, repo, "outgit/run-on-staged/txn"), entries[0], "index.backup")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read index backup: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("index.backup = %q, want the original index bytes %q", got, want)
	}
}

func runnerFakeGitEnv(t *testing.T, repo gitx.Repository, phase string) map[string]string {
	t.Helper()
	return map[string]string{
		runnerFakeGitJournalEnv: gitPathOf(t, repo, "outgit/run-on-staged/journal.json"),
		runnerFakeGitPhaseEnv:   phase,
	}
}

// TestRunReplanFailureUnderLease covers the error returned by the plan
// revalidation that runs after the lease is held. A successful cleanup rollback
// returns the distinct injected plan error; a failed rollback returns the
// recovery error and retains the journal, original index backup, index drift,
// and worktree.
func TestRunReplanFailureUnderLease(t *testing.T) {
	t.Run("rollback_succeeds", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "staged\n")
		stagePaths(t, repo, "a.txt")
		indexBefore := indexOIDAt(t, repo, repo.IndexPath, "a.txt")
		marker := filepath.Join(t.TempDir(), "started")

		cfg := helperConfig("mark", []string{"a.txt"}, map[string]string{"RUN_ON_STAGED_HELPER_MARKER": marker})
		installRunnerFakeGit(t, "fail", []string{"diff", "--cached"}, runnerFakeGitEnv(t, repo, txn.PhasePrepared))

		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if err == nil {
			t.Fatal("Run succeeded, want the re-plan Git failure")
		}
		if errors.Is(err, txn.ErrRecoveryRequired) {
			t.Fatalf("Run error = %v, want the original plan failure", err)
		}
		var exitErr *execx.ExitError
		if !errors.As(err, &exitErr) || exitErr.Code != 1 || !strings.Contains(err.Error(), "injected git failure") {
			t.Fatalf("Run error = %v, want the injected Git discovery failure", err)
		}
		if len(summary.Files) != 0 || len(summary.Tasks) != 0 || summary.RolledBack {
			t.Fatalf("summary = %#v", summary)
		}
		mustNotExist(t, marker)
		if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != indexBefore {
			t.Fatalf("index changed: %q -> %q", indexBefore, got)
		}
		if got := readStagedFile(t, root, "a.txt"); got != "staged\n" {
			t.Fatalf("worktree = %q", got)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
		if entries := transactionEntries(t, repo); len(entries) != 0 {
			t.Fatalf("transaction directories remain: %v", entries)
		}
	})

	t.Run("rollback_fails_retains_evidence", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "staged\n")
		stagePaths(t, repo, "a.txt")
		indexBefore, err := os.ReadFile(repo.IndexPath)
		if err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(t.TempDir(), "started")

		cfg := helperConfig("mark", []string{"a.txt"}, map[string]string{"RUN_ON_STAGED_HELPER_MARKER": marker})
		installRunnerFakeGit(t, "corrupt", []string{"diff", "--cached"}, runnerFakeGitEnv(t, repo, txn.PhasePrepared))

		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if !errors.Is(err, txn.ErrRecoveryRequired) || !strings.Contains(err.Error(), "effective index changed outside the transaction") {
			t.Fatalf("Run error = %v, want the index-drift recovery refusal", err)
		}
		if len(summary.Files) != 0 || len(summary.Tasks) != 0 || summary.RolledBack {
			t.Fatalf("summary = %#v", summary)
		}
		mustNotExist(t, marker)
		indexAfter, readErr := os.ReadFile(repo.IndexPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(indexAfter) == string(indexBefore) || !strings.Contains(string(indexAfter), "injected-index-drift") {
			t.Fatal("injected index drift was not preserved")
		}
		if got := readStagedFile(t, root, "a.txt"); got != "staged\n" {
			t.Fatalf("worktree = %q", got)
		}
		journal := readRunnerJournal(t, repo)
		if journal.Phase != txn.PhasePrepared {
			t.Fatalf("journal phase = %q, want %q", journal.Phase, txn.PhasePrepared)
		}
		requireRunnerBackup(t, repo, indexBefore)
	})
}

// TestRunReplanEmptyUnderLease covers the revalidation returning no tasks while
// the lease is already held. A clean rollback succeeds without running anything;
// a failed rollback retains the journal, original index backup, and index drift.
func TestRunReplanEmptyUnderLease(t *testing.T) {
	t.Run("rollback_succeeds", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "staged\n")
		stagePaths(t, repo, "a.txt")
		indexBefore := indexOIDAt(t, repo, repo.IndexPath, "a.txt")
		marker := filepath.Join(t.TempDir(), "started")

		cfg := helperConfig("mark", []string{"a.txt"}, map[string]string{"RUN_ON_STAGED_HELPER_MARKER": marker})
		installRunnerFakeGit(t, "empty", []string{"diff", "--cached"}, runnerFakeGitEnv(t, repo, txn.PhasePrepared))

		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if err != nil {
			t.Fatal(err)
		}
		if len(summary.Files) != 0 || len(summary.Tasks) != 0 || summary.RolledBack {
			t.Fatalf("summary = %#v, want the empty re-plan", summary)
		}
		mustNotExist(t, marker)
		if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != indexBefore {
			t.Fatalf("index changed: %q -> %q", indexBefore, got)
		}
		if got := readStagedFile(t, root, "a.txt"); got != "staged\n" {
			t.Fatalf("worktree = %q", got)
		}
		mustNotExist(t, gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
		if entries := transactionEntries(t, repo); len(entries) != 0 {
			t.Fatalf("transaction directories remain: %v", entries)
		}
	})

	t.Run("rollback_fails_retains_evidence", func(t *testing.T) {
		root, repo := runOnStagedRepository(t)
		writeStagedFile(t, root, "a.txt", "staged\n")
		stagePaths(t, repo, "a.txt")
		indexBefore, err := os.ReadFile(repo.IndexPath)
		if err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(t.TempDir(), "started")

		cfg := helperConfig("mark", []string{"a.txt"}, map[string]string{"RUN_ON_STAGED_HELPER_MARKER": marker})
		installRunnerFakeGit(t, "empty-corrupt", []string{"diff", "--cached"}, runnerFakeGitEnv(t, repo, txn.PhasePrepared))

		summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
		if !errors.Is(err, txn.ErrRecoveryRequired) || !strings.Contains(err.Error(), "effective index changed outside the transaction") {
			t.Fatalf("Run error = %v, want the index-drift recovery refusal", err)
		}
		if len(summary.Files) != 0 || len(summary.Tasks) != 0 || summary.RolledBack {
			t.Fatalf("summary = %#v", summary)
		}
		mustNotExist(t, marker)
		indexAfter, readErr := os.ReadFile(repo.IndexPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(indexAfter) == string(indexBefore) || !strings.Contains(string(indexAfter), "injected-index-drift") {
			t.Fatal("injected index drift was not preserved")
		}
		if got := readStagedFile(t, root, "a.txt"); got != "staged\n" {
			t.Fatalf("worktree = %q", got)
		}
		journal := readRunnerJournal(t, repo)
		if journal.Phase != txn.PhasePrepared {
			t.Fatalf("journal phase = %q, want %q", journal.Phase, txn.PhasePrepared)
		}
		requireRunnerBackup(t, repo, indexBefore)
	})
}

// TestRunIsolateFailureRetainsRecoveryData makes the worktree root read-only
// before the run. Prepare reads the worktree successfully, then IsolateUnstaged
// cannot publish the staged base for the partially staged path. No task may run.
func TestRunIsolateFailureRetainsRecoveryData(t *testing.T) {
	requireWritableDirectory(t)
	root, repo := runOnStagedRepository(t)
	stagePartialFile(t, root, repo, "a.txt", "staged\n", "staged\nunstaged\n")
	indexBefore := indexOIDAt(t, repo, repo.IndexPath, "a.txt")
	indexBytes, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "started")

	chmodPath(root, 0o555)
	t.Cleanup(func() { chmodPath(root, 0o755) })

	cfg := helperConfig("mark", []string{"a.txt"}, map[string]string{"RUN_ON_STAGED_HELPER_MARKER": marker})
	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
	}
	if !reflect.DeepEqual(summary.Files, []string{"a.txt"}) || len(summary.Tasks) != 0 || summary.RolledBack {
		t.Fatalf("summary = %#v, want the computed plan without tasks or rollback", summary)
	}
	mustNotExist(t, marker)
	if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != indexBefore {
		t.Fatalf("index changed: %q -> %q", indexBefore, got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "staged\nunstaged\n" {
		t.Fatalf("worktree = %q, want the untouched partial file", got)
	}
	journal := readRunnerJournal(t, repo)
	if journal.Phase != txn.PhaseIsolating {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, txn.PhaseIsolating)
	}
	requireRunnerBackup(t, repo, indexBytes)
}

// TestRunStartTasksFailureRetainsRecoveryData injects protected HEAD drift while
// the journal is at phase "isolating", which only StartTasks observes. StartTasks
// refuses before the running journal is written, so no task is launched.
func TestRunStartTasksFailureRetainsRecoveryData(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "staged\n")
	stagePaths(t, repo, "a.txt")
	indexBefore := indexOIDAt(t, repo, repo.IndexPath, "a.txt")
	indexBytes, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "started")

	cfg := helperConfig("mark", []string{"a.txt"}, map[string]string{"RUN_ON_STAGED_HELPER_MARKER": marker})
	installRunnerFakeGit(t, "wrong-head", []string{"rev-parse", "--verify", "HEAD^{commit}"}, runnerFakeGitEnv(t, repo, txn.PhaseIsolating))

	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) || !strings.Contains(err.Error(), "HEAD changed") {
		t.Fatalf("Run error = %v, want the injected HEAD-drift refusal", err)
	}
	if !reflect.DeepEqual(summary.Files, []string{"a.txt"}) || len(summary.Tasks) != 0 || summary.RolledBack {
		t.Fatalf("summary = %#v, want the computed plan without tasks or rollback", summary)
	}
	mustNotExist(t, marker)
	if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != indexBefore {
		t.Fatalf("index changed: %q -> %q", indexBefore, got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "staged\n" {
		t.Fatalf("worktree = %q", got)
	}
	journal := readRunnerJournal(t, repo)
	if journal.Phase != txn.PhaseIsolating {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, txn.PhaseIsolating)
	}
	requireRunnerBackup(t, repo, indexBytes)
}

// TestRunVerifyFailureRetainsRecoveryData injects protected HEAD drift while the
// journal is at phase "verifying", which only Verify observes. The restaged index
// and restored worktree are retained because verification refused.
func TestRunVerifyFailureRetainsRecoveryData(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "staged\n")
	stagePaths(t, repo, "a.txt")
	indexBytes, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}

	// The helper task child re-executes this test binary; disable the fake Git
	// fixture there so it runs as an ordinary helper process even without the
	// shim-name guard.
	cfg := helperConfig("format", []string{"a.txt"}, map[string]string{runnerFakeGitFixtureEnv: "0"})
	installRunnerFakeGit(t, "wrong-head", []string{"rev-parse", "--verify", "HEAD^{commit}"}, runnerFakeGitEnv(t, repo, txn.PhaseVerifying))

	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) || !strings.Contains(err.Error(), "HEAD changed") {
		t.Fatalf("Run error = %v, want the injected HEAD-drift refusal", err)
	}
	if summary.RolledBack {
		t.Fatalf("RolledBack = true, want retention; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusPassed {
		t.Fatalf("task summary = %#v, want one passed task", summary.Tasks)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != "formatted staged\n" {
		t.Fatalf("index content = %q, want the verified restage", got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "formatted staged\n" {
		t.Fatalf("worktree = %q", got)
	}
	journal := readRunnerJournal(t, repo)
	if journal.Phase != txn.PhaseVerifying {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, txn.PhaseVerifying)
	}
	requireRunnerBackup(t, repo, indexBytes)
}

// TestRunRestageFailureRetainsRecoveryData injects a Git failure for the
// restaging add after the journal reaches phase "restaging". That failure is a
// recovery refusal, not a restore conflict, so Run returns it without attempting
// the pre-restage rollback: the journal, the original index backup, the original
// index entry, and the task's worktree output are all preserved.
func TestRunRestageFailureRetainsRecoveryData(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "staged\n")
	stagePaths(t, repo, "a.txt")
	indexBytes, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg := helperConfig("format", []string{"a.txt"}, map[string]string{runnerFakeGitFixtureEnv: "0"})
	installRunnerFakeGit(t, "fail", []string{"add"}, runnerFakeGitEnv(t, repo, txn.PhaseRestaging))

	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want ErrRecoveryRequired", err)
	}
	if errors.Is(err, txn.ErrRestoreConflict) {
		t.Fatalf("Run error = %v, want no restore conflict", err)
	}
	if !strings.Contains(err.Error(), "restage matched paths") || !strings.Contains(err.Error(), "injected git failure") {
		t.Fatalf("Run error = %v, want the injected restage failure", err)
	}
	if summary.RolledBack {
		t.Fatalf("RolledBack = true, want retention; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusPassed {
		t.Fatalf("task summary = %#v, want one passed task", summary.Tasks)
	}
	if len(summary.Restaged) != 0 {
		t.Fatalf("Restaged = %q, want none", summary.Restaged)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != "staged\n" {
		t.Fatalf("index content = %q, want the untouched original", got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "formatted staged\n" {
		t.Fatalf("worktree = %q, want the task output", got)
	}
	journal := readRunnerJournal(t, repo)
	if journal.Phase != txn.PhaseRestaging {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, txn.PhaseRestaging)
	}
	requireRunnerBackup(t, repo, indexBytes)
}

// TestRunIsolateGitFailureRetainsRecoveryData injects a private-object Git
// failure while the journal is at phase "isolating", which only IsolateUnstaged
// observes. The staged base is never published, so no task starts and the
// original index and worktree stay untouched.
func TestRunIsolateGitFailureRetainsRecoveryData(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	stagePartialFile(t, root, repo, "a.txt", "staged\n", "staged\nunstaged\n")
	indexBefore := indexOIDAt(t, repo, repo.IndexPath, "a.txt")
	marker := filepath.Join(t.TempDir(), "started")

	cfg := helperConfig("mark", []string{"a.txt"}, map[string]string{"RUN_ON_STAGED_HELPER_MARKER": marker})
	installRunnerFakeGit(t, "fail", []string{"cat-file"}, runnerFakeGitEnv(t, repo, txn.PhaseIsolating))

	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) || !strings.Contains(err.Error(), "isolate unstaged path") {
		t.Fatalf("Run error = %v, want the injected isolate failure", err)
	}
	if !reflect.DeepEqual(summary.Files, []string{"a.txt"}) || len(summary.Tasks) != 0 || summary.RolledBack {
		t.Fatalf("summary = %#v, want the computed plan without tasks or rollback", summary)
	}
	mustNotExist(t, marker)
	if got := indexOIDAt(t, repo, repo.IndexPath, "a.txt"); got != indexBefore {
		t.Fatalf("index changed: %q -> %q", indexBefore, got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "staged\nunstaged\n" {
		t.Fatalf("worktree = %q, want the untouched partial file", got)
	}
	journal := readRunnerJournal(t, repo)
	if journal.Phase != txn.PhaseIsolating {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, txn.PhaseIsolating)
	}
}

// TestRunRestoreGitFailureRetainsRecoveryData injects a private-object Git
// failure while the journal is at phase "restoring", which only RestoreUnstaged
// observes. Restaging already succeeded, so the verified staged content is
// retained while the prepared postimage is never published.
func TestRunRestoreGitFailureRetainsRecoveryData(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	stagePartialFile(t, root, repo, "a.txt", "alpha\nbeta\ngamma\n", "alpha\nbeta\ngamma\nunstaged\n")

	cfg := helperConfig("format", []string{"a.txt"}, map[string]string{runnerFakeGitFixtureEnv: "0"})
	installRunnerFakeGit(t, "fail", []string{"cat-file"}, runnerFakeGitEnv(t, repo, txn.PhaseRestoring))

	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if !errors.Is(err, txn.ErrRecoveryRequired) || !strings.Contains(err.Error(), "restore prepared postimage") {
		t.Fatalf("Run error = %v, want the injected restore failure", err)
	}
	// Restore the real Git for the post-run assertions; this test injects on
	// cat-file, which the index inspection helpers also use.
	t.Setenv("PATH", os.Getenv(runnerFakeGitOriginalPathEnv))
	if summary.RolledBack {
		t.Fatalf("RolledBack = true, want retention; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusPassed {
		t.Fatalf("task summary = %#v, want one passed task", summary.Tasks)
	}
	if len(summary.Restaged) != 0 {
		t.Fatalf("Restaged = %q, want none before the restored postimage", summary.Restaged)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != "formatted alpha\nbeta\ngamma\n" {
		t.Fatalf("index content = %q, want the verified restage", got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "formatted alpha\nbeta\ngamma\n" {
		t.Fatalf("worktree = %q, want the task output without the unstaged suffix", got)
	}
	journal := readRunnerJournal(t, repo)
	if journal.Phase != txn.PhaseRestoring {
		t.Fatalf("journal phase = %q, want %q", journal.Phase, txn.PhaseRestoring)
	}
}

// TestRunCommitJournalFailureRetainsRecoveryData obstructs the journal path
// when Commit rechecks protected state at phase "verifying". Verify has already
// finished without persisting again, so its success is unaffected; Commit fails
// to publish the committed journal and retains the verified recovery data.
func TestRunCommitJournalFailureRetainsRecoveryData(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	writeStagedFile(t, root, "a.txt", "staged\n")
	stagePaths(t, repo, "a.txt")

	cfg := helperConfig("format", []string{"a.txt"}, map[string]string{runnerFakeGitFixtureEnv: "0"})
	installRunnerFakeGit(t, "journal-dir", []string{"rev-parse", "--verify", "HEAD^{commit}"}, runnerFakeGitEnv(t, repo, txn.PhaseVerifying))

	summary, err := Run(context.Background(), repo, cfg, helperRunOptions())
	if err == nil || errors.Is(err, txn.ErrRecoveryRequired) {
		t.Fatalf("Run error = %v, want the injected committed-journal failure", err)
	}
	if summary.RolledBack {
		t.Fatalf("RolledBack = true, want committed retention; summary = %#v", summary)
	}
	if len(summary.Tasks) != 1 || summary.Tasks[0].Status != StatusPassed {
		t.Fatalf("task summary = %#v, want one passed task", summary.Tasks)
	}
	if !reflect.DeepEqual(summary.Restaged, []string{"a.txt"}) {
		t.Fatalf("Restaged = %q, want [a.txt]", summary.Restaged)
	}
	if got := indexContentAt(t, repo, repo.IndexPath, "a.txt"); got != "formatted staged\n" {
		t.Fatalf("index content = %q, want the verified restage", got)
	}
	if got := readStagedFile(t, root, "a.txt"); got != "formatted staged\n" {
		t.Fatalf("worktree = %q, want the verified worktree", got)
	}
	info, err := os.Lstat(gitPathOf(t, repo, "outgit/run-on-staged/journal.json"))
	if err != nil {
		t.Fatalf("journal path was removed: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("journal path mode = %v, want the injected obstruction directory", info.Mode())
	}
}
