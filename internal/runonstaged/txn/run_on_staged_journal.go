// Package txn implements the Outgit write-ahead transaction substrate.
//
// A transaction owns a per-worktree lease, a durable journal, an index backup,
// and the transaction-private raw snapshots used to reconcile partially staged
// paths. Every mutating step is journaled before its effect and re-observed
// before its checkpoint is trusted. The substrate never touches Git's index
// locks: Git remains the only owner of its own lock files.
package txn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/outelier/core/gitx"
)

const JournalSchemaVersion = 1

// Phase values are the durable transaction states.
const (
	PhasePrepared           = "prepared"
	PhaseIsolating          = "isolating"
	PhaseRunning            = "running"
	PhaseRestaging          = "restaging"
	PhaseRestoring          = "restoring"
	PhaseVerifying          = "verifying"
	PhaseAwaitingPostCommit = "awaiting-post-commit"
	PhaseCommitted          = "committed"
)

// Checkpoint is one durable observation of the state a transaction may restore
// or verify. Worktree and Merge map a path or Git metadata name to a Git blob
// hash; Modes records the effective Git mode; Perms records the exact,
// platform-meaningful permission bits; OIDs map a matched path to its
// effective-index object ID. Perms is additive to the schema, so older
// journals remain readable.
type Checkpoint struct {
	Head        string            `json:"head"`
	Branch      string            `json:"branch"`
	IndexPath   string            `json:"index_path"`
	IndexSHA256 string            `json:"index_sha256"`
	Worktree    map[string]string `json:"worktree"`
	Modes       map[string]string `json:"modes,omitempty"`
	Perms       map[string]string `json:"perms,omitempty"`
	Merge       map[string]string `json:"merge"`
	OIDs        map[string]string `json:"oids"`
	IndexModes  map[string]string `json:"index_modes,omitempty"`
}

// PatchRecord is retained for journal schema compatibility. G2.2 no longer
// generates or applies patches; PartialRecord is the current recovery evidence.
type PatchRecord struct {
	Path      string `json:"path"`
	PatchFile string `json:"patch_file"`
	PatchID   string `json:"patch_id"`
}

// PartialRecord is the private, Git-produced reconciliation evidence for one
// partially staged path. Base* is the staged content materialized by Git's
// checkout conversion; Original* is the raw user worktree content; Task* is the
// raw task result; Candidate* is the exact private postimage written back after
// restaging. All object writes use the transaction-only object directory.
type PartialRecord struct {
	Path          string `json:"path"`
	Mode          string `json:"mode"`
	BaseFile      string `json:"base_file"`
	BaseOID       string `json:"base_oid"`
	OriginalFile  string `json:"original_file"`
	OriginalOID   string `json:"original_oid"`
	TaskFile      string `json:"task_file,omitempty"`
	TaskOID       string `json:"task_oid,omitempty"`
	CandidateFile string `json:"candidate_file,omitempty"`
	CandidateOID  string `json:"candidate_oid,omitempty"`
}

// Journal is the write-ahead record at <git-path outgit/run-on-staged/journal.json>.
type Journal struct {
	SchemaVersion   int             `json:"schema_version"`
	ID              string          `json:"id"`
	PID             int             `json:"pid"`
	Phase           string          `json:"phase"`
	StartedAt       time.Time       `json:"started_at"`
	Dir             string          `json:"dir"`
	Root            string          `json:"root"`
	IndexRole       string          `json:"index_role"`
	ParentPrepared  bool            `json:"parent_prepared,omitempty"`
	PostCommitIndex string          `json:"post_commit_index,omitempty"`
	PostCommitHead  string          `json:"post_commit_head,omitempty"`
	CommitTree      string          `json:"commit_tree,omitempty"`
	Original        Checkpoint      `json:"original"`
	Intended        *Checkpoint     `json:"intended,omitempty"`
	Verified        *Checkpoint     `json:"verified,omitempty"`
	Files           []string        `json:"files"`
	Patches         []PatchRecord   `json:"patches"`
	Partials        []PartialRecord `json:"partials,omitempty"`
}

// gitPath resolves a Git metadata path to an absolute path. Repository.Run
// keeps the explicit Git environment, so this honors linked worktrees and
// GIT_DIR/GIT_WORK_TREE without guessing a directory shape.
func gitPath(ctx context.Context, repo gitx.Repository, name string) (string, error) {
	output, err := repo.Run(ctx, "rev-parse", "--path-format=absolute", "--git-path", name)
	if err != nil {
		return "", err
	}
	return cleanAbsoluteGitPath(output, fmt.Sprintf("path for %q", name))
}

// cleanAbsoluteGitPath normalizes one `git rev-parse --path-format=absolute`
// result. Git documents that this form is absolute and canonical; the check
// still refuses empty or relative output before it can become a write target.
func cleanAbsoluteGitPath(output []byte, subject string) (string, error) {
	return cleanGitPathLine(string(output), subject, runtime.GOOS)
}

// cleanGitPathLine applies the platform line-terminator rule to one Git path
// result. It is pure so both platforms' rules are testable on either host.
func cleanGitPathLine(line, subject, goos string) (string, error) {
	line = strings.TrimSuffix(line, "\n")
	if goos == "windows" {
		line = strings.TrimSuffix(line, "\r")
	}
	value := filepath.FromSlash(line)
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("git returned a non-absolute %s", subject)
	}
	return filepath.Clean(value), nil
}

