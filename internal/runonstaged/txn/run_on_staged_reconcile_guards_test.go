package txn

// These tests-only fixtures cover the remaining deterministic command-failure,
// private-object corruption, and postimage-publication guards in reconcile.go.
// A portable fixture re-executes the test binary as git (or git.exe) from a
// temp directory and delegates every unmatched command to the absolute real
// Git with argv and inherited streams. Every fixture lives in a disposable
// repository or temp directory. No branch is forced through an OS-only fault
// the runtime cannot reproduce.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/outelier/outgit/internal/testgit"
)

const (
	fakeGitFixtureEnv    = "OUTGIT_TEST_FAKE_GIT"
	fakeGitRealEnv       = "OUTGIT_TEST_FAKE_GIT_REAL"
	fakeGitModeEnv       = "OUTGIT_TEST_FAKE_GIT_MODE"
	fakeGitMatchEnv      = "OUTGIT_TEST_FAKE_GIT_MATCH"
	fakeGitOIDEnv        = "OUTGIT_FAKE_GIT_OID"
	fakeGitDriftEnv      = "OUTGIT_FAKE_GIT_DRIFT"
	fakeGitCounterEnv    = "OUTGIT_FAKE_GIT_COUNTER"
	fakeGitCountEnv      = "OUTGIT_FAKE_GIT_COUNT"
	fakeGitChmodEnv      = "OUTGIT_FAKE_GIT_CHMOD"
	fakeGitChmodPathEnv  = "OUTGIT_FAKE_GIT_CHMOD_PATH"
	fakeGitPathOutputEnv = "OUTGIT_FAKE_GIT_PATH_OUTPUT"
	fakeGitExitEnv       = "OUTGIT_FAKE_GIT_EXIT"
	fakeGitOriginalPath  = "OUTGIT_FAKE_GIT_ORIGINAL_PATH"
	fakeGitSealFileEnv   = "OUTGIT_FAKE_GIT_SEAL_FILE"
	fakeGitSealDirEnv    = "OUTGIT_FAKE_GIT_SEAL_DIR"
)

var (
	fakeGitExecutableDir string
	fakeGitReal          string
	fakeGitSetupErr      error
)

