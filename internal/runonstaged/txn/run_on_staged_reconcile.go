package txn

// reconcile.go replaces source-level patch parsing with Git-produced raw
// snapshots and a real three-way merge. The transaction never reads or
// interprets application source in Go: originals, task results, and merged
// candidates are streamed through Git into transaction-private storage, and
// every fingerprint is an exact raw object ID from --no-filters.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

func (t *Transaction) reconcileDir() string {
	return filepath.Join(t.Dir, "reconcile")
}

// objectsDir is the transaction-only object directory. Nothing here is ever
// written to or read from the repository object database.
func (t *Transaction) objectsDir() string {
	return filepath.Join(t.reconcileDir(), "objects")
}

var privateGitOptions = []string{
	// Git can flush its writable temporary before publishing the read-only object.
	"-c", "core.fsync=loose-object", "-c", "core.fsyncMethod=fsync",
	// Outgit's private object paths can exceed the Git for Windows default limit.
	"-c", "core.longpaths=true",
}

// privateGit runs Git with an isolated object directory and without ambient
// alternates. execx.Env cannot remove variables, so this helper builds a
// filtered full environment directly.
func (t *Transaction) privateGit(ctx context.Context, in io.Reader, out io.Writer, argv ...string) error {
	if out == nil {
		out = io.Discard
	}
	if err := os.MkdirAll(t.objectsDir(), 0o700); err != nil {
		return err
	}
	env := os.Environ()
	for _, key := range []string{"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_QUARANTINE_PATH"} {
		env = withoutEnv(env, key)
	}
	env = append(env,
		"GIT_DIR="+t.Repo.GitDir,
		"GIT_WORK_TREE="+t.Root,
		"GIT_INDEX_FILE="+t.IndexPath,
		"GIT_OBJECT_DIRECTORY="+t.objectsDir(),
		"GIT_TERMINAL_PROMPT=0",
	)
	command := exec.CommandContext(ctx, "git", slices.Concat(privateGitOptions, argv)...)
	command.Dir = t.Root
	command.Env = env
	command.Stdin = in
	command.Stdout = out
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return fmt.Errorf("%w: %s", err, message)
		}
		return err
	}
	return nil
}

// rawOID computes the exact raw object ID of a file. With write set, the blob
// is stored only in the transaction object directory.
func (t *Transaction) rawOID(ctx context.Context, file string, write bool) (string, error) {
	argv := []string{"hash-object"}
	if write {
		argv = append(argv, "-w")
	}
	argv = append(argv, "--no-filters", "--", file)
	var output bytes.Buffer
	if err := t.privateGit(ctx, nil, &output, argv...); err != nil {
		return "", err
	}
	oid := strings.TrimSpace(output.String())
	if oid == "" {
		return "", errors.New("git hash-object returned an empty object ID")
	}
	return oid, nil
}

// filteredOID computes the object ID Git would stage for the worktree file at
// rel, applying the configured clean/eol filters but writing nothing.
func (t *Transaction) filteredOID(ctx context.Context, rel, file string) (string, error) {
	output, err := t.git(ctx, nil, "", "hash-object", "--path="+rel, "--", file)
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(output))
	if oid == "" {
		return "", errors.New("git hash-object returned an empty object ID")
	}
	return oid, nil
}

// materializeBlob streams an existing private blob to dest and verifies the
// exact raw fingerprint. The object remains the authoritative copy.
func (t *Transaction) materializeBlob(ctx context.Context, oid, dest string) error {
	if err := t.writeBlobTo(ctx, oid, dest); err != nil {
		return err
	}
	observed, err := t.rawOID(ctx, dest, false)
	if err != nil {
		return err
	}
	if observed != oid {
		return recoveryf("private snapshot %s has object ID %s, want %s", dest, observed, oid)
	}
	return nil
}

func (t *Transaction) writeBlobTo(ctx context.Context, oid, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	runErr := t.privateGit(ctx, nil, file, "cat-file", "blob", oid)
	syncErr := syncAndClose(file)
	if err := firstFailure(runErr, syncErr); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dest))
}

