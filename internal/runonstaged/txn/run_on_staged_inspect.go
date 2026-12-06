package txn

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/outelier/core/gitx"
)

var temporaryIndexName = regexp.MustCompile(`^next-index-[0-9]+\.lock$`)

func temporaryCommitPath(repo gitx.Repository, path string) bool {
	return temporaryIndexName.MatchString(filepath.Base(path)) && sameFileOrPath(filepath.Dir(path), repo.GitDir)
}

func exportedIndex(root, value string) string {
	if !filepath.IsAbs(value) {
		value = filepath.Join(root, value)
	}
	return filepath.Clean(value)
}

// EffectiveIndexPath also handles explicit relative exports from a nested cwd.
func EffectiveIndexPath(repo gitx.Repository) string {
	if raw := os.Getenv("GIT_INDEX_FILE"); raw != "" {
		return exportedIndex(repo.Root, raw)
	}
	return filepath.Clean(repo.IndexPath)
}

// CheckTemporaryCommitIndex accepts Git's effective pre-commit index only, not
// any prepared parent lock or standalone file whose name happens to match.
func CheckTemporaryCommitIndex(repo gitx.Repository) error {
	path := EffectiveIndexPath(repo)
	if os.Getenv("OUTGIT_INTERNAL_PRE_COMMIT") != "1" || os.Getenv("GIT_INDEX_FILE") == "" || !temporaryCommitPath(repo, path) {
		return recoveryf("effective index %q is a Git temporary or lock file; only the owned pre-commit hook may use Git's temporary commit index", path)
	}
	if err := checkIndexFile(path); err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		return recoveryf("Git temporary commit index %q is unavailable: %v", path, err)
	}
	return nil
}

// Compare parent directories, not file inodes: renaming a Git lock over one
// hardlinked spelling does not update a different hardlinked spelling.
func sameIndexLocation(a, b string) bool {
	return filepath.Base(a) == filepath.Base(b) && sameFileOrPath(filepath.Dir(a), filepath.Dir(b))
}

// IsLockPath includes temporary commit indexes; callers must distinguish the
// verified pre-commit case from an actual lock file before opening one.
func IsLockPath(path string) bool {
	return strings.HasSuffix(strings.ToLower(filepath.Base(path)), ".lock")
}