// TestMain builds the portable Git fixture once before running the suite. When
// this binary is re-executed as the fixture, it handles Git arguments instead.
// Tests are never run from that branch, and no production code is involved.
func TestMain(m *testing.M) {
	if os.Getenv(fakeGitFixtureEnv) == "1" {
		os.Exit(runFakeGit(os.Args[1:]))
	}
	if err := testgit.IsolateHookEnvironment(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeGitReal, fakeGitSetupErr = resolveRealGit()
	if fakeGitSetupErr == nil {
		fakeGitExecutableDir, fakeGitSetupErr = copyTestExecutable()
	}
	if fakeGitSetupErr == nil {
		fakeGitSetupErr = prepareFixtureSeeds()
	}
	if fakeGitSetupErr != nil {
		fmt.Fprintln(os.Stderr, fakeGitSetupErr)
		os.Exit(1)
	}
	code := m.Run()
	cleanupFixtureSeeds()
	if fakeGitExecutableDir != "" {
		_ = os.RemoveAll(fakeGitExecutableDir)
	}
	os.Exit(code)
}

func resolveRealGit() (string, error) {
	path, err := exec.LookPath("git")
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

func copyTestExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "outgit-fake-git-")
	if err != nil {
		return "", err
	}
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	if err := copyFile(executable, filepath.Join(dir, name)); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func copyFile(source, dest string) error {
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

// fakeGitMatcher matches exact argument tokens, so paths with spaces stay safe,
// or a path fragment when a dynamic argument must be selected.
type fakeGitMatcher struct {
	tokens   []string
	contains string
}

func fakeGitCommand(tokens ...string) fakeGitMatcher {
	return fakeGitMatcher{tokens: tokens}
}

func fakeGitPath(fragment string) fakeGitMatcher {
	return fakeGitMatcher{contains: fragment}
}

func (m fakeGitMatcher) encode() string {
	if m.contains != "" {
		return "s:" + m.contains
	}
	return "t:" + strings.Join(m.tokens, "\x1f")
}

func decodeFakeGitMatcher(value string) (fakeGitMatcher, bool) {
	switch {
	case strings.HasPrefix(value, "s:"):
		return fakeGitPath(value[2:]), true
	case strings.HasPrefix(value, "t:"):
		return fakeGitCommand(strings.Split(value[2:], "\x1f")...), true
	default:
		return fakeGitMatcher{}, false
	}
}

func (m fakeGitMatcher) matches(args []string) bool {
	if m.contains != "" {
		for _, arg := range args {
			if strings.Contains(arg, m.contains) {
				return true
			}
		}
		return false
	}
	if len(m.tokens) == 0 {
		return false
	}
	for start := 0; start+len(m.tokens) <= len(args); start++ {
		matched := true
		for offset, token := range m.tokens {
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

// installFakeGit prepends the re-executed fixture to PATH. mode selects the
// injected outcome; env adds fixture-only variables. Tests that call this helper
// stay sequential because Setenv affects the whole process; t.Setenv restores
// PATH and every variable at the end of the test.
func installFakeGit(t *testing.T, mode string, matcher fakeGitMatcher, env map[string]string) {
	t.Helper()
	if fakeGitSetupErr != nil {
		t.Fatalf("fake git fixture: %v", fakeGitSetupErr)
	}
	originalPath := os.Getenv("PATH")
	t.Setenv(fakeGitOriginalPath, originalPath)
	t.Setenv("PATH", fakeGitExecutableDir+string(os.PathListSeparator)+originalPath)
	t.Setenv(fakeGitFixtureEnv, "1")
	t.Setenv(fakeGitRealEnv, fakeGitReal)
	t.Setenv(fakeGitModeEnv, mode)
	t.Setenv(fakeGitMatchEnv, matcher.encode())
	for key, value := range env {
		t.Setenv(key, value)
	}
}

func runFakeGit(args []string) int {
	mode := os.Getenv(fakeGitModeEnv)
	matcher, ok := decodeFakeGitMatcher(os.Getenv(fakeGitMatchEnv))
	if !ok || mode == "" || !matcher.matches(args) {
		return delegateGit(args)
	}
	switch mode {
	case "fail":
		fmt.Fprintln(os.Stderr, "injected git failure")
		return 1
	case "empty":
		return 0
	case "duplicate-index-entry":
		record := "100644 " + strings.Repeat("1", 40) + " 0\ta.txt\x00"
		return fakeGitOutput(record + record)
	case "wait-for-index-abort":
		if err := os.WriteFile(os.Getenv(fakeGitDriftEnv), nil, 0o600); err != nil {
			return 1
		}
		input, err := io.ReadAll(os.Stdin)
		if err != nil || string(input) != "!\x00" {
			return 1
		}
		return 128
	case "wrong-bytes":
		return fakeGitOutput("injected wrong bytes\n")
	case "bogus-oid":
		return fakeGitOutput(os.Getenv(fakeGitOIDEnv) + "\n")
	case "nonboolean":
		return fakeGitOutput("maybe\n")
	case "path":
		return fakeGitOutput(os.Getenv(fakeGitPathOutputEnv) + "\n")
	case "exit":
		if value, err := strconv.Atoi(os.Getenv(fakeGitExitEnv)); err == nil {
			return value
		}
		return 1
	case "unmatched-diff":
		return fakeGitOutput("unrelated.txt")
	case "drift":
		if path := os.Getenv(fakeGitDriftEnv); path != "" {
			if err := os.WriteFile(path, []byte("injected drift\n"), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "fake git drift: %v\n", err)
				return 1
			}
		}
	case "fail-at", "bogus-at", "chmod-at", "obstruct-at", "seal-at":
		target := 2
		if value, err := strconv.Atoi(os.Getenv(fakeGitCountEnv)); err == nil && value > 0 {
			target = value
		}
		counterPath := os.Getenv(fakeGitCounterEnv)
		count := 0
		if data, err := os.ReadFile(counterPath); err == nil {
			count, _ = strconv.Atoi(string(data))
		}
		count++
		if err := os.WriteFile(counterPath, []byte(strconv.Itoa(count)), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "fake git counter: %v\n", err)
			return 1
		}
		if count == target {
			switch mode {
			case "fail-at":
				fmt.Fprintln(os.Stderr, "injected git failure")
				return 1
			case "bogus-at":
				return fakeGitOutput(os.Getenv(fakeGitOIDEnv) + "\n")
			case "chmod-at":
				perm, err := strconv.ParseUint(os.Getenv(fakeGitChmodEnv), 8, 32)
				if err != nil {
					fmt.Fprintf(os.Stderr, "fake git chmod: %v\n", err)
					return 1
				}
				if err := os.Chmod(os.Getenv(fakeGitChmodPathEnv), os.FileMode(perm)); err != nil {
					fmt.Fprintf(os.Stderr, "fake git chmod: %v\n", err)
					return 1
				}
			case "obstruct-at":
				// Delegate first so the matched command returns its real output,
				// then replace the effective index with a directory so the next
				// direct read of that path fails. The fixture is disposable and no
				// live index is involved.
				if code := delegateGit(args); code != 0 {
					return code
				}
				index := os.Getenv("GIT_INDEX_FILE")
				if index == "" {
					fmt.Fprintln(os.Stderr, "fake git obstruct: GIT_INDEX_FILE is empty")
					return 1
				}
				if err := os.Remove(index); err != nil {
					fmt.Fprintf(os.Stderr, "fake git obstruct: %v\n", err)
					return 1
				}
				if err := os.Mkdir(index, 0o700); err != nil {
					fmt.Fprintf(os.Stderr, "fake git obstruct: %v\n", err)
					return 1
				}
				return 0
			case "seal-at":
				// Make the journal file read-only and its directory unwritable so
				// the next publication fails on every host: Windows refuses to
				// rename over a read-only destination, and Unix refuses to create
				// the temporary in an unwritable directory. The matched command
				// still delegates to the real Git below.
				if err := os.Chmod(os.Getenv(fakeGitSealFileEnv), 0o444); err != nil {
					fmt.Fprintf(os.Stderr, "fake git seal file: %v\n", err)
					return 1
				}
				if err := os.Chmod(os.Getenv(fakeGitSealDirEnv), 0o555); err != nil {
					fmt.Fprintf(os.Stderr, "fake git seal dir: %v\n", err)
					return 1
				}
			}
		}
	}
	return delegateGit(args)
}

func fakeGitOutput(value string) int {
	if _, err := os.Stdout.WriteString(value); err != nil {
		return 1
	}
	return 0
}

// delegatedEnv removes every fixture key and restores the pre-fixture PATH so a
// delegated real Git and its children see a normal repository environment.
func delegatedEnv() []string {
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
		if fixtureEnvKey(key) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, "PATH="+os.Getenv(fakeGitOriginalPath))
}

func fixtureEnvKey(key string) bool {
	for _, candidate := range []string{
		fakeGitFixtureEnv,
		fakeGitRealEnv,
		fakeGitModeEnv,
		fakeGitMatchEnv,
		fakeGitOIDEnv,
		fakeGitDriftEnv,
		fakeGitCounterEnv,
		fakeGitCountEnv,
		fakeGitChmodEnv,
		fakeGitChmodPathEnv,
		fakeGitPathOutputEnv,
		fakeGitExitEnv,
		fakeGitOriginalPath,
		fakeGitSealFileEnv,
		fakeGitSealDirEnv,
	} {
		if key == candidate || (runtime.GOOS == "windows" && strings.EqualFold(key, candidate)) {
			return true
		}
	}
	return false
}

func delegateGit(args []string) int {
	command := exec.Command(os.Getenv(fakeGitRealEnv), args...)
	command.Env = delegatedEnv()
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

// requirePlainErrorIs asserts the underlying failure is exactly target and not
// a recovery refusal, so environment-fault tests do not pass on any error.
func requirePlainErrorIs(t *testing.T, err, target error) {
	t.Helper()
	if err == nil {
		t.Fatalf("operation succeeded, want %v", target)
	}
	if errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want the underlying failure, not recovery", err)
	}
	if !errors.Is(err, target) {
		t.Fatalf("error = %v, want %v", err, target)
	}
}

func indexSnapshot(t *testing.T, txn *Transaction) string {
	t.Helper()
	hash, err := hashFile(txn.Repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func requireIndexSHA(t *testing.T, txn *Transaction, want string) {
	t.Helper()
	if got := indexSnapshot(t, txn); got != want {
		t.Fatalf("effective index changed: %s -> %s", want, got)
	}
}

func TestReconcileObjectStoreRejectsEmptyObjectIDs(t *testing.T) {
	ctx := context.Background()

	t.Run("raw object ID", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "empty-raw-object-id")
		writeTestFile(t, root, "a.txt", "base\n")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "empty", fakeGitCommand("hash-object"), nil)

		if _, err := txn.rawOID(ctx, "a.txt", false); err == nil {
			t.Fatal("rawOID accepted empty Git output")
		} else {
			requirePlainFailure(t, err, "empty object ID")
		}
		requireIndexSHA(t, txn, indexBefore)
		if got := readTestFile(t, root, "a.txt"); got != "base\n" {
			t.Fatalf("worktree = %q, want untouched", got)
		}
	})

	t.Run("filtered object ID", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "empty-filtered-object-id")
		writeTestFile(t, root, "a.txt", "base\n")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "empty", fakeGitCommand("hash-object"), nil)

		if _, err := txn.filteredOID(ctx, "a.txt", filepath.Join(root, "a.txt")); err == nil {
			t.Fatal("filteredOID accepted empty Git output")
		} else {
			requirePlainFailure(t, err, "empty object ID")
		}
		requireIndexSHA(t, txn, indexBefore)
	})
}