// syncObject flushes a loose object in the transaction object directory and its
// full ancestry below the journal so the authoritative snapshot is durable
// before isolation. Git wrote the object read-only; flushFile records how each
// platform keeps that data durable without reopening the artifact for writing.
func (t *Transaction) syncObject(oid string) error {
	if len(oid) < 3 {
		return errors.New("invalid private object ID")
	}
	path := filepath.Join(t.objectsDir(), oid[:2], oid[2:])
	if err := flushFile(runtime.GOOS, path); err != nil {
		return err
	}
	return syncDirs([]string{filepath.Dir(path), t.objectsDir(), t.reconcileDir(), t.Dir, filepath.Dir(t.Dir)})
}

// captureOriginals writes the exact raw worktree blob of every matched path
// into the transaction-only object directory once, before any live effect, and
// confirms it still matches the fingerprint recorded during the original scan.
// Original.Worktree is the authoritative map of those object IDs, so no
// duplicate capture is kept.
func (t *Transaction) captureOriginals(ctx context.Context, worktree map[string]string) error {
	for _, path := range t.matched {
		expected := worktree[path]
		if expected == "" {
			return recoveryf("matched path %q has no original fingerprint", path)
		}
		captured, err := t.rawOID(ctx, path, true)
		if err != nil {
			return fmt.Errorf("capture original worktree for %q: %w", path, err)
		}
		if captured != expected {
			return recoveryf("original worktree for %q changed while capturing it", path)
		}
		if err := t.syncObject(captured); err != nil {
			return err
		}
	}
	return nil
}

var diffIndexChtimes = os.Chtimes

// preparePartials detects the partially staged paths and materializes the staged
// base with checkout-index --prefix (so checkout conversions are real bytes).
// The exact raw original worktree content was already captured once in Prepare
// and is reused from worktree[path] rather than captured again.
func (t *Transaction) preparePartials(ctx context.Context, matched []string, entries map[string]IndexEntry, worktree map[string]string) ([]PartialRecord, error) {
	if len(matched) == 0 {
		return nil, nil
	}
	// Git diff can refresh stat data even with --no-optional-locks. Use a
	// private index with the original mtime so Git still checks rapid edits
	// whose cached stat data appear unchanged.
	info, err := os.Stat(t.IndexPath)
	if err != nil {
		return nil, fmt.Errorf("stat index for unstaged diff: %w", err)
	}
	data, err := os.ReadFile(t.IndexPath)
	if err != nil {
		return nil, fmt.Errorf("read index for unstaged diff: %w", err)
	}
	diffIndex := filepath.Join(t.Dir, "diff-index")
	if err := writeFileAtomic(diffIndex, data); err != nil {
		return nil, fmt.Errorf("copy index for unstaged diff: %w", err)
	}
	if err := diffIndexChtimes(diffIndex, info.ModTime(), info.ModTime()); err != nil {
		return nil, fmt.Errorf("preserve index timestamp for unstaged diff: %w", err)
	}
	argv := []string{"--literal-pathspecs", "diff", "--name-only", "-z", "--diff-filter=ACMR", "--"}
	argv = append(argv, matched...)
	output, err := t.git(ctx, nil, diffIndex, argv...)
	if err != nil {
		return nil, err
	}
	partialSet := make(map[string]struct{})
	for _, path := range splitNUL(output) {
		partialSet[path] = struct{}{}
	}
	if len(partialSet) == 0 {
		return nil, nil
	}

	baseDir := filepath.Join(t.reconcileDir(), "base")
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, err
	}
	var input bytes.Buffer
	partialPaths := make([]string, 0, len(partialSet))
	for _, path := range matched {
		if _, ok := partialSet[path]; !ok {
			continue
		}
		partialPaths = append(partialPaths, path)
		input.WriteString(path)
		input.WriteByte(0)
	}
	if len(partialPaths) == 0 {
		return nil, nil
	}
	prefix := filepath.ToSlash(baseDir) + "/"
	if _, err := t.git(ctx, &input, "", "checkout-index", "--force", "--quiet", "-z", "--stdin", "--prefix="+prefix); err != nil {
		return nil, fmt.Errorf("materialize staged base: %w", err)
	}

	partials := make([]PartialRecord, 0, len(partialPaths))
	for index, path := range partialPaths {
		baseFile := filepath.Join(baseDir, filepath.FromSlash(path))
		// Store the rendered staged base in the transaction-only object directory
		// so isolation can publish it later without a second, nonrepeatable
		// checkout conversion.
		baseOID, err := t.rawOID(ctx, baseFile, true)
		if err != nil {
			return nil, fmt.Errorf("fingerprint staged base for %q: %w", path, err)
		}
		if err := t.syncObject(baseOID); err != nil {
			return nil, err
		}
		// Reuse the durable original snapshot captured once in Prepare; the
		// worktree fingerprint is its exact raw object ID.
		originalOID := worktree[path]
		if originalOID == "" {
			return nil, recoveryf("no original fingerprint for partially staged path %q", path)
		}
		originalFile := filepath.Join(t.reconcileDir(), "original", fmt.Sprintf("%04d.raw", index))
		partials = append(partials, PartialRecord{
			Path:         path,
			Mode:         entries[path].Mode,
			BaseFile:     baseFile,
			BaseOID:      baseOID,
			OriginalFile: originalFile,
			OriginalOID:  originalOID,
		})
	}
	return partials, nil
}

