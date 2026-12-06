package txn

// The lifecycle fixtures rebuild the same disposable repository for every
// subtest, and each Git startup is expensive on native arm64 runners. Build each
// repository shape once in TestMain, then copy it for every fixture. Copying
// keeps each fixture isolated without spending Git processes on init, add, and
// the initial commit.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

// fixtureSeed describes one reusable repository shape. files are written before
// Git stages them; commit records them in an initial commit.
type fixtureSeed struct {
	files  map[string]string
	commit bool
	root   string
}

var (
	// seedStagedOriginal is the prepared, uncommitted shape used by phasePrepared.
	seedStagedOriginal = &fixtureSeed{files: map[string]string{
		"a.txt": "original\n",
		"b.txt": "unrelated\n",
	}}
	// seedStagedRestage is the uncommitted shape used by interruptedRestage.
	seedStagedRestage = &fixtureSeed{files: map[string]string{
		"a.txt": "staged\n",
		"b.txt": "unrelated staged\n",
	}}
	// seedCommittedOriginal is the committed single-file shape used by the
	// begin, restage, and verified fixtures.
	seedCommittedOriginal = &fixtureSeed{files: map[string]string{
		"a.txt": "original\n",
	}, commit: true}
	// seedCommittedBase is the committed two-file shape used by the abort fixture.
	seedCommittedBase = &fixtureSeed{files: map[string]string{
		"a.txt": "base\n",
		"b.txt": "base\n",
	}, commit: true}

	fixtureSeeds = []*fixtureSeed{
		seedStagedOriginal,
		seedStagedRestage,
		seedCommittedOriginal,
		seedCommittedBase,
	}
)

// prepareFixtureSeeds materializes every shape. TestMain calls it before any
// test can change the environment the fixture Git commands inherit.
func prepareFixtureSeeds() error {
	for _, seed := range fixtureSeeds {
		if err := materializeFixtureSeed(seed); err != nil {
			cleanupFixtureSeeds()
			return err
		}
	}
	return nil
}

func cleanupFixtureSeeds() {
	for _, seed := range fixtureSeeds {
		if seed.root != "" {
			_ = os.RemoveAll(seed.root)
			seed.root = ""
		}
	}
}

func materializeFixtureSeed(seed *fixtureSeed) error {
	root, err := os.MkdirTemp("", "ogs-")
	if err != nil {
		return err
	}
	seed.root = root
	if err := runSeedGit(root, "init", "--quiet", "--template=", root); err != nil {
		return err
	}
	config, err := os.OpenFile(filepath.Join(root, ".git", "config"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	_, writeErr := config.WriteString("\n[user]\n\tname = Outgit Test Fixture\n\temail = fixture@outgit.invalid\n[core]\n\tautocrlf = false\n\tlongpaths = true\n")
	if err := errors.Join(writeErr, config.Close()); err != nil {
		return err
	}

	names := make([]string, 0, len(seed.files))
	for name := range seed.files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(seed.files[name]), 0o644); err != nil {
			return err
		}
	}
	add := append([]string{"--literal-pathspecs", "add", "--"}, names...)
	if err := runSeedGit(root, add...); err != nil {
		return err
	}
	if seed.commit {
		if err := runSeedGit(root, "commit", "--quiet", "--no-gpg-sign", "-m", "base"); err != nil {
			return err
		}
	}
	return nil
}

func runSeedGit(root string, argv ...string) error {
	args := append([]string{"--no-optional-locks", "-C", root}, argv...)
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Env = seedEnvironment()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v: %w\n%s", argv, err, out)
	}
	return nil
}

// seedEnvironment drops inherited Git repository variables so a seed always
// targets its own temporary repository.
func seedEnvironment() []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, "GIT_TERMINAL_PROMPT=0")
}

// seedRepository copies a prepared fixture into a short-lived directory and
// returns the repository rooted there.
func seedRepository(t *testing.T, seed *fixtureSeed) (string, gitx.Repository) {
	t.Helper()
	if seed.root == "" {
		t.Fatalf("fixture seed was not prepared")
	}
	dir := txnTempDir(t)
	if err := os.CopyFS(dir, os.DirFS(seed.root)); err != nil {
		t.Fatalf("copy fixture seed: %v", err)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(root, ".git")
	repo := gitx.Repository{Root: root, GitDir: gitDir, IndexPath: filepath.Join(gitDir, "index")}
	// Copying gives every file a new inode and timestamp, so refresh the index
	// stat cache before a transaction records its digest.
	runGit(t, repo, "update-index", "--refresh")
	return dir, repo
}