func TestMaterializeBlobRejectsCorruptPrivatePostimage(t *testing.T) {
	ctx := context.Background()

	newMaterializeFixture := func(t *testing.T, id string) (*Transaction, string, string) {
		t.Helper()
		txn, root := startReconcileTransaction(t, id)
		writeTestFile(t, root, "source.txt", "postimage\n")
		oid, err := txn.rawOID(ctx, "source.txt", true)
		if err != nil {
			t.Fatal(err)
		}
		return txn, root, oid
	}

	t.Run("fingerprint command fails", func(t *testing.T) {
		txn, _, oid := newMaterializeFixture(t, "materialize-hash-failure")
		dest := filepath.Join(txn.reconcileDir(), "materialized.raw")
		installFakeGit(t, "fail", fakeGitCommand("hash-object"), nil)

		requirePlainFailure(t, txn.materializeBlob(ctx, oid, dest), "injected git failure")
		if data, err := os.ReadFile(dest); err != nil || string(data) != "postimage\n" {
			t.Fatalf("materialized bytes = %q, %v; want the streamed blob", data, err)
		}
	})

	t.Run("streamed bytes do not match the object ID", func(t *testing.T) {
		txn, _, oid := newMaterializeFixture(t, "materialize-mismatched-bytes")
		dest := filepath.Join(txn.reconcileDir(), "mismatched.raw")
		installFakeGit(t, "wrong-bytes", fakeGitCommand("cat-file", "blob"), nil)

		requireRecovery(t, txn.materializeBlob(ctx, oid, dest), "want")
		if data, err := os.ReadFile(dest); err != nil || string(data) != "injected wrong bytes\n" {
			t.Fatalf("materialized bytes = %q, %v; want the injected corruption", data, err)
		}
	})
}