// prepareCandidates builds every partial postimage privately before restaging.
// A task that did not change the staged base takes the exact original snapshot.
// Changed binary content and any failed merge are ErrRestoreConflict, returned
// before the live index is touched.
func (t *Transaction) prepareCandidates(ctx context.Context, worktree map[string]string) error {
	for index := range t.partials {
		partial := &t.partials[index]
		taskOID := worktree[partial.Path]
		if taskOID == "" {
			return restoreConflictf("task removed partially staged path %q", partial.Path)
		}
		if taskOID == partial.BaseOID {
			partial.TaskOID = taskOID
			partial.CandidateFile = partial.OriginalFile
			partial.CandidateOID = partial.OriginalOID
			continue
		}

		taskFile := filepath.Join(t.reconcileDir(), "task", fmt.Sprintf("%04d.raw", index))
		captured, err := t.rawOID(ctx, partial.Path, true)
		if err != nil {
			return fmt.Errorf("capture task output for %q: %w", partial.Path, err)
		}
		if captured != taskOID {
			return recoveryf("task output for %q changed after the verified observation", partial.Path)
		}
		if err := t.syncObject(captured); err != nil {
			return err
		}
		if err := t.materializeBlob(ctx, captured, taskFile); err != nil {
			return fmt.Errorf("materialize task output for %q: %w", partial.Path, err)
		}
		if err := t.materializeBlob(ctx, partial.OriginalOID, partial.OriginalFile); err != nil {
			return fmt.Errorf("materialize original worktree for %q: %w", partial.Path, err)
		}

		candidateFile := filepath.Join(t.reconcileDir(), "candidate", fmt.Sprintf("%04d.raw", index))
		if err := t.mergeCandidate(ctx, taskFile, partial.BaseFile, partial.OriginalFile, candidateFile); err != nil {
			return restoreConflictf("merge unstaged changes for %q: %v", partial.Path, err)
		}
		candidateOID, err := t.rawOID(ctx, candidateFile, true)
		if err != nil {
			return fmt.Errorf("fingerprint candidate for %q: %w", partial.Path, err)
		}
		if err := t.syncObject(candidateOID); err != nil {
			return err
		}
		partial.TaskFile = taskFile
		partial.TaskOID = taskOID
		partial.CandidateFile = candidateFile
		partial.CandidateOID = candidateOID
	}
	return nil
}

// mergeCandidate produces the exact private postimage with Git's file-mode
// three-way merge: current=task, base=staged checkout, other=original worktree.
// A nonzero merge-file result is a conflict and is returned before any live
// index write.
func (t *Transaction) mergeCandidate(ctx context.Context, task, base, original, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	runErr := t.privateGit(ctx, nil, file, "merge-file", "-p", task, base, original)
	closeErr := file.Close()
	if runErr != nil {
		_ = os.Remove(dest)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return runErr
	}
	return closeErr
}