func cloneCheckpoint(value Checkpoint) Checkpoint {
	return Checkpoint{
		Head:        value.Head,
		Branch:      value.Branch,
		IndexPath:   value.IndexPath,
		IndexSHA256: value.IndexSHA256,
		Worktree:    cloneMap(value.Worktree),
		Modes:       cloneMap(value.Modes),
		Perms:       cloneMap(value.Perms),
		Merge:       cloneMap(value.Merge),
		OIDs:        cloneMap(value.OIDs),
		IndexModes:  cloneMap(value.IndexModes),
	}
}

func cloneMap(value map[string]string) map[string]string {
	result := make(map[string]string, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}

func equalMaps(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

// tempFile is the subset of *os.File that publishing a temporary needs.
type tempFile interface {
	Write([]byte) (int, error)
	Sync() error
	Close() error
}

// publishTempFile writes, syncs, and closes one temporary file, renames it into
// place, and syncs the destination directory. The temporary is removed on every
// failure so a partial or unsynced artifact is never left publishable.
func publishTempFile(path, tempPath string, file tempFile, data []byte) error {
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(tempPath)
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(tempPath)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return syncDir(filepath.Dir(path))
}

// writeFileAtomic syncs a private temporary file before publishing it.
func writeFileAtomic(path string, data []byte) error {
	return writeFileAtomicWith(path, data, os.CreateTemp)
}

// writeFileAtomicWith publishes through a caller-supplied temporary-file
// creator so a failed create is reported instead of leaving a partial target.
func writeFileAtomicWith(path string, data []byte, createTemp func(string, string) (*os.File, error)) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := createTemp(dir, ".run-on-staged-write-*")
	if err != nil {
		return err
	}
	return publishTempFile(path, temp.Name(), temp, data)
}

// syncCloser is the file operations finalizing an already-written file needs.
type syncCloser interface {
	Sync() error
	Close() error
}

// syncAndClose flushes then closes file, reporting a sync failure ahead of a
// close failure so an unflushed write is never hidden.
func syncAndClose(file syncCloser) error {
	syncErr := file.Sync()
	closeErr := file.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// flushFile flushes the file at path to stable storage. Windows rejects
// FlushFileBuffers on a handle without write access, and Git publishes loose
// objects read-only, so there the object bytes are made durable by Git itself
// over the writable temporary it owns (core.fsync=loose-object) and this only
// re-verifies the published artifact. It takes goos so both platform rules are
// testable on either host.
func flushFile(goos, path string) error {
	if goos == "windows" {
		_, err := os.Stat(path)
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return syncAndClose(file)
}

// firstFailure reports primary when set, otherwise secondary, so a command
// failure is never hidden by a later flush failure.
func firstFailure(primary, secondary error) error {
	if primary != nil {
		return primary
	}
	return secondary
}

// syncDirs fsyncs each directory in order, returning the first failure.
func syncDirs(dirs []string) error {
	for _, dir := range dirs {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// dirSyncFailure reports a directory sync failure except on Windows, where a
// directory handle cannot be flushed. It is pure so both platform rules are
// testable on either host.
func dirSyncFailure(goos string, err error) error {
	if err != nil && goos != "windows" {
		return err
	}
	return nil
}

func syncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	return dirSyncFailure(runtime.GOOS, handle.Sync())
}

// syncDirIfExists syncs dir when it exists and treats a missing directory as
// already durable, so an early abort that never created the transaction parent
// does not fail cleanup.
func syncDirIfExists(dir string) error {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return syncDir(dir)
}

func persistJournal(path string, journal Journal) error {
	data, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data)
}

func readJournal(path string) (Journal, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Journal{}, err
	}
	var journal Journal
	if err := json.Unmarshal(data, &journal); err != nil {
		return Journal{}, fmt.Errorf("%w: invalid journal: %v", ErrRecoveryRequired, err)
	}
	if journal.SchemaVersion != JournalSchemaVersion {
		return Journal{}, fmt.Errorf("%w: unsupported journal schema %d", ErrRecoveryRequired, journal.SchemaVersion)
	}
	if err := validatePhase(journal.Phase); err != nil {
		return Journal{}, err
	}
	return journal, nil
}

func validatePhase(phase string) error {
	switch phase {
	case PhasePrepared, PhaseIsolating, PhaseRunning, PhaseRestaging, PhaseRestoring, PhaseVerifying, PhaseAwaitingPostCommit, PhaseCommitted:
		return nil
	default:
		return recoveryf("unsupported journal phase %q", phase)
	}
}

func validateID(id string) error {
	if id == "" || id == "." || id == ".." {
		return errors.New("transaction id must be a non-empty path segment")
	}
	if len(id) > 128 {
		return errors.New("transaction id is too long")
	}
	for _, char := range id {
		switch {
		case char >= 'a' && char <= 'z':
		case char >= 'A' && char <= 'Z':
		case char >= '0' && char <= '9':
		case char == '-', char == '_', char == '.':
		default:
			return fmt.Errorf("transaction id contains an unsafe character %q", char)
		}
	}
	return nil
}