func TestCaptureOriginalsRefusesUnsyncedPrivateBlob(t *testing.T) {
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, "capture-unsynced-private-blob")
	writeTestFile(t, root, "a.txt", "base\n")
	txn.matched = []string{"a.txt"}
	indexBefore := indexSnapshot(t, txn)

	installFakeGit(t, "bogus-oid", fakeGitCommand("hash-object", "-w"), map[string]string{
		"OUTGIT_FAKE_GIT_OID": zeroOID(),
	})
	requirePlainErrorIs(t, txn.captureOriginals(ctx, map[string]string{"a.txt": zeroOID()}), fs.ErrNotExist)
	requireIndexSHA(t, txn, indexBefore)
	if got := readTestFile(t, root, "a.txt"); got != "base\n" {
		t.Fatalf("worktree = %q, want untouched", got)
	}
}

func TestPreparePartialsRefusesCorruptCheckedOutBase(t *testing.T) {
	ctx := context.Background()

	stagePartial := func(t *testing.T, id string) (*Transaction, string, map[string]IndexEntry) {
		t.Helper()
		txn, root := startReconcileTransaction(t, id)
		writeTestFile(t, root, "a.txt", "staged\n")
		stage(t, *txn.Repo, "a.txt")
		writeTestFile(t, root, "a.txt", "staged\nunstaged\n")
		return txn, root, map[string]IndexEntry{"a.txt": {Mode: "100644"}}
	}

	t.Run("diff names no matched partial", func(t *testing.T) {
		txn, root, entries := stagePartial(t, "partials-unmatched-diff")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "unmatched-diff", fakeGitCommand("diff", "--name-only"), nil)

		partials, err := txn.preparePartials(ctx, []string{"a.txt"}, entries, map[string]string{"a.txt": zeroOID()})
		if err != nil || partials != nil {
			t.Fatalf("preparePartials = %v, %v; want nil, nil", partials, err)
		}
		requireIndexSHA(t, txn, indexBefore)
		if got := readTestFile(t, root, "a.txt"); got != "staged\nunstaged\n" {
			t.Fatalf("worktree = %q, want untouched", got)
		}
	})

	t.Run("checkout-index command fails", func(t *testing.T) {
		txn, _, entries := stagePartial(t, "partials-checkout-failure")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "fail", fakeGitCommand("checkout-index", "--force"), nil)

		_, err := txn.preparePartials(ctx, []string{"a.txt"}, entries, map[string]string{"a.txt": zeroOID()})
		requirePlainFailure(t, err, "materialize staged base")
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("staged base fingerprint fails", func(t *testing.T) {
		txn, _, entries := stagePartial(t, "partials-base-fingerprint")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "fail", fakeGitCommand("hash-object", "-w"), nil)

		_, err := txn.preparePartials(ctx, []string{"a.txt"}, entries, map[string]string{"a.txt": zeroOID()})
		requirePlainFailure(t, err, "fingerprint staged base")
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("staged base cannot be synced durably", func(t *testing.T) {
		txn, _, entries := stagePartial(t, "partials-base-sync")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "bogus-oid", fakeGitCommand("hash-object", "-w"), map[string]string{
			"OUTGIT_FAKE_GIT_OID": zeroOID(),
		})

		_, err := txn.preparePartials(ctx, []string{"a.txt"}, entries, map[string]string{"a.txt": zeroOID()})
		requirePlainErrorIs(t, err, fs.ErrNotExist)
		requireIndexSHA(t, txn, indexBefore)
	})
}