// expectedStagedOIDs predicts the filtered effective-index object ID for every
// matched path. Unchanged content keeps the original index blob; changed
// content uses Git's clean filter through hash-object --path.
func (t *Transaction) expectedStagedOIDs(ctx context.Context, worktree map[string]string) (map[string]string, error) {
	baselines := make(map[string]string, len(t.partials))
	for _, partial := range t.partials {
		baselines[partial.Path] = partial.BaseOID
	}
	expected := make(map[string]string, len(t.matched))
	for _, path := range t.matched {
		baseline, ok := baselines[path]
		if !ok {
			baseline = t.Original.Worktree[path]
		}
		observed := worktree[path]
		if observed == "" {
			expected[path] = ""
			continue
		}
		if observed == baseline {
			expected[path] = t.Original.OIDs[path]
			continue
		}
		absolute := filepath.Join(t.Root, filepath.FromSlash(path))
		oid, err := t.filteredOID(ctx, path, absolute)
		if err != nil {
			return nil, err
		}
		expected[path] = oid
	}
	return expected, nil
}

// worktreeSnapshot records one pass over the matched worktree. It is not
// atomic against other writers. A missing path is empty in all three maps.
type worktreeSnapshot struct {
	Worktree map[string]string
	Modes    map[string]string
	Perms    map[string]string
}

// snapshotKind refuses a matched path whose Lstat mode is a symlink or any
// other nonregular object. It is pure with respect to the mode so both
// structural refusals are testable on either host.
func snapshotKind(path string, mode os.FileMode) error {
	if mode&os.ModeSymlink != 0 {
		return recoveryf("matched path %q is a symlink", path)
	}
	if !mode.IsRegular() {
		return recoveryf("matched path %q is not a regular file", path)
	}
	return nil
}

// snapshotWorktree observes every matched worktree path in one walk: the content
// is hashed through Git's raw object format, and the Git mode
// (100755/100644/empty) and exact permission bits come from the same Lstat. A
// Git/hash failure is an operational error; symlinks and nonregular paths are
// refused structurally.
func (t *Transaction) snapshotWorktree(ctx context.Context, paths []string) (worktreeSnapshot, error) {
	snapshot := worktreeSnapshot{
		Worktree: make(map[string]string, len(paths)),
		Modes:    make(map[string]string, len(paths)),
		Perms:    make(map[string]string, len(paths)),
	}
	for _, path := range paths {
		absolute := filepath.Join(t.Root, filepath.FromSlash(path))
		info, err := os.Lstat(absolute)
		if errors.Is(err, os.ErrNotExist) {
			snapshot.Worktree[path] = ""
			snapshot.Modes[path] = ""
			snapshot.Perms[path] = ""
			continue
		}
		if err != nil {
			return worktreeSnapshot{}, err
		}
		if err := snapshotKind(path, info.Mode()); err != nil {
			return worktreeSnapshot{}, err
		}
		output, err := t.git(ctx, nil, "", "hash-object", "--no-filters", "--", path)
		if err != nil {
			return worktreeSnapshot{}, fmt.Errorf("hash worktree path %q: %w", path, err)
		}
		snapshot.Worktree[path] = strings.TrimSpace(string(output))
		snapshot.Modes[path] = worktreeMode(info.Mode())
		snapshot.Perms[path] = encodePerm(info.Mode())
	}
	return snapshot, nil
}

// worktreeMode classifies a worktree file exactly as Git does: only the owner
// execute bit (S_IXUSR, 0100) selects an executable blob. Group/other execute
// bits are not part of Git's core.filemode comparison.
func worktreeMode(mode os.FileMode) string {
	if mode.Perm()&0o100 != 0 {
		return "100755"
	}
	return "100644"
}

// recordPerm keeps only the permission bits that are meaningful on this
// platform.
func recordPerm(mode os.FileMode) os.FileMode {
	return recordPermFor(runtime.GOOS, mode)
}

