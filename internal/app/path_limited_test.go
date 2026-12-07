package app

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/hooks"
)

func TestDualInstalledHooksReconcileActualPathLimitedCommit(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "outgit")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if out, err := pathLimitedCommand(t, "", "go", "build", "-o", binary, "../../cmd/outgit"); err != nil {
		t.Fatalf("build outgit: %v\n%s", err, out)
	}
	t.Setenv("GIT_INDEX_FILE", "")
	if err := os.Unsetenv("GIT_INDEX_FILE"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OUTGIT_SKIP_HOOKS", "")
	t.Setenv("PATH", filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, kind := range []string{"real_path_limited", "alternate_path_limited"} {
		t.Run(kind, func(t *testing.T) {
			root := initRepository(t)
			git := func(args ...string) string {
				t.Helper()
				argv := append([]string{"-C", root}, args...)
				out, err := pathLimitedCommand(t, "", "git", argv...)
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return string(out)
			}
			read := func(path string) []byte {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			git("config", "core.hooksPath", ".git/hooks")
			writeRepoFile(t, root, "a.txt", "base a\n")
			writeRepoFile(t, root, "b.txt", "base b\n")
			git("add", "--", "a.txt", "b.txt")
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgSign=false", "commit", "-m", "base")
			repo, err := gitx.Discover(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			defaultIndex := read(repo.IndexPath)
			if kind == "alternate_path_limited" {
				alternate := filepath.Join(t.TempDir(), "alternate-index")
				if err := os.WriteFile(alternate, defaultIndex, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("GIT_INDEX_FILE", alternate)
			}
			writeRepoFile(t, root, "a.txt", "staged a\n")
			writeRepoFile(t, root, "b.txt", "staged b\n")
			git("add", "--", "a.txt", "b.txt")
			git("update-index", "--assume-unchanged", "b.txt")
			unrelated := git("ls-files", "-v", "-s", "--", "b.txt")
			observationPath := filepath.Join(t.TempDir(), "post-commit-observation.jsonl")
			writeConfig(t, root, fmt.Sprintf(`version: 1
hooks:
  pre-commit: [[outgit, run-on-staged]]
  post-commit: [%s]
run-on-staged:
  tasks:
    - name: format
      include: ["*.txt"]
      commands: [%s]
`, pathLimitedHelperCommand(t, "post-commit-observer", observationPath, "9"), pathLimitedHelperCommand(t, "format-observed", "{files}")))
			store := hooks.Store{Repo: &repo}
			if _, err := store.Install(t.Context(), []string{"pre-commit", "post-commit"}, binary, true); err != nil {
				t.Fatal(err)
			}
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgSign=false", "commit", "-m", "limited", "--", "a.txt")
			observations := readObservations(observationPath)
			if len(observations) != 1 || observations[0].Count != 1 {
				t.Fatalf("configured post-commit observations = %#v, want exactly one", observations)
			}
			observation := observations[0]
			if observation.Journal {
				t.Fatal("configured post-commit command observed an unreconciled journal")
			}
			if observation.Work != "formatted a\n" || observation.Head != "formatted a\n" {
				t.Fatalf("post-commit observed work %q and HEAD %q, want the reconciled bytes", observation.Work, observation.Head)
			}
			expectedIndex := repo.IndexPath
			if kind == "alternate_path_limited" {
				expectedIndex = os.Getenv("GIT_INDEX_FILE")
			}
			observedIndex := observation.Index
			if !filepath.IsAbs(observedIndex) {
				observedIndex = filepath.Join(root, observedIndex)
			}
			if !samePhysicalPath(observedIndex, expectedIndex) {
				t.Fatalf("post-commit observed index %q, want the exported %q", observation.Index, expectedIndex)
			}
			observed := strings.Split(strings.TrimSuffix(string(read(filepath.Join(root, "hook-observed"))), "\n"), "\n")
			temp := regexp.MustCompile(`^next-index-[0-9]+\.lock$`)
			if len(observed) != 2 || observed[1] != "a.txt" || !temp.MatchString(filepath.Base(observed[0])) {
				t.Fatalf("formatter effective index and argv = %q", observed)
			}
			if got := git("show", "HEAD:a.txt"); got != "formatted a\n" {
				t.Fatalf("committed a.txt = %q", got)
			}
			if got := git("show", ":a.txt"); got != "formatted a\n" {
				t.Fatalf("destination a.txt = %q", got)
			}
			if got := git("ls-files", "-v", "-s", "--", "b.txt"); got != unrelated {
				t.Fatalf("unrelated staged entry changed: %q -> %q", unrelated, got)
			}
			if got := string(read(filepath.Join(root, "b.txt"))); got != "staged b\n" {
				t.Fatalf("unrelated worktree b.txt changed: %q", got)
			}
			if kind == "alternate_path_limited" && !bytes.Equal(read(repo.IndexPath), defaultIndex) {
				t.Fatal("alternate path-limited commit changed the default index")
			}
			if _, err := os.Stat(filepath.Join(repo.GitDir, "outgit", "run-on-staged", "journal.json")); !os.IsNotExist(err) {
				t.Fatalf("post-commit left the journal: %v", err)
			}
		})
	}
}

// TestPostCommitCleanupDoesNotDependOnYAML corrupts the configuration after the
// pre-commit handoff. The owned native post-commit wrapper must finish cleanup
// from its journal before it tries, and fails, to load configured commands.
func TestPostCommitCleanupDoesNotDependOnYAML(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "outgit")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if out, err := pathLimitedCommand(t, "", "go", "build", "-o", binary, "../../cmd/outgit"); err != nil {
		t.Fatalf("build outgit: %v\n%s", err, out)
	}
	t.Setenv("OUTGIT_SKIP_HOOKS", "")
	t.Setenv("GIT_INDEX_FILE", "")
	if err := os.Unsetenv("GIT_INDEX_FILE"); err != nil {
		t.Fatal(err)
	}

	root := initRepository(t)
	run := func(want int, program string, args ...string) []byte {
		t.Helper()
		out, err := pathLimitedCommand(t, root, program, args...)
		if err == nil && want == 0 {
			return out
		}
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == want {
			return out
		}
		t.Fatalf("%s %v: want exit %d, got %v\n%s", program, args, want, err, out)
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

	run(0, "git", "config", "user.name", "Fixture")
	run(0, "git", "config", "user.email", "fixture@example.test")
	run(0, "git", "config", "commit.gpgSign", "false")
	writeRepoFile(t, root, "a.txt", "base a\n")
	run(0, "git", "add", "a.txt")
	run(0, "git", "commit", "-m", "base")

	configPath := filepath.Join(root, "outgit.yaml")
	marker := filepath.Join(t.TempDir(), "post-commit-dispatched")
	writeConfig(t, root, fmt.Sprintf(`version: 1
hooks:
  pre-commit:
    - [outgit, run-on-staged]
    - %s
  post-commit:
    - %s
run-on-staged:
  tasks:
    - name: format
      include: ["*.txt"]
      commands: [%s]
`, pathLimitedHelperCommand(t, "corrupt", configPath), pathLimitedHelperCommand(t, "marker", marker), pathLimitedHelperCommand(t, "format", "{files}")))

	run(0, binary, "hooks", "install", "pre-commit")
	writeRepoFile(t, root, "a.txt", "unformatted\n")
	run(0, "git", "add", "a.txt")
	output := run(0, "git", "commit", "-m", "limited", "--", "a.txt")

	if got := string(read(filepath.Join(root, "a.txt"))); got != "formatted\n" {
		t.Fatalf("worktree a.txt = %q, want cleanup-formatted content (commit output %s)", got, output)
	}
	if got := string(run(0, "git", "show", "HEAD:a.txt")); got != "formatted\n" {
		t.Fatalf("committed a.txt = %q", got)
	}
	journal := filepath.Join(root, ".git", "outgit", "run-on-staged", "journal.json")
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatalf("journal remains after cleanup: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("configured post-commit command ran despite invalid YAML: %v", err)
	}
	if !strings.Contains(strings.ToLower(string(output)), "configuration") && !strings.Contains(strings.ToLower(string(output)), "outgit") {
		t.Logf("post-commit guidance output: %s", output)
	}
}
