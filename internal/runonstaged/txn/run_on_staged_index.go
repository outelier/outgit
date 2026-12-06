package txn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/outelier/core/gitx"
)

const (
	IndexReal                = "real"
	IndexAlternateStandalone = "alternate_standalone"
	IndexTemporaryCommit     = "temporary_commit"
	IndexParentPrepared      = "parent_prepared"
)

// IndexEntry is one stage-0 (or unmerged) effective-index entry.
type IndexEntry struct {
	Mode  string
	OID   string
	Stage string
	Path  string
}

// parseIndexEntries parses `git ls-files -z -s` output without trimming or
// quoting the raw path bytes. A malformed record is an error: silently dropping
// it could hide an unrelated index change from the preservation checks.
func parseIndexEntries(output []byte) ([]IndexEntry, error) {
	records := bytes.Split(output, []byte{0})
	entries := make([]IndexEntry, 0, len(records))
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		tab := bytes.IndexByte(record, '\t')
		if tab < 0 {
			return nil, fmt.Errorf("malformed ls-files record %q: missing path separator", record)
		}
		fields := strings.SplitN(string(record[:tab]), " ", 3)
		if len(fields) != 3 {
			return nil, fmt.Errorf("malformed ls-files record %q: want mode, object ID, and stage", record)
		}
		if err := validateIndexOID(fields[1]); err != nil {
			return nil, fmt.Errorf("malformed ls-files record %q: %w", record, err)
		}
		if len(fields[2]) != 1 || fields[2][0] < '0' || fields[2][0] > '3' {
			return nil, fmt.Errorf("malformed ls-files record %q: stage %q is not 0 through 3", record, fields[2])
		}
		path := record[tab+1:]
		if len(path) == 0 {
			return nil, fmt.Errorf("malformed ls-files record %q: empty path", record)
		}
		entries = append(entries, IndexEntry{
			Mode:  fields[0],
			OID:   fields[1],
			Stage: fields[2],
			Path:  string(path),
		})
	}
	return entries, nil
}

// validateIndexOID accepts the only object-ID widths Git records in an index:
// a full SHA-1 (40) or full SHA-256 (64) lowercase hexadecimal hash. Empty,
// abbreviated, mixed-case, and non-hex object IDs are malformed evidence.
func validateIndexOID(oid string) error {
	switch len(oid) {
	case 40, 64:
	default:
		return fmt.Errorf("object ID %q must be a full 40- or 64-character hexadecimal hash", oid)
	}
	if _, err := hex.DecodeString(oid); err != nil {
		return fmt.Errorf("object ID %q is not hexadecimal", oid)
	}
	for index := 0; index < len(oid); index++ {
		if oid[index] >= 'A' && oid[index] <= 'F' {
			return fmt.Errorf("object ID %q must be lowercase hexadecimal", oid)
		}
	}
	return nil
}

// validateMatched normalizes the runner's matched set to sorted, deduplicated,
// slash-relative paths. It never rewrites a real path; it only rejects input
// that could escape the worktree or hide a raw path separator.
func validateMatched(paths []string) ([]string, error) {
	seen := make(map[string]struct{}, len(paths))
	result := make([]string, 0, len(paths))
	for _, path := range paths {
		if path == "" || strings.ContainsRune(path, '\x00') {
			return nil, errors.New("matched path must be a non-empty raw path")
		}
		if strings.ContainsRune(path, '\\') || strings.HasPrefix(path, "/") {
			return nil, fmt.Errorf("matched path %q must be slash-relative", path)
		}
		for _, segment := range strings.Split(path, "/") {
			if segment == "" || segment == "." || segment == ".." {
				return nil, fmt.Errorf("matched path %q must not contain empty, dot, or parent segments", path)
			}
		}
		if _, duplicate := seen[path]; duplicate {
			continue
		}
		seen[path] = struct{}{}
		result = append(result, path)
	}
	sort.Strings(result)
	return result, nil
}

// effectiveIndex resolves the index Git is operating on, never the prepared
// parent. A temporary index is admitted only in the installed pre-commit path.
func effectiveIndex(ctx context.Context, repo gitx.Repository) (string, string, error) {
	indexPath := EffectiveIndexPath(repo)
	if IsLockPath(indexPath) {
		if err := CheckTemporaryCommitIndex(repo); err != nil {
			return "", "", err
		}
		return indexPath, IndexTemporaryCommit, nil
	}
	if err := checkIndexFile(indexPath); err != nil {
		return "", "", err
	}
	realPath, err := realIndexPath(ctx, repo)
	if err != nil {
		return "", "", err
	}
	role := IndexAlternateStandalone
	if sameFileOrPath(indexPath, realPath) {
		role = IndexReal
	}
	return indexPath, role, nil
}