// recordPermFor keeps only the permission bits that are meaningful on goos.
// Windows carries the owner-write bit alone; every other bit is fabricated by
// the filesystem and must not round-trip. It is pure so both platform rules are
// testable on either host.
func recordPermFor(goos string, mode os.FileMode) os.FileMode {
	if goos == "windows" {
		return mode.Perm() & 0o200
	}
	return mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

func encodePerm(mode os.FileMode) string {
	return strconv.FormatUint(uint64(recordPerm(mode)), 8)
}

func decodePerm(value string) (os.FileMode, error) {
	parsed, err := strconv.ParseUint(value, 8, 32)
	if err != nil {
		return 0, err
	}
	return os.FileMode(parsed), nil
}

// permFor resolves the exact recorded permission for a matched path. A missing
// record is recovery-required: a transaction that captured no permission must
// never guess a broadenable default.
func permFor(perms map[string]string, path string) (os.FileMode, error) {
	value, ok := perms[path]
	if !ok || value == "" {
		return 0, recoveryf("no recorded permission for %q", path)
	}
	perm, err := decodePerm(value)
	if err != nil {
		return 0, recoveryf("invalid recorded permission %q for %q: %v", value, path, err)
	}
	return perm, nil
}

// fileModeRespected follows Git's core.filemode contract.
func (t *Transaction) fileModeRespected(ctx context.Context) (bool, error) {
	return t.fileModeRespectedFor(ctx, runtime.GOOS)
}

// fileModeRespectedFor follows Git's core.filemode contract for goos. Windows
// never carries a meaningful executable bit, and an unset core.filemode
// defaults to true on other platforms. It is pure with respect to the platform
// decision so both rules are testable on either host.
func (t *Transaction) fileModeRespectedFor(ctx context.Context, goos string) (bool, error) {
	if goos == "windows" {
		return false, nil
	}
	output, err := t.git(ctx, nil, "", "config", "get", "--type=bool", "core.filemode")
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return true, nil
	}
	value := strings.TrimSpace(string(output))
	switch value {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, recoveryf("core.filemode is not a boolean: %q", value)
	}
}

// verifyIndexModes checks that the effective index recorded the joined task
// modes for every matched path that still exists.
func (t *Transaction) verifyIndexModes(ctx context.Context, expected map[string]string) error {
	if !t.modesOn {
		return nil
	}
	list, err := t.entriesFor(ctx, t.IndexPath, t.matched)
	if err != nil {
		return err
	}
	observed := make(map[string]IndexEntry, len(list))
	for _, entry := range list {
		observed[entry.Path] = entry
	}
	for _, path := range t.matched {
		want := expected[path]
		if want == "" {
			continue
		}
		entry, ok := observed[path]
		if !ok {
			return recoveryf("matched path %q is missing from the effective index", path)
		}
		if entry.Mode != want {
			return recoveryf("index mode for %q is %s, want %s", path, entry.Mode, want)
		}
	}
	return nil
}

// restoreBlob streams a private blob into a same-directory temporary file,
// applies the exact recorded permission, fsyncs it, verifies its raw object ID,
// revalidates the destination against the last checkpoint, publishes it, and
// fsyncs the parent. A destination recorded absent is published with an atomic
// no-clobber hard link; a destination recorded present is replaced with Rename.
// The live inode is never opened or truncated, so other hard links are not
// modified and restrictive modes are not widened. A destination that no longer
// matches expectedBefore is refused.
// restoreSteps are the publication steps restoreBlob performs. Production uses
// the real implementations; tests can supply a step that fails so each genuine
// publication failure is exercised without a global hook.
type restoreSteps struct {
	mkdir      func(path string, perm os.FileMode) error
	createTemp func(dir, pattern string) (*os.File, error)
	prepare    func(file restoreFile, tempPath string, perm os.FileMode) error
	rename     func(tempPath, dest string) error
	link       func(tempPath, dest string) error
	remove     func(tempPath, dest string, perm os.FileMode) error
	syncDir    func(dirs []string) error
}

func (t *Transaction) restoreBlob(ctx context.Context, oid, path string, perm os.FileMode, expectedBefore string) error {
	return t.restoreBlobWith(ctx, oid, path, perm, expectedBefore, restoreSteps{
		mkdir:      os.MkdirAll,
		createTemp: os.CreateTemp,
		prepare:    prepareRestoreTemp,
		rename:     renameReplacement,
		link:       linkNoClobber,
		remove:     removeRestoreTemp,
		syncDir:    syncDirs,
	})
}

