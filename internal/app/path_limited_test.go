package app

import (
	"bytes"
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
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../cmd/outgit").CombinedOutput(); err != nil {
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
				out, err := exec.CommandContext(t.Context(), "git", argv...).CombinedOutput()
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
			writeConfig(t, root, `version: 1
hooks:
  pre-commit: [[outgit, run-on-staged]]
run-on-staged:
  tasks:
    - name: format
      include: ["*.txt"]
      commands: [[sh, format.sh, "{files}"]]
`)
			writeRepoFile(t, root, "format.sh", "printf '%s\\n' \"$GIT_INDEX_FILE\" \"$@\" > hook-observed\nprintf 'formatted a\\n' > \"$1\"\n")
			store := hooks.Store{Repo: &repo}
			if _, err := store.Install(t.Context(), []string{"pre-commit"}, binary); err != nil {
				t.Fatal(err)
			}
			if _, err := store.InstallCompanion(t.Context(), hooks.CompanionPostCommit, binary); err != nil {
				t.Fatal(err)
			}
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgSign=false", "commit", "-m", "limited", "--", "a.txt")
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
			if kind == "alternate_path_limited" && !bytes.Equal(read(repo.IndexPath), defaultIndex) {
				t.Fatal("alternate path-limited commit changed the default index")
			}
			if _, err := os.Stat(filepath.Join(repo.GitDir, "outgit", "run-on-staged", "journal.json")); !os.IsNotExist(err) {
				t.Fatalf("companion left the journal: %v", err)
			}
		})
	}
}
