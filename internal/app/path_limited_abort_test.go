package app

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
)

func TestRecoverAfterCommitMessageHookRejectsPathLimitedCommit(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "outgit")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if out, err := pathLimitedCommand(t, "", "go", "build", "-o", binary, "../../cmd/outgit"); err != nil {
		t.Fatalf("build outgit: %v\n%s", err, out)
	}

	t.Setenv("OUTGIT_SKIP_HOOKS", "0")
	t.Setenv("PATH", filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, alternate := range []bool{false, true} {
		name := "ordinary"
		if alternate {
			name = "alternate"
		}
		t.Run(name, func(t *testing.T) {
			root := initRepository(t)
			run := func(want int, program string, args ...string) []byte {
				t.Helper()
				result, err := pathLimitedCommand(t, root, program, args...)
				if err == nil && want == 0 {
					return result
				}
				if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == want {
					return result
				}
				t.Fatalf("%s %v: want exit %d, got %v\n%s", program, args, want, err, result)
				return nil
			}
			read := func(path string) []byte {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			run(0, "git", "config", "core.hooksPath", ".git/hooks")
			run(0, "git", "config", "user.name", "Fixture")
			run(0, "git", "config", "user.email", "fixture@example.test")
			run(0, "git", "config", "commit.gpgSign", "false")
			writeRepoFile(t, root, "a.txt", "base a\n")
			writeRepoFile(t, root, "b.txt", "base b\n")
			run(0, "git", "add", "a.txt", "b.txt")
			run(0, "git", "commit", "-m", "base")
			head := run(0, "git", "rev-parse", "HEAD")
			defaultIndex := filepath.Join(root, ".git", "index")
			index := defaultIndex
			if alternate {
				index = filepath.Join(t.TempDir(), "alternate-index")
				if err := os.WriteFile(index, read(defaultIndex), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("GIT_INDEX_FILE", index)
			}
			writeRepoFile(t, root, "a.txt", "unformatted\n")
			writeRepoFile(t, root, "b.txt", "unrelated staging\n")
			run(0, "git", "add", "a.txt", "b.txt")
			marker := filepath.Join(t.TempDir(), "pre-commit-runs")
			observationPath := filepath.Join(t.TempDir(), "post-commit-observation.jsonl")
			writeConfig(t, root, fmt.Sprintf(`version: 1
hooks:
  pre-commit:
    - [outgit, run-on-staged]
    - %s
  commit-msg: [%s]
  post-commit: [%s]
run-on-staged:
  tasks:
    - name: format
      include: ["*.txt"]
      commands: [%s]
`, pathLimitedHelperCommand(t, "count", marker), pathLimitedHelperCommand(t, "reject"), pathLimitedHelperCommand(t, "post-commit-observer", observationPath, "0"), pathLimitedHelperCommand(t, "format", "{files}")))
			run(0, binary, "hooks", "install", "pre-commit", "commit-msg", "post-commit")
			out := run(1, "git", "commit", "-m", "aborted", "--", "a.txt")
			if !strings.Contains(string(out), "rejected-message") {
				t.Fatalf("commit failed before the rejecting hook: %s", out)
			}
			work := filepath.Join(root, "a.txt")
			if got := string(read(work)); got != "formatted\n" {
				t.Fatalf("formatter did not run: %q", got)
			}
			staged, ordinary := read(index), read(defaultIndex)
			if got := len(strings.Split(strings.TrimSpace(string(read(marker))), "\n")); got != 1 {
				t.Fatalf("pre-commit user command ran %d times before the abort", got)
			}
			if observations := readObservations(observationPath); len(observations) != 0 {
				t.Fatalf("post-commit user command ran for an aborted commit: %#v", observations)
			}
			journal := filepath.Join(root, ".git", "outgit", "run-on-staged", "journal.json")
			evidence := read(journal)
			out = run(0, binary, "run-on-staged", "recover", "--dry-run", "--json")
			if !bytes.Contains(out, []byte(`"state":"restored"`)) || !bytes.Equal(read(journal), evidence) || string(read(work)) != "formatted\n" {
				t.Fatalf("unexpected dry run or mutation: %s", out)
			}
			out = run(0, binary, "run-on-staged", "recover", "--json")
			if !bytes.Contains(out, []byte(`"state":"restored"`)) || string(read(work)) != "unformatted\n" {
				t.Fatalf("recovery did not restore the worktree: %s", out)
			}
			if !bytes.Equal(staged, read(index)) || !bytes.Equal(ordinary, read(defaultIndex)) || !bytes.Equal(head, run(0, "git", "rev-parse", "HEAD")) {
				t.Fatal("recovery changed a commit or index")
			}
			if got := len(strings.Split(strings.TrimSpace(string(read(marker))), "\n")); got != 1 {
				t.Fatalf("recovery ran the configured pre-commit command: count = %d", got)
			}
			if observations := readObservations(observationPath); len(observations) != 0 {
				t.Fatalf("recovery ran the configured post-commit command: %#v", observations)
			}
			if _, err := os.Stat(journal); !os.IsNotExist(err) {
				t.Fatalf("transaction journal remains after recovery: %v", err)
			}
			if out := run(cli.ExitOK, binary, "run-on-staged", "recover", "--json"); !bytes.Contains(out, []byte(`"state":"none"`)) {
				t.Fatalf("second recovery = %s", out)
			}
		})
	}
}
