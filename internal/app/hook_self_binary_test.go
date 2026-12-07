package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/hooks"
)

const selfBinaryConfig = `version: 1
hooks:
  pre-commit: [[outgit, run-on-staged]]
run-on-staged:
  tasks:
    - name: format
      include: ["*.txt"]
      commands: [[sh, format.sh, "{files}"]]
`

// TestInstalledHookUsesRunningBinaryRegardlessOfPath proves an installed
// pre-commit wrapper keeps literal `outgit` commands on the binary that the
// wrapper already started. Neither a decoy nor a missing `outgit` on PATH may
// change which executable runs, while a normal command still resolves through
// PATH.
func TestInstalledHookUsesRunningBinaryRegardlessOfPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the disposable wrapper scripts use a POSIX shell")
	}
	clearGitEnvironment(t)
	binary := buildSelfBinary(t)

	t.Run("decoy outgit on PATH is ignored", func(t *testing.T) {
		root := selfBinaryRepository(t, binary)
		decoyDir := t.TempDir()
		decoyLog := filepath.Join(t.TempDir(), "decoy.log")
		writeExecutable(t, filepath.Join(decoyDir, "outgit"), "#!/bin/sh\nprintf 'decoy\\n' >> \"$OUTGIT_DECOY_LOG\"\nexit 0\n")
		path := decoyDir + string(os.PathListSeparator) + hookPath(false)

		commitWithHooks(t, root, path, "OUTGIT_DECOY_LOG="+decoyLog)

		assertFormattedCommit(t, root)
		if _, err := os.Stat(decoyLog); !os.IsNotExist(err) {
			logData, _ := os.ReadFile(decoyLog)
			t.Fatalf("PATH decoy ran instead of the wrapper binary: %q (%v)", logData, err)
		}
	})

	t.Run("absent outgit on PATH still runs", func(t *testing.T) {
		root := selfBinaryRepository(t, binary)
		path := hookPath(true)
		if binary := containsExecutable(path, "outgit"); binary != "" {
			t.Fatalf("test PATH unexpectedly contains outgit at %q: %q", binary, path)
		}

		commitWithHooks(t, root, path)

		assertFormattedCommit(t, root)
	})

	t.Run("manual hooks run keeps PATH semantics", func(t *testing.T) {
		root := selfBinaryRepository(t, binary)
		decoyDir := t.TempDir()
		decoyLog := filepath.Join(t.TempDir(), "decoy.log")
		writeExecutable(t, filepath.Join(decoyDir, "outgit"), "#!/bin/sh\nprintf 'decoy\\n' >> \"$OUTGIT_DECOY_LOG\"\nexit 0\n")

		cmd := exec.CommandContext(t.Context(), binary, "--cwd", root, "hooks", "run", "pre-commit")
		cmd.Env = append(os.Environ(),
			"PATH="+decoyDir+string(os.PathListSeparator)+hookPath(false),
			"OUTGIT_DECOY_LOG="+decoyLog,
		)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("manual hooks run: %v\n%s", err, output)
		}
		if _, err := os.Stat(decoyLog); err != nil {
			t.Fatalf("manual hooks run did not resolve outgit through PATH: %v", err)
		}
		if got := readRepoFile(t, root, "a.txt"); got != "changed\n" {
			t.Fatalf("manual hooks run formatted through an unexpected executable: %q", got)
		}
	})
}

func clearGitEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("OUTGIT_SKIP_HOOKS", "")
	t.Setenv("OUTGIT_DECOY_LOG", "")
	t.Setenv("GIT_INDEX_FILE", "")
	if err := os.Unsetenv("GIT_INDEX_FILE"); err != nil {
		t.Fatal(err)
	}
}

func buildSelfBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "outgit")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	output, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../cmd/outgit").CombinedOutput()
	if err != nil {
		t.Fatalf("build outgit: %v\n%s", err, output)
	}
	return binary
}

// selfBinaryRepository creates a disposable repository with an owned
// pre-commit wrapper pointing at binary and one staged text change.
func selfBinaryRepository(t *testing.T, binary string) string {
	t.Helper()
	root := initRepository(t)
	writeRepoFile(t, root, "a.txt", "base\n")
	writeRepoFile(t, root, "format.sh", "printf 'formatted\\n' > \"$1\"\n")
	writeConfig(t, root, selfBinaryConfig)
	runGit(t, root, "config", "core.hooksPath", ".git/hooks")
	runGit(t, root, "add", "--", "a.txt")
	runGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgSign=false", "commit", "-m", "base")

	repo, err := gitx.Discover(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}

	writeRepoFile(t, root, "a.txt", "changed\n")
	runGit(t, root, "add", "--", "a.txt")
	return root
}

// hookPath returns the inherited PATH with an optional filter that removes
// every directory that would resolve the outgit name.
func hookPath(withoutOutgit bool) string {
	var parts []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		if withoutOutgit && findOnPath(dir, "outgit") != "" {
			continue
		}
		parts = append(parts, dir)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func containsExecutable(path, name string) string {
	for _, dir := range filepath.SplitList(path) {
		if found := findOnPath(dir, name); found != "" {
			return found
		}
	}
	return ""
}

func findOnPath(dir, name string) string {
	candidate := filepath.Join(dir, name)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}

func commitWithHooks(t *testing.T, root, path string, extra ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "-C", root,
		"-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgSign=false",
		"commit", "-m", "hooked")
	cmd.Env = append(append(os.Environ(), "PATH="+path), extra...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit with installed hook: %v\n%s", err, output)
	}
}

func assertFormattedCommit(t *testing.T, root string) {
	t.Helper()
	if got := strings.TrimSpace(runGitOutput(t, root, "show", "HEAD:a.txt")); got != "formatted" {
		t.Fatalf("committed a.txt = %q, want the installed hook's formatting", got)
	}
}

func runGitOutput(t *testing.T, root string, args ...string) string {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(output)
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readRepoFile(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