func TestPrepareCandidatesRefusesCorruptPrivatePostimage(t *testing.T) {
	ctx := context.Background()

	candidateFixture := func(t *testing.T, id string) (*Transaction, string, PartialRecord, string) {
		t.Helper()
		txn, root := startReconcileTransaction(t, id)
		writeTestFile(t, root, "a.txt", "one\nTWO\nthree\n")
		writeTestFile(t, root, "base.raw", "one\ntwo\nthree\n")
		writeTestFile(t, root, "original.raw", "one\ntwo\nthree\nfour\n")
		taskOID, err := txn.rawOID(ctx, "a.txt", true)
		if err != nil {
			t.Fatal(err)
		}
		baseOID, err := txn.rawOID(ctx, "base.raw", true)
		if err != nil {
			t.Fatal(err)
		}
		originalOID, err := txn.rawOID(ctx, "original.raw", true)
		if err != nil {
			t.Fatal(err)
		}
		partial := PartialRecord{
			Path:         "a.txt",
			BaseFile:     filepath.Join(root, "base.raw"),
			BaseOID:      baseOID,
			OriginalFile: filepath.Join(root, "original.raw"),
			OriginalOID:  originalOID,
		}
		return txn, root, partial, taskOID
	}

	t.Run("task output cannot be synced", func(t *testing.T) {
		txn, root, partial, _ := candidateFixture(t, "candidates-task-sync")
		txn.partials = []PartialRecord{partial}
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "bogus-oid", fakeGitCommand("hash-object", "-w"), map[string]string{
			"OUTGIT_FAKE_GIT_OID": zeroOID(),
		})

		requirePlainErrorIs(t, txn.prepareCandidates(ctx, map[string]string{"a.txt": zeroOID()}), fs.ErrNotExist)
		requireIndexSHA(t, txn, indexBefore)
		if got := readTestFile(t, root, "a.txt"); got != "one\nTWO\nthree\n" {
			t.Fatalf("worktree = %q, want untouched task output", got)
		}
	})

	t.Run("candidate fingerprint fails", func(t *testing.T) {
		txn, _, partial, taskOID := candidateFixture(t, "candidates-fingerprint")
		txn.partials = []PartialRecord{partial}
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "fail", fakeGitPath(filepath.Join("reconcile", "candidate")), nil)

		requirePlainFailure(t, txn.prepareCandidates(ctx, map[string]string{"a.txt": taskOID}), "fingerprint candidate")
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("candidate cannot be synced", func(t *testing.T) {
		txn, _, partial, taskOID := candidateFixture(t, "candidates-sync")
		txn.partials = []PartialRecord{partial}
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "bogus-oid", fakeGitPath(filepath.Join("reconcile", "candidate")), map[string]string{
			"OUTGIT_FAKE_GIT_OID": zeroOID(),
		})

		requirePlainErrorIs(t, txn.prepareCandidates(ctx, map[string]string{"a.txt": taskOID}), fs.ErrNotExist)
		requireIndexSHA(t, txn, indexBefore)
	})
}