func (t *Transaction) restoreBlobWith(ctx context.Context, oid, path string, perm os.FileMode, expectedBefore string, steps restoreSteps) error {
	if err := t.privateGit(ctx, nil, io.Discard, "cat-file", "-e", oid+"^{blob}"); err != nil {
		return recoveryf("prepared postimage for %q is unavailable: %v", path, err)
	}
	absolute := filepath.Join(t.Root, filepath.FromSlash(path))
	check := func(stage string) error {
		if err := t.validateWorktreePaths([]string{path}); err != nil {
			return err
		}
		info, err := os.Lstat(absolute)
		exists, err := restoreDestinationState(path, stage, expectedBefore, info, err)
		if err != nil || !exists {
			return err
		}
		observed, err := t.rawOID(ctx, absolute, false)
		if err != nil {
			return err
		}
		if observed != expectedBefore {
			return recoveryf("restore destination %q changed from the last checkpoint %s", path, stage)
		}
		return nil
	}
	if err := check("before publishing"); err != nil {
		return err
	}
	mkdir := steps.mkdir
	if mkdir == nil {
		mkdir = os.MkdirAll
	}
	if err := mkdir(filepath.Dir(absolute), 0o755); err != nil {
		return err
	}
	createTemp := steps.createTemp
	if createTemp == nil {
		createTemp = os.CreateTemp
	}
	temp, err := createTemp(filepath.Dir(absolute), ".run-on-staged-restore-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	remove := func() { _ = steps.remove(tempName, "", 0) }
	if err := t.privateGit(ctx, nil, temp, "cat-file", "blob", oid); err != nil {
		_ = temp.Close()
		remove()
		return err
	}
	if err := steps.prepare(temp, tempName, perm); err != nil {
		return err
	}
	// Prove the temp file is exactly the expected blob before it is visible.
	tempOID, err := t.rawOID(ctx, tempName, false)
	if err != nil {
		remove()
		return err
	}
	if tempOID != oid {
		remove()
		return recoveryf("restore temp for %q has object ID %s, want %s", path, tempOID, oid)
	}
	// Revalidate the destination against the last checkpoint after the stream.
	if err := check("while preparing its replacement"); err != nil {
		remove()
		return err
	}
	if expectedBefore == "" {
		// A no-clobber link keeps the publication atomic: if a file appears
		// after the last observation, the link fails instead of replacing it.
		if err := steps.link(tempName, absolute); err != nil {
			remove()
			if errors.Is(err, os.ErrExist) {
				return recoveryf("restore destination %q appeared before publication", path)
			}
			return err
		}
		if err := steps.remove(tempName, absolute, perm); err != nil {
			return err
		}
	} else if err := steps.rename(tempName, absolute); err != nil {
		return err
	}
	if err := steps.syncDir([]string{filepath.Dir(absolute)}); err != nil {
		return err
	}
	observed, err := t.rawOID(ctx, absolute, false)
	if err != nil {
		return err
	}
	if observed != oid {
		return recoveryf("restored worktree %q has object ID %s, want %s", path, observed, oid)
	}
	return verifyRestoredPerm(absolute, path, perm)
}

// restoreDestinationState validates a destination observation against the last
// checkpoint. statErr is os.Lstat's result; info is unused when statErr is set.
// It reports whether the destination exists and must be compared by content.
func restoreDestinationState(path, stage, expectedBefore string, info os.FileInfo, statErr error) (bool, error) {
	if errors.Is(statErr, os.ErrNotExist) {
		if expectedBefore != "" {
			return false, recoveryf("restore destination %q is missing %s", path, stage)
		}
		return false, nil
	}
	if statErr != nil {
		return false, statErr
	}
	if !info.Mode().IsRegular() {
		return false, recoveryf("restore destination %q is not a regular file %s", path, stage)
	}
	if expectedBefore == "" {
		return false, recoveryf("restore destination %q exists but the last checkpoint recorded it absent %s", path, stage)
	}
	return true, nil
}

// restoreFile is the temporary-file operations that must complete before a
// postimage can be published.
type restoreFile interface {
	Chmod(os.FileMode) error
	Sync() error
	Close() error
}

// prepareRestoreTemp applies the exact recorded permission, flushes, and closes
// the temporary. A failure removes the temporary so no unverified postimage is
// ever visible.
func prepareRestoreTemp(file restoreFile, tempPath string, perm os.FileMode) error {
	if err := file.Chmod(recordPerm(perm)); err != nil {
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
	return nil
}

// linkNoClobber publishes tempPath at dest only when dest does not already
// exist. The same-directory hard link is atomic, so a destination that appears
// after the last checkpoint is never overwritten.
func linkNoClobber(tempPath, dest string) error {
	return os.Link(tempPath, dest)
}

// removeRestoreTemp removes a restore temporary after publication or on a
// refused publication.
func removeRestoreTemp(tempPath, dest string, perm os.FileMode) error {
	return removeRestoreTempFor(runtime.GOOS, tempPath, dest, perm, os.Remove, os.Chmod)
}

// removeRestoreTempFor removes a restore temporary using the cleanup rule for
// goos. Windows refuses to delete a read-only file, so a failed removal clears
// the read-only attribute and retries. When the temporary was already linked at
// dest, dest shares the inode and its recorded permission is restored after the
// temporary is gone; an unpublished temporary (dest empty) needs no restore.
// remove and chmod are injected so both platform rules are testable on either
// host.
func removeRestoreTempFor(goos, tempPath, dest string, perm os.FileMode, remove func(string) error, chmod func(string, os.FileMode) error) error {
	err := remove(tempPath)
	if err == nil || goos != "windows" {
		return err
	}
	if chmodErr := chmod(tempPath, 0o600); chmodErr != nil {
		return firstFailure(err, chmodErr)
	}
	if removeErr := remove(tempPath); removeErr != nil {
		return firstFailure(err, removeErr)
	}
	if dest == "" {
		return nil
	}
	return chmod(dest, recordPermFor(goos, perm))
}

// renameReplacement publishes tempPath at dest, removing the temporary on
// failure so an unpublished artifact never remains.
func renameReplacement(tempPath, dest string) error {
	if err := os.Rename(tempPath, dest); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}

// verifyRestoredPerm confirms the published destination still carries the exact
// recorded permission.
func verifyRestoredPerm(dest, path string, perm os.FileMode) error {
	info, err := os.Lstat(dest)
	if err != nil {
		return err
	}
	if recordPerm(info.Mode()) != recordPerm(perm) {
		return recoveryf("restored worktree %q has permissions %o, want %o", path, recordPerm(info.Mode()), recordPerm(perm))
	}
	return nil
}

func (t *Transaction) verifyOriginalWorktreeObjects(ctx context.Context) error {
	for _, path := range t.matched {
		oid := t.Original.Worktree[path]
		if oid == "" {
			return recoveryf("no recorded original object for %q", path)
		}
		if err := t.privateGit(ctx, nil, io.Discard, "cat-file", "-e", oid+"^{blob}"); err != nil {
			return recoveryf("original snapshot for %q is unavailable: %v", path, err)
		}
	}
	return nil
}

// restoreOriginalWorktree restores exact raw originals without running checkout
// conversions, checking every private object before the first publication.
func (t *Transaction) restoreOriginalWorktree(ctx context.Context) error {
	if err := t.verifyOriginalWorktreeObjects(ctx); err != nil {
		return err
	}
	for _, path := range t.matched {
		oid := t.Original.Worktree[path]
		perm, err := permFor(t.Original.Perms, path)
		if err != nil {
			return err
		}
		matches, err := t.worktreeMatches(ctx, path, oid, perm)
		if err != nil {
			return err
		}
		if matches {
			continue
		}
		if err := t.restoreBlob(ctx, oid, path, perm, t.Verified.Worktree[path]); err != nil {
			return err
		}
	}
	return nil
}

// worktreeMatches reports whether path already holds the exact recorded blob and
// permission, so rollback can leave an unchanged path untouched.
func (t *Transaction) worktreeMatches(ctx context.Context, path, oid string, perm os.FileMode) (bool, error) {
	absolute := filepath.Join(t.Root, filepath.FromSlash(path))
	info, err := os.Lstat(absolute)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	if recordPerm(info.Mode()) != recordPerm(perm) {
		return false, nil
	}
	observed, err := t.rawOID(ctx, absolute, false)
	if err != nil {
		return false, err
	}
	return observed == oid, nil
}
