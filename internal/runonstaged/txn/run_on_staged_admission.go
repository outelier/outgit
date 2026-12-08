package txn

// Admission guards the metadata directories Begin may write below. Git may
// report a physical Git directory through a symlink alias, so the anchor itself
// is resolved once; every component below that anchor must be a real directory.
// Nothing here creates, removes, rewrites, or reads the contents of a refused
// path.

import (
	"errors"
	"os"
	"path/filepath"

	"strings"

	"github.com/outelier/core/gitx"
)

// admitMetadataLayout confirms that every requested metadata root is a
// physical descendant of the per-worktree Git directory. repo.GitDir may be an
// alias; roots that resolve outside the physical anchor, or that pass through a
// symlink, junction, or other reparse point, are refused with ErrRecoveryRequired.
func admitMetadataLayout(repo gitx.Repository, roots ...string) error {
	anchor, err := filepath.EvalSymlinks(repo.GitDir)
	if err != nil {
		return recoveryf("resolve physical Git metadata directory %q: %v", repo.GitDir, err)
	}
	for _, root := range roots {
		relative, err := metadataRelativePath(repo.GitDir, anchor, root)
		if err != nil {
			return err
		}
		if err := validatePhysicalDirectories(anchor, relative); err != nil {
			return err
		}
	}
	return nil
}

// metadataRelativePath maps a Git-resolved path back onto the physical anchor.
// Git may return either the configured spelling or the canonical physical
// spelling, so both bases are tried lexically before the path is refused.
func metadataRelativePath(gitDir, anchor, path string) (string, error) {
	for _, base := range []string{gitDir, anchor} {
		relative, err := filepath.Rel(base, path)
		if err == nil && filepath.IsLocal(relative) && relative != "." {
			return relative, nil
		}
	}
	return "", recoveryf("Git metadata path %q escapes the physical Git directory %q", path, anchor)
}

// validatePhysicalDirectories walks only the existing prefix of relative. A
// missing component stops the walk because nothing below it can exist yet. A
// symlink, junction, reparse point, or non-directory fails closed.
func validatePhysicalDirectories(anchor, relative string) error {
	current := anchor
	for _, part := range strings.Split(filepath.ToSlash(relative), "/") {
		if part == "" {
			return recoveryf("directory path %q has an empty component", relative)
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return recoveryf("inspect directory %q: %v", current, err)
		}
		if err := validateDirectoryMode(current, info.Mode()); err != nil {
			return err
		}
	}
	return nil
}

// validateDirectoryMode fails closed for a symlink, junction, reparse point, or
// any entry that is not a real directory.
func validateDirectoryMode(path string, mode os.FileMode) error {
	if mode&os.ModeSymlink != 0 || mode&os.ModeIrregular != 0 {
		return recoveryf("directory path %q is a symlink, junction, or reparse point", path)
	}
	if !mode.IsDir() {
		return recoveryf("path %q is not a directory", path)
	}
	return nil
}

// refuseStrandedTransactions fails closed when the transaction root contains any
// entry but no journal. An entry belongs to some run id, not necessarily this
// one, and Begin never deletes or repairs it.
func refuseStrandedTransactions(txnRoot string) error {
	entries, err := os.ReadDir(txnRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return recoveryf("read transaction directory %q: %v", txnRoot, err)
	}
	if len(entries) == 0 {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return recoveryf("transaction directory %q contains stranded entries (%s) without a journal; run outgit run-on-staged recover", txnRoot, strings.Join(names, ", "))
}