// realIndexPath is a comparison-only read with GIT_INDEX_FILE removed. It is
// never used as a write target and never predicts a path-limited destination.
func realIndexPath(ctx context.Context, repo gitx.Repository) (string, error) {
	command := exec.CommandContext(ctx, "git", "-C", repo.Root, "rev-parse", "--path-format=absolute", "--git-path", "index")
	command.Env = withoutEnv(os.Environ(), "GIT_INDEX_FILE")
	output, err := command.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("resolve real index: %w", err)
	}
	return cleanAbsoluteGitPath(output, "real index path")
}

// checkIndexFile rejects symlink and nonregular effective-index targets. A
// missing index is allowed because Git treats it as empty.
func checkIndexFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := validateIndexMode(path, info.Mode()); err != nil {
		return err
	}
	return nil
}

// validateIndexMode rejects a symlink or any non-regular effective index.
func validateIndexMode(path string, mode os.FileMode) error {
	if mode&os.ModeSymlink != 0 {
		return recoveryf("effective index %q is a symlink", path)
	}
	if !mode.IsRegular() {
		return recoveryf("effective index %q is not a regular file", path)
	}
	return nil
}

// checkIndexLock refuses an active Git index lock without touching it.
func checkIndexLock(path string) error {
	lock := path + ".lock"
	if _, err := os.Lstat(lock); err == nil {
		return recoveryf("Git index lock %q is active; retry after it clears (Outgit never removes it)", lock)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (t *Transaction) checkIndexState() error {
	if err := checkIndexFile(t.IndexPath); err != nil {
		return err
	}
	return checkIndexLock(t.IndexPath)
}

// validateIndexedPaths enforces the G2.2 structural boundary: every matched
// path must be a stage-0 regular-file entry in the effective index. Staged
// deletes, unmerged entries, symlinks, gitlinks, and typechanges fail closed.
// It returns the accepted entries so Prepare can record the relevant mode.
func (t *Transaction) validateIndexedPaths(ctx context.Context, matched []string) (map[string]IndexEntry, error) {
	entries := make(map[string]IndexEntry, len(matched))
	if len(matched) == 0 {
		return entries, nil
	}
	list, err := t.entriesFor(ctx, t.IndexPath, matched)
	if err != nil {
		return nil, err
	}
	found := make(map[string]IndexEntry, len(list))
	for _, entry := range list {
		if _, duplicate := found[entry.Path]; duplicate {
			return nil, recoveryf("effective index has multiple entries for %q", entry.Path)
		}
		found[entry.Path] = entry
	}
	for _, path := range matched {
		entry, ok := found[path]
		if !ok {
			return nil, recoveryf("matched path %q is not present in the effective index (staged delete or unstaged path)", path)
		}
		if entry.Stage != "0" {
			return nil, recoveryf("matched path %q is unmerged in the effective index", path)
		}
		if entry.Mode != "100644" && entry.Mode != "100755" {
			return nil, recoveryf("matched path %q has unsupported index mode %s", path, entry.Mode)
		}
		entries[path] = entry
	}
	return entries, nil
}

// validateIndexFlags refuses matched paths whose unstaged changes Git is
// hiding: assume-unchanged and skip-worktree. The read-only `ls-files -v -z`
// form reports the raw tag byte and a literal NUL-terminated path. Outgit never
// clears these flags; the user must resolve them before another transaction.
func (t *Transaction) validateIndexFlags(ctx context.Context, matched []string) error {
	if len(matched) == 0 {
		return nil
	}
	argv := []string{"--literal-pathspecs", "ls-files", "-v", "-z", "--"}
	argv = append(argv, matched...)
	output, err := t.git(ctx, nil, "", argv...)
	if err != nil {
		return err
	}
	// `git ls-files -v -z` documents `<tag> <path>` records, with the tag
	// followed by one space. Cutting on the first space keeps a literal path
	// with spaces intact; splitNUL already guarantees a non-empty record.
	tags := make(map[string]byte, len(matched))
	for _, record := range splitNUL(output) {
		if len(record) < 2 || record[1] != ' ' {
			return recoveryf("ls-files -v emitted a malformed record %q; refusing to skip it", record)
		}
		tags[record[2:]] = record[0]
	}
	for _, path := range matched {
		tag, ok := tags[path]
		if !ok {
			return recoveryf("matched path %q is missing from ls-files -v output", path)
		}
		switch {
		case tag >= 'a' && tag <= 'z':
			return recoveryf("matched path %q is assume-unchanged; clear the Git flag and retry", path)
		case tag == 'S':
			return recoveryf("matched path %q is skip-worktree; clear the Git flag and retry", path)
		}
	}
	return nil
}

// validateWorktreePaths refuses redirected parents and nonregular targets.
// Even an in-worktree redirect could select a different, unmatched path.
func (t *Transaction) validateWorktreePaths(matched []string) error {
	root, err := filepath.EvalSymlinks(t.Root)
	if err != nil {
		return err
	}
	for _, path := range matched {
		relative := filepath.FromSlash(path)
		if parent := filepath.Dir(relative); parent != "." {
			if err := validatePhysicalDirectories(root, parent); err != nil {
				return err
			}
		}
		info, err := os.Lstat(filepath.Join(root, relative))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := validateWorktreeMode(path, info.Mode()); err != nil {
			return err
		}
	}
	return nil
}

// validateWorktreeMode rejects a matched path that is a symlink or any
// non-regular file.
func validateWorktreeMode(path string, mode os.FileMode) error {
	if mode&os.ModeSymlink != 0 {
		return recoveryf("matched path %q is a symlink", path)
	}
	if !mode.IsRegular() {
		return recoveryf("matched path %q is not a regular file", path)
	}
	return nil
}

// withoutEnv removes a Git override using the platform's environment key rules.
func withoutEnv(env []string, key string) []string {
	result := make([]string, 0, len(env))
	for _, entry := range env {
		name := entry
		if index := strings.IndexByte(entry, '='); index >= 0 {
			name = entry[:index]
		}
		if envKeyEqual(name, key) {
			continue
		}
		result = append(result, entry)
	}
	return result
}

func sameFileOrPath(left, right string) bool {
	leftInfo, leftErr := os.Stat(left)
	rightInfo, rightErr := os.Stat(right)
	if leftErr == nil && rightErr == nil {
		return os.SameFile(leftInfo, rightInfo)
	}
	return filepath.Clean(left) == filepath.Clean(right)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// hashFile hashes the bytes at path. A missing file is treated as the empty
// index so an unborn repository and an explicitly empty index compare equally.
func hashFile(path string) (string, error) {
	hash, _, err := hashFileIfExists(path)
	if err != nil {
		return "", err
	}
	if hash == "" {
		return sha256Hex(nil), nil
	}
	return hash, nil
}

func hashFileIfExists(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return sha256Hex(data), true, nil
}

func (t *Transaction) entriesFor(ctx context.Context, indexPath string, paths []string) ([]IndexEntry, error) {
	if _, err := os.Stat(indexPath); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	argv := []string{"--literal-pathspecs", "ls-files", "-z", "-s"}
	if len(paths) > 0 {
		argv = append(argv, "--")
		argv = append(argv, paths...)
	}
	output, err := t.git(ctx, nil, indexPath, argv...)
	if err != nil {
		return nil, err
	}
	entries, err := parseIndexEntries(output)
	if err != nil {
		return nil, recoveryf("parse effective index output: %v", err)
	}
	return entries, nil
}

func (t *Transaction) allEntries(ctx context.Context, indexPath string) (map[string]IndexEntry, error) {
	if _, err := os.Stat(indexPath); errors.Is(err, os.ErrNotExist) {
		return map[string]IndexEntry{}, nil
	} else if err != nil {
		return nil, err
	}
	list, err := t.entriesFor(ctx, indexPath, nil)
	if err != nil {
		return nil, err
	}
	result := make(map[string]IndexEntry, len(list))
	for _, entry := range list {
		if _, duplicate := result[entry.Path]; duplicate {
			return nil, recoveryf("effective index has multiple entries for %q", entry.Path)
		}
		result[entry.Path] = entry
	}
	return result, nil
}

func (t *Transaction) indexOIDs(ctx context.Context, paths []string) (map[string]string, error) {
	result := make(map[string]string, len(paths))
	if len(paths) == 0 {
		return result, nil
	}
	list, err := t.entriesFor(ctx, t.IndexPath, paths)
	if err != nil {
		return nil, err
	}
	for _, entry := range list {
		if entry.Stage != "0" {
			return nil, recoveryf("path %q is unmerged in the effective index", entry.Path)
		}
		result[entry.Path] = entry.OID
	}
	for _, path := range paths {
		if _, ok := result[path]; !ok {
			result[path] = ""
		}
	}
	return result, nil
}