func TestSnapshotWorktreeReportsUnreadableMatchedPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce POSIX directory permissions")
	}
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, "snapshot-unreadable-path")
	writeTestFile(t, root, "sub/a.txt", "base\n")
	sub := filepath.Join(root, "sub")
	if err := os.Chmod(sub, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
	if _, err := os.Lstat(filepath.Join(sub, "a.txt")); err == nil {
		t.Skip("process can still stat through the directory; permissions are not enforced")
	}

	_, err := txn.snapshotWorktree(ctx, []string{"sub/a.txt"})
	requirePlainErrorIs(t, err, fs.ErrPermission)
}

func TestFileModeRespectedRejectsNonBooleanValue(t *testing.T) {
	ctx := context.Background()
	txn, _ := startReconcileTransaction(t, "filemode-nonboolean")
	installFakeGit(t, "nonboolean", fakeGitCommand("core.filemode"), nil)

	// The Unix rule is exercised through the platform seam so it runs on every
	// host; the caller's native Windows short-circuit never queries Git for
	// core.filemode.
	requireRecovery(t, func() error {
		_, err := txn.fileModeRespectedFor(ctx, "linux")
		return err
	}(), "not a boolean")
}

func restoreBlobFixture(t *testing.T, id string) (*Transaction, string, string) {
	t.Helper()
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, id)
	writeTestFile(t, root, "source.txt", "postimage\n")
	oid, err := txn.rawOID(ctx, "source.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	return txn, root, oid
}

func TestRestoreBlobRefusesFailedPublication(t *testing.T) {
	ctx := context.Background()

	t.Run("private blob stream fails", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-stream-failure")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "fail", fakeGitCommand("cat-file", "blob"), nil)

		requirePlainFailure(t, txn.restoreBlob(ctx, oid, "out.txt", 0o644, ""), "injected git failure")
		if _, err := os.Lstat(filepath.Join(root, "out.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination grew on a refused publication: %v", err)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("temporary postimage cannot be fingerprinted", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-temp-fingerprint-failure")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "fail", fakeGitPath(".run-on-staged-restore-"), nil)

		requirePlainFailure(t, txn.restoreBlob(ctx, oid, "out.txt", 0o644, ""), "injected git failure")
		if _, err := os.Lstat(filepath.Join(root, "out.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination grew on a refused publication: %v", err)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("temporary postimage does not match its object ID", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-temp-mismatch")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "bogus-oid", fakeGitPath(".run-on-staged-restore-"), map[string]string{
			"OUTGIT_FAKE_GIT_OID": zeroOID(),
		})

		requireRecovery(t, txn.restoreBlob(ctx, oid, "out.txt", 0o644, ""), "restore temp")
		if _, err := os.Lstat(filepath.Join(root, "out.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination grew on a refused publication: %v", err)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("destination fingerprint fails", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-destination-fingerprint")
		writeTestFile(t, root, "target.txt", "current\n")
		currentOID, err := txn.rawOID(ctx, "target.txt", false)
		if err != nil {
			t.Fatal(err)
		}
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "fail", fakeGitPath("target.txt"), nil)

		requirePlainFailure(t, txn.restoreBlob(ctx, oid, "target.txt", 0o644, currentOID), "injected git failure")
		if got := readTestFile(t, root, "target.txt"); got != "current\n" {
			t.Fatalf("destination = %q, want untouched", got)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("destination drifts while the postimage streams", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-destination-drift")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "drift", fakeGitCommand("cat-file", "blob"), map[string]string{
			"OUTGIT_FAKE_GIT_DRIFT": filepath.Join(root, "out.txt"),
		})

		requireRecovery(t, txn.restoreBlob(ctx, oid, "out.txt", 0o644, ""), "checkpoint recorded it absent")
		if got := readTestFile(t, root, "out.txt"); got != "injected drift\n" {
			t.Fatalf("destination = %q, want the foreign drift preserved", got)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("published worktree cannot be re-fingerprinted", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-published-fingerprint")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "fail-at", fakeGitCommand("hash-object"), map[string]string{
			"OUTGIT_FAKE_GIT_COUNT":      "2",
			"OUTGIT_FAKE_GIT_COUNTER":    filepath.Join(t.TempDir(), "count"),
			"OUTGIT_FAKE_GIT_OID":        zeroOID(),
			"OUTGIT_FAKE_GIT_CHMOD":      "600",
			"OUTGIT_FAKE_GIT_CHMOD_PATH": filepath.Join(root, "out.txt"),
		})

		requirePlainFailure(t, txn.restoreBlob(ctx, oid, "out.txt", 0o644, ""), "injected git failure")
		if got := readTestFile(t, root, "out.txt"); got != "postimage\n" {
			t.Fatalf("published worktree = %q, want the full postimage", got)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("published worktree object ID differs", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-published-mismatch")
		indexBefore := indexSnapshot(t, txn)
		installFakeGit(t, "bogus-at", fakeGitCommand("hash-object"), map[string]string{
			"OUTGIT_FAKE_GIT_COUNT":   "2",
			"OUTGIT_FAKE_GIT_COUNTER": filepath.Join(t.TempDir(), "count"),
			"OUTGIT_FAKE_GIT_OID":     zeroOID(),
		})

		requireRecovery(t, txn.restoreBlob(ctx, oid, "out.txt", 0o644, ""), "restored worktree")
		if got := readTestFile(t, root, "out.txt"); got != "postimage\n" {
			t.Fatalf("published worktree = %q, want the full postimage", got)
		}
		requireIndexSHA(t, txn, indexBefore)
	})

	t.Run("published worktree permissions differ", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-published-permissions")
		indexBefore := indexSnapshot(t, txn)
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "out.txt"), 0o644) })
		installFakeGit(t, "chmod-at", fakeGitCommand("hash-object"), map[string]string{
			"OUTGIT_FAKE_GIT_COUNT":      "2",
			"OUTGIT_FAKE_GIT_COUNTER":    filepath.Join(t.TempDir(), "count"),
			"OUTGIT_FAKE_GIT_CHMOD":      "444",
			"OUTGIT_FAKE_GIT_CHMOD_PATH": filepath.Join(root, "out.txt"),
		})

		requireRecovery(t, txn.restoreBlob(ctx, oid, "out.txt", 0o644, ""), "permissions")
		if got := readTestFile(t, root, "out.txt"); got != "postimage\n" {
			t.Fatalf("published worktree = %q, want the full postimage", got)
		}
		requireIndexSHA(t, txn, indexBefore)
	})
}

func TestRestoreBlobRefusesUnpreparedDestination(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce POSIX directory permissions")
	}
	ctx := context.Background()

	t.Run("replacement directory cannot be created", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-mkdir-failure")
		if err := os.Chmod(root, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
		probe := filepath.Join(root, ".coverage-write-probe")
		if err := os.WriteFile(probe, []byte("probe\n"), 0o600); err == nil {
			_ = os.Remove(probe)
			t.Skip("process can still write; directory permissions are not enforced")
		}

		requirePlainErrorIs(t, txn.restoreBlob(ctx, oid, "newdir/out.txt", 0o644, ""), fs.ErrPermission)
		if _, err := os.Lstat(filepath.Join(root, "newdir")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination directory appeared on a refused publication: %v", err)
		}
	})

	t.Run("temporary file cannot be created", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-temp-create-failure")
		writeTestFile(t, root, "pub/existing.txt", "existing\n")
		existingOID, err := txn.rawOID(ctx, "pub/existing.txt", false)
		if err != nil {
			t.Fatal(err)
		}
		pub := filepath.Join(root, "pub")
		if err := os.Chmod(pub, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(pub, 0o755) })
		if err := os.WriteFile(filepath.Join(pub, ".coverage-write-probe"), []byte("probe\n"), 0o600); err == nil {
			_ = os.Remove(filepath.Join(pub, ".coverage-write-probe"))
			t.Skip("process can still write; directory permissions are not enforced")
		}

		requirePlainErrorIs(t, txn.restoreBlob(ctx, oid, "pub/existing.txt", 0o644, existingOID), fs.ErrPermission)
		if got := readTestFile(t, root, "pub/existing.txt"); got != "existing\n" {
			t.Fatalf("destination = %q, want untouched", got)
		}
	})
}

func TestRestoreOriginalWorktreeRejectsInvalidPermissionRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, "restore-original-permission-record")
	writeTestFile(t, root, "a.txt", "original\n")
	oid, err := txn.rawOID(ctx, "a.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	txn.matched = []string{"a.txt"}
	txn.Original.Worktree = map[string]string{"a.txt": oid}
	txn.Original.Perms = map[string]string{}
	txn.Verified.Worktree = map[string]string{"a.txt": oid}
	indexBefore := indexSnapshot(t, txn)

	requireRecovery(t, txn.restoreOriginalWorktree(ctx), "no recorded permission")
	requireIndexSHA(t, txn, indexBefore)
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("worktree = %q, want untouched", got)
	}
}

func TestRestoreOriginalWorktreeReportsWorktreeObservationFailure(t *testing.T) {
	ctx := context.Background()
	txn, root := startReconcileTransaction(t, "restore-original-observation-failure")
	writeTestFile(t, root, "a.txt", "original\n")
	oid, err := txn.rawOID(ctx, "a.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	txn.matched = []string{"a.txt"}
	txn.Original.Worktree = map[string]string{"a.txt": oid}
	txn.Original.Perms = map[string]string{"a.txt": encodePerm(info.Mode())}
	txn.Verified.Worktree = map[string]string{"a.txt": oid}
	indexBefore := indexSnapshot(t, txn)
	installFakeGit(t, "fail", fakeGitCommand("hash-object"), nil)

	requirePlainFailure(t, txn.restoreOriginalWorktree(ctx), "injected git failure")
	requireIndexSHA(t, txn, indexBefore)
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("worktree = %q, want untouched", got)
	}
}

func TestWorktreeMatchesReportsUnreadableOrUnhashablePath(t *testing.T) {
	ctx := context.Background()

	t.Run("unreadable path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not enforce POSIX directory permissions")
		}
		txn, root := startReconcileTransaction(t, "worktree-matches-unreadable")
		writeTestFile(t, root, "sub/a.txt", "base\n")
		sub := filepath.Join(root, "sub")
		if err := os.Chmod(sub, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
		if _, err := os.Lstat(filepath.Join(sub, "a.txt")); err == nil {
			t.Skip("process can still stat through the directory; permissions are not enforced")
		}

		_, err := txn.worktreeMatches(ctx, "sub/a.txt", zeroOID(), 0o644)
		requirePlainErrorIs(t, err, fs.ErrPermission)
	})

	t.Run("unhashable path", func(t *testing.T) {
		txn, root := startReconcileTransaction(t, "worktree-matches-unhashable")
		writeTestFile(t, root, "a.txt", "base\n")
		info, err := os.Stat(filepath.Join(root, "a.txt"))
		if err != nil {
			t.Fatal(err)
		}
		installFakeGit(t, "fail", fakeGitCommand("hash-object"), nil)

		_, err = txn.worktreeMatches(ctx, "a.txt", zeroOID(), recordPerm(info.Mode()))
		requirePlainFailure(t, err, "injected git failure")
	})
}
