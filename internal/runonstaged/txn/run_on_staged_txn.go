package txn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/outelier/core/execx"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

// ErrRecoveryRequired marks unsafe, foreign, checkpoint, conflict, or held-lock
// states. Callers map it to the recovery exit and must not delete the journal or
// backups. A held lock is additionally preserved as lockx.ErrHeld.
var ErrRecoveryRequired = errors.New("transaction recovery required")

// ErrRestoreConflict marks a failed or unsupported reconciliation of the
// original unstaged worktree with the task result. It is returned before any
// live index write, so the caller may attempt the ordinary pre-restage Rollback.
var ErrRestoreConflict = errors.New("unstaged changes cannot be reconciled with task output")

func recoveryf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRecoveryRequired, fmt.Sprintf(format, args...))
}

func restoreConflictf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRestoreConflict, fmt.Sprintf(format, args...))
}

// Fault-injection seams keep the operating-system and Git failure paths
// deterministic on every host. Production always runs the real implementation;
// a test replaces one value for a single call and restores it. These are
// variables, not decisions, so they add no coverage outcomes.
var (
	mkdirAllFn         = os.MkdirAll
	readFileFn         = os.ReadFile
	hashFileFn         = hashFile
	persistJournalFn   = persistJournal
	syncDirIfExistsFn  = syncDirIfExists
	snapshotWorktreeFn = (*Transaction).snapshotWorktree
	fileModeFn         = (*Transaction).fileModeRespected
)

// Transaction is one effective-index transaction. A temporary commit leaves
// its verified journal for the post-commit companion.
//
// Rollback protocol (G2.2): a task rollback is valid only before restaging.
// The live effective index must already equal Original.IndexSHA256 and no
// index.lock may be active. Rollback never replaces the index; it restores the
// matched worktree through Git, using the exact raw originals captured in
// transaction-private storage for partially staged paths, then requires the
// exact Original fingerprint. For restaging/restoring/verifying or later states,
// rollback returns ErrRecoveryRequired and leaves the journal, backup, and index
// untouched.
type Transaction struct {
	ID          string
	Repo        *gitx.Repository
	Dir         string
	Root        string
	Lease       io.Closer
	Head        string
	Branch      string
	IndexPath   string
	IndexSHA256 string
	IndexRole   string
	Partial     []string
	Original    Checkpoint
	Intended    Checkpoint
	Verified    Checkpoint

	journalPath string
	backupPath  string
	partials    []PartialRecord
	matched     []string
	restaged    []string
	startedAt   time.Time
	commitTree  string
	phase       string
	observed    bool
	modesOn     bool
	aborted     bool
	finished    bool
}

// Begin acquires the per-worktree lease first, verifies that no journal or
// transaction directory already exists, and only then creates the durable
// prepared snapshot (journal followed by the index backup). It never resolves or
// repairs a stale journal; an interrupted or failed transaction is always
// refused until recovery reconciles it.
func Begin(ctx context.Context, repo gitx.Repository, id string) (*Transaction, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	indexPath, role, err := effectiveIndex(ctx, repo)
	if err != nil {
		return nil, err
	}
	// Validate the per-worktree metadata layout before Git resolves it. This
	// refuses a non-directory, symlink, junction, or reparse redirect before any
	// path resolution can fail or any byte can be written below it.
	runOnStagedRoot := filepath.Join(repo.GitDir, "outgit", "run-on-staged")
	txnRoot := filepath.Join(runOnStagedRoot, "txn")
	if err := admitMetadataLayout(repo, runOnStagedRoot, txnRoot); err != nil {
		return nil, err
	}
	lockPath, err := gitPath(ctx, repo, "outgit/run-on-staged/lock")
	if err != nil {
		return nil, err
	}
	journalPath, err := gitPath(ctx, repo, "outgit/run-on-staged/journal.json")
	if err != nil {
		return nil, err
	}
	dir, err := gitPath(ctx, repo, "outgit/run-on-staged/txn/"+id)
	if err != nil {
		return nil, err
	}
	// Revalidate the paths Git actually resolved; a relocated or aliased
	// outcome must still be a physical descendant of the same anchor.
	if err := admitMetadataLayout(repo, filepath.Dir(lockPath), filepath.Dir(journalPath), filepath.Dir(dir)); err != nil {
		return nil, err
	}
	if err := mkdirAllFn(runOnStagedRoot, 0o755); err != nil {
		return nil, err
	}

	lease, err := lockx.Acquire(lockPath)
	if err != nil {
		if errors.Is(err, lockx.ErrHeld) {
			return nil, fmt.Errorf("%w: %w", ErrRecoveryRequired, err)
		}
		return nil, err
	}
	acquired := true
	defer func() {
		if acquired {
			_ = lease.Close()
		}
	}()

	if _, err := os.Lstat(journalPath); err == nil {
		return nil, recoveryf("an active journal exists at %s; run outgit run-on-staged recover before starting another transaction", journalPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := refuseStrandedTransactions(filepath.Dir(dir)); err != nil {
		return nil, err
	}

	t := &Transaction{
		ID:          id,
		Repo:        &repo,
		Dir:         dir,
		Root:        repo.Root,
		Lease:       lease,
		IndexPath:   indexPath,
		IndexRole:   role,
		journalPath: journalPath,
		backupPath:  filepath.Join(dir, "index.backup"),
		startedAt:   time.Now().UTC(),
	}
	// Recheck the effective index shape and its lock after acquiring the lease.
	if err := t.checkIndexState(); err != nil {
		return nil, err
	}

	head, err := t.currentHead(ctx)
	if err != nil {
		return nil, err
	}
	branch, err := t.currentBranch(ctx)
	if err != nil {
		return nil, err
	}
	merge, err := t.mergeHashes(ctx)
	if err != nil {
		return nil, err
	}
	indexHash, err := hashFileFn(indexPath)
	if err != nil {
		return nil, err
	}
	t.Head = head
	t.Branch = branch
	t.IndexSHA256 = indexHash
	t.Original = Checkpoint{
		Head:        head,
		Branch:      branch,
		IndexPath:   indexPath,
		IndexSHA256: indexHash,
		Worktree:    map[string]string{},
		Merge:       merge,
		OIDs:        map[string]string{},
	}
	t.Intended = cloneCheckpoint(t.Original)
	t.Verified = cloneCheckpoint(t.Original)

	// Write-ahead journal first, then the durable index backup. Neither step
	// mutates the index or working tree.
	if err := t.persist(PhasePrepared, &t.Original, &t.Intended, &t.Verified); err != nil {
		return nil, err
	}
	if err := t.backupIndex(); err != nil {
		return nil, err
	}
	acquired = false
	return t, nil
}

// Prepare finishes the prepared snapshot after the runner re-plans under the
// lease. It validates the matched index entries, refuse-fails on hidden
// assume-unchanged/skip-worktree paths, hashes the matched worktree through Git,
// records effective-index OIDs, captures every matched raw original blob once in
// private transaction storage, materializes the staged base for every partially
// staged path through Git's checkout conversion, and persists
// Original/Intended/Verified before any Git mutation of the effective index or
// worktree.
func (t *Transaction) Prepare(ctx context.Context, matched []string) (err error) {
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if err := t.ensurePhase(PhasePrepared); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		t.aborted = true
		if cleanupErr := t.cleanup(); cleanupErr != nil {
			err = fmt.Errorf("%w; cleanup of unmutated preparation failed: %v", err, cleanupErr)
		}
	}()
	normalized, err := validateMatched(matched)
	if err != nil {
		return err
	}
	if err := t.checkIndexState(); err != nil {
		return err
	}
	entries, err := t.validateIndexedPaths(ctx, normalized)
	if err != nil {
		return err
	}
	if err := t.validateIndexFlags(ctx, normalized); err != nil {
		return err
	}
	if err := t.validateWorktreePaths(normalized); err != nil {
		return err
	}
	t.matched = normalized

	snapshot, err := t.snapshotWorktree(ctx, normalized)
	if err != nil {
		return err
	}
	for _, path := range normalized {
		if snapshot.Worktree[path] == "" {
			return recoveryf("matched path %q is already missing from the worktree; refusing to stage an old unstaged deletion", path)
		}
	}
	t.modesOn, err = fileModeFn(t, ctx)
	if err != nil {
		return err
	}
	if t.modesOn {
		for _, path := range normalized {
			if snapshot.Modes[path] != entries[path].Mode {
				return recoveryf("matched path %q has an unstaged executable-bit change; mixed unstaged modes are refused", path)
			}
		}
	}
	oids, err := t.indexOIDs(ctx, normalized)
	if err != nil {
		return err
	}
	if err := t.captureOriginals(ctx, snapshot.Worktree); err != nil {
		return err
	}
	partials, err := t.preparePartials(ctx, normalized, entries, snapshot.Worktree)
	if err != nil {
		return err
	}
	t.partials = partials
	t.Partial = make([]string, 0, len(partials))
	for _, partial := range partials {
		t.Partial = append(t.Partial, partial.Path)
	}
	t.Original.Worktree = snapshot.Worktree
	t.Original.Modes = snapshot.Modes
	t.Original.Perms = snapshot.Perms
	t.Original.OIDs = oids
	if t.IndexRole == IndexTemporaryCommit {
		t.Original.IndexModes = indexModes(entries)
	}
	t.Intended = cloneCheckpoint(t.Original)
	t.Verified = cloneCheckpoint(t.Original)
	return t.persist(PhasePrepared, &t.Original, &t.Intended, &t.Verified)
}

// IsolateUnstaged restores the literal partial paths from the transaction's
// effective index so tasks see only staged content. The intended isolated
// worktree is durable before the effect, the live worktree must still match
// Original, and the exact matched worktree is verified before Verified
// advances. The index bytes and object database are not modified.
func (t *Transaction) IsolateUnstaged(ctx context.Context, matched []string) error {
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if err := t.ensurePhase(PhasePrepared); err != nil {
		return err
	}
	if err := t.requireSameMatched(matched); err != nil {
		return err
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Original); err != nil {
		return err
	}
	intended := cloneCheckpoint(t.Verified)
	for _, partial := range t.partials {
		intended.Worktree[partial.Path] = partial.BaseOID
	}
	if err := t.persist(PhaseIsolating, &t.Original, &intended, &t.Verified); err != nil {
		return err
	}
	// Publish the staged base that Git already rendered during Prepare. Running
	// checkout-index a second time could apply a nonrepeatable conversion or
	// widen a restrictive permission, so the private base blob is streamed
	// directly with its exact recorded permission.
	for _, partial := range t.partials {
		perm, err := permFor(t.Original.Perms, partial.Path)
		if err != nil {
			return err
		}
		if err := t.restoreBlob(ctx, partial.BaseOID, partial.Path, perm, t.Original.Worktree[partial.Path]); err != nil {
			return recoveryf("isolate unstaged path %q from the staged base: %v; journal and index backup preserved", partial.Path, err)
		}
	}
	if err := t.verifyMatchedWorktree(ctx, intended); err != nil {
		return err
	}
	t.Intended = intended
	t.Verified = cloneCheckpoint(intended)
	return t.persist(PhaseIsolating, &t.Original, &t.Intended, &t.Verified)
}

// StartTasks verifies the last verified matched content and journals the
// running intent. It does not start any process itself.
func (t *Transaction) StartTasks(ctx context.Context) error {
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if err := t.ensurePhase(PhasePrepared, PhaseIsolating); err != nil {
		return err
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
		return err
	}
	return t.persist(PhaseRunning, &t.Original, &t.Intended, &t.Verified)
}

// ObserveTasks is called after every started command has joined. It re-checks
// the protected HEAD/branch/merge/index invariants, rejects unsupported
// symlink/nonregular task output, and records the task-owned worktree hashes.
func (t *Transaction) ObserveTasks(ctx context.Context) error {
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if err := t.ensurePhase(PhaseRunning); err != nil {
		return err
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.validateWorktreePaths(t.matched); err != nil {
		return err
	}
	snapshot, err := t.snapshotWorktree(ctx, t.matched)
	if err != nil {
		return err
	}
	observed := cloneCheckpoint(t.Verified)
	observed.Worktree = snapshot.Worktree
	observed.Modes = snapshot.Modes
	observed.Perms = snapshot.Perms
	t.Verified = observed
	t.observed = true
	return t.persist(PhaseRunning, &t.Original, &t.Intended, &t.Verified)
}

// Restage prepares every partial-file postimage privately, then stages only the
// matched paths whose effective-index entry actually changes (content, deletion,
// or a mode-joined Git mode). Byte-identical entries are left untouched so a
// no-op task cannot rewrite a noninvertible smudge checkout. Preparation never
// writes the live index or object database. A failed three-way merge returns
// ErrRestoreConflict before any live index write, so the caller may perform the
// ordinary pre-restage Rollback.
func (t *Transaction) Restage(ctx context.Context, matched []string) error {
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if err := t.ensurePhase(PhaseRunning); err != nil {
		return err
	}
	if !t.observed {
		return recoveryf("ObserveTasks must record the joined task output before restaging")
	}
	if err := t.requireSameMatched(matched); err != nil {
		return err
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
		return err
	}
	// The durable backup is the comparison source for unrelated index entries.
	// Validate its existence, shape, and bytes before advancing the journal or
	// letting Git touch the live index.
	if err := t.verifyIndexBackup(); err != nil {
		return err
	}
	snapshot, err := t.snapshotWorktree(ctx, t.matched)
	if err != nil {
		return err
	}
	if err := t.prepareCandidates(ctx, snapshot.Worktree); err != nil {
		return err
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
		return err
	}
	expected, err := t.expectedStagedOIDs(ctx, snapshot.Worktree)
	if err != nil {
		return err
	}
	// Stage only the matched paths whose effective index entry actually changes.
	// Restaging an untouched path would run the clean filter on a noninvertible
	// smudge checkout and corrupt its index blob for no reason.
	toRestage := t.pathsToRestage(expected)
	// Prove the restaged result before any live index write. A run that would
	// turn a nonempty staged selection into an empty effective index diff is
	// refused here, while the verified rollback can still restore the original
	// matched worktree and staging.
	if err := t.refuseEmptyStagedResult(ctx, toRestage, expected); err != nil {
		return err
	}
	intended := cloneCheckpoint(t.Verified)
	intended.OIDs = expected
	if err := t.persist(PhaseRestaging, &t.Original, &intended, &t.Verified); err != nil {
		return err
	}
	if err := t.addPaths(ctx, toRestage); err != nil {
		return recoveryf("restage matched paths: %v", err)
	}
	if err := t.verifyUnrelatedIndex(ctx); err != nil {
		return err
	}
	observedOIDs, err := t.indexOIDs(ctx, t.matched)
	if err != nil {
		return err
	}
	for _, path := range t.matched {
		if observedOIDs[path] != expected[path] {
			return recoveryf("restaged entry for %q is %q, want %q", path, observedOIDs[path], expected[path])
		}
	}
	if err := t.verifyIndexModes(ctx, t.Verified.Modes); err != nil {
		return err
	}
	indexHash, err := hashFile(t.IndexPath)
	if err != nil {
		return err
	}
	verified := cloneCheckpoint(intended)
	verified.IndexSHA256 = indexHash
	verified.OIDs = observedOIDs
	if t.IndexRole == IndexTemporaryCommit {
		entries, err := t.matchedIndexEntries(ctx, t.matched)
		if err != nil {
			return err
		}
		verified.IndexModes = indexModes(entries)
		intended.IndexModes = cloneMap(verified.IndexModes)
	}
	t.Intended = intended
	t.Verified = verified
	t.restaged = toRestage
	return t.persist(PhaseRestaging, &t.Original, &t.Intended, &t.Verified)
}

// pathsToRestage selects the sorted matched paths whose staged content or Git
// mode would change relative to the original checkpoint. A path that would
// produce the original entry is left untouched so byte-identical no-op indexes
// stay byte-identical.
func (t *Transaction) pathsToRestage(expected map[string]string) []string {
	paths := make([]string, 0, len(t.matched))
	for _, path := range t.matched {
		changed := expected[path] != t.Original.OIDs[path]
		if !changed && t.modesOn && t.Verified.Modes[path] != t.Original.Modes[path] {
			changed = true
		}
		if changed {
			paths = append(paths, path)
		}
	}
	return paths
}

// RestagedPaths returns the sorted matched paths whose verified effective-index
// entry changed during Restage, including deletions and mode-only changes. The
// result is a defensive copy and is non-nil even when nothing changed.
func (t *Transaction) RestagedPaths() []string {
	result := make([]string, len(t.restaged))
	copy(result, t.restaged)
	return result
}

// RestoreUnstaged writes the privately prepared partial-file postimages back to
// the worktree without staging them. Every candidate fingerprint is journaled
// before publication, and the exact raw worktree fingerprint is verified after
// each write. Uncertainty is recovery-required and preserves the journal.
func (t *Transaction) RestoreUnstaged(ctx context.Context) error {
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if err := t.ensurePhase(PhaseRestaging); err != nil {
		return err
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
		return err
	}
	intended := cloneCheckpoint(t.Verified)
	for _, partial := range t.partials {
		intended.Worktree[partial.Path] = partial.CandidateOID
	}
	intended.Modes = cloneMap(t.Verified.Modes)
	intended.Perms = cloneMap(t.Verified.Perms)
	if err := t.persist(PhaseRestoring, &t.Original, &intended, &t.Verified); err != nil {
		return err
	}
	for _, partial := range t.partials {
		perm, err := permFor(t.Verified.Perms, partial.Path)
		if err != nil {
			return err
		}
		if err := t.restoreBlob(ctx, partial.CandidateOID, partial.Path, perm, t.Verified.Worktree[partial.Path]); err != nil {
			return recoveryf("restore prepared postimage for %q: %v; journal and backup preserved", partial.Path, err)
		}
	}
	snapshot, err := snapshotWorktreeFn(t, ctx, t.matched)
	if err != nil {
		return err
	}
	if !equalMaps(snapshot.Worktree, intended.Worktree) {
		return recoveryf("restored worktree does not match the prepared postimages")
	}
	if !equalMaps(snapshot.Perms, intended.Perms) {
		return recoveryf("restored worktree permissions do not match the prepared postimages")
	}
	t.Intended = intended
	t.Verified.Worktree = snapshot.Worktree
	t.Verified.Perms = snapshot.Perms
	return t.persist(PhaseRestoring, &t.Original, &t.Intended, &t.Verified)
}

// Verify performs the read-only protected-state checks and records the final
// verified checkpoint. It fails closed when HEAD, branch, merge state,
// unrelated index entries, matched index OIDs, or matched worktree content
// moved since the last verified checkpoint.
func (t *Transaction) Verify(ctx context.Context, matched []string) error {
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if err := t.ensurePhase(PhaseRestoring); err != nil {
		return err
	}
	if err := t.requireSameMatched(matched); err != nil {
		return err
	}
	if err := t.persist(PhaseVerifying, &t.Original, &t.Intended, &t.Verified); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
		return err
	}
	// Restage verified the entries. Require that exact index, rather than
	// adopting a new checksum after inspecting the worktree.
	return t.checkProtected(ctx, t.Verified)
}

// Commit advances to the durable committed phase, removes the transaction
// directory and backups, removes the journal last, and releases the lease.
// Cleanup is idempotent for an already finished or already committed
// transaction.
func (t *Transaction) Commit(ctx context.Context) error {
	if t.finished {
		return nil
	}
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if t.phase != PhaseCommitted {
		if err := t.ensurePhase(PhaseVerifying); err != nil {
			return err
		}
		if err := t.checkProtected(ctx, t.Verified); err != nil {
			return err
		}
		if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
			return err
		}
		if t.IndexRole == IndexTemporaryCommit {
			return t.awaitPostCommit(ctx)
		}
		if err := t.persist(PhaseCommitted, &t.Original, &t.Intended, &t.Verified); err != nil {
			return err
		}
	}
	if err := t.cleanup(); err != nil {
		return err
	}
	t.finished = true
	return t.Close()
}

// Rollback restores the original matched worktree only when the live effective
// index already equals the original checkpoint and every protected observable
// still matches the last verified checkpoint. It never replaces the index and
// never touches index.lock. Every matched path, partial or not, is restored from
// its exact raw original blob captured through Git before isolation, so checkout
// conversions such as mixed line endings are preserved; no patch is applied. Any
// foreign/concurrent change, or any phase at or after restaging, returns
// ErrRecoveryRequired and preserves the journal and backup.
func (t *Transaction) Rollback(ctx context.Context, cause error) error {
	_ = cause
	if t.finished {
		return nil
	}
	if err := t.ensureOpen(); err != nil {
		return err
	}
	if err := t.ensurePhase(PhasePrepared, PhaseIsolating, PhaseRunning); err != nil {
		return err
	}
	// The index must already be the original one. Do not write it.
	if err := t.checkProtected(ctx, t.Original); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
		return err
	}
	intended := cloneCheckpoint(t.Original)
	if err := t.persist(PhaseRestoring, &t.Original, &intended, &t.Verified); err != nil {
		return err
	}
	if err := t.restoreOriginalWorktree(ctx); err != nil {
		return recoveryf("restore original matched worktree: %v", err)
	}
	restored, err := t.snapshotWorktree(ctx, t.matched)
	if err != nil {
		return err
	}
	if !equalMaps(restored.Worktree, t.Original.Worktree) {
		return recoveryf("rollback did not restore the exact original worktree fingerprint")
	}
	if !equalMaps(restored.Perms, t.Original.Perms) {
		return recoveryf("rollback did not restore the exact original worktree permissions")
	}
	if err := t.checkProtected(ctx, t.Original); err != nil {
		return err
	}
	if err := t.cleanup(); err != nil {
		return err
	}
	t.finished = true
	return t.Close()
}

// Close releases the transaction lease only. It never removes the journal,
// backups, or a partially completed transaction.
func (t *Transaction) Close() error {
	if t.Lease == nil {
		return nil
	}
	err := t.Lease.Close()
	t.Lease = nil
	return err
}

func (t *Transaction) ensureOpen() error {
	if t.aborted {
		return errors.New("transaction preparation was aborted")
	}
	if t.Lease == nil || t.finished {
		return errors.New("transaction is closed")
	}
	return nil
}

func (t *Transaction) ensurePhase(allowed ...string) error {
	for _, phase := range allowed {
		if t.phase == phase {
			return nil
		}
	}
	return recoveryf("transaction phase %q does not allow this operation", t.phase)
}

func (t *Transaction) requireSameMatched(matched []string) error {
	normalized, err := validateMatched(matched)
	if err != nil {
		return err
	}
	if len(normalized) != len(t.matched) {
		return errors.New("matched set changed during the transaction")
	}
	for index, path := range normalized {
		if path != t.matched[index] {
			return errors.New("matched set changed during the transaction")
		}
	}
	return nil
}

func (t *Transaction) git(ctx context.Context, in io.Reader, indexPath string, argv ...string) ([]byte, error) {
	index := t.IndexPath
	if indexPath != "" {
		index = indexPath
	}
	args := append([]string{"git", "--no-optional-locks", "-C", t.Root}, argv...)
	var output bytes.Buffer
	err := execx.Run(ctx, execx.Command{
		Argv: args,
		Dir:  t.Root,
		Env: []string{
			"GIT_DIR=" + t.Repo.GitDir,
			"GIT_WORK_TREE=" + t.Root,
			"GIT_INDEX_FILE=" + index,
			"GIT_TERMINAL_PROMPT=0",
		},
	}, execx.Streams{In: in, Out: &output})
	if err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// currentHead resolves HEAD to a real commit. A Git failure is treated as an
// unborn branch only when HEAD is symbolic and its target ref is absent: the
// symbolic target must resolve, and `show-ref --exists` must report absence
// (exit 2). A corrupt ref, a symbolic ref whose object is missing, a broken
// symbolic target, or a detached HEAD at a missing object is a real failure.
func (t *Transaction) currentHead(ctx context.Context) (string, error) {
	output, err := t.git(ctx, nil, "", "rev-parse", "--verify", "HEAD^{commit}")
	if err == nil {
		return strings.TrimSpace(string(output)), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	unborn, unbornErr := t.headIsUnborn(ctx)
	if unbornErr != nil {
		return "", unbornErr
	}
	if unborn {
		return "", nil
	}
	return "", fmt.Errorf("resolve HEAD commit: %w", err)
}

// headIsUnborn reports whether HEAD is a symbolic ref whose target branch does
// not exist, which is the only HEAD resolution failure that is not an error.
func (t *Transaction) headIsUnborn(ctx context.Context) (bool, error) {
	output, err := t.git(ctx, nil, "", "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		if isDetachedHead(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect symbolic HEAD: %w", err)
	}
	ref := strings.TrimSpace(string(output))
	if ref == "" {
		return false, nil
	}
	if _, err := t.git(ctx, nil, "", "show-ref", "--exists", ref); err != nil {
		return classifyHeadRefLookup(err)
	}
	return false, nil
}

// classifyHeadRefLookup interprets a failed `git show-ref --exists` probe. Exit
// 2 is the only outcome that proves an unborn branch; cancellation is surfaced
// unchanged, and every other failure (including exit 1, a ref lookup error)
// fails closed with the original cause.
func classifyHeadRefLookup(err error) (bool, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	var exitErr *execx.ExitError
	if !errors.As(err, &exitErr) {
		return false, fmt.Errorf("inspect HEAD ref: %w", err)
	}
	if exitErr.Code == 2 {
		return true, nil
	}
	return false, fmt.Errorf("inspect HEAD ref: %w", err)
}

// isDetachedHead reports whether a failed `git symbolic-ref` means HEAD is
// detached. Only exit 1 is detached; every other failure must surface.
func isDetachedHead(err error) bool {
	var exitErr *execx.ExitError
	return errors.As(err, &exitErr) && exitErr.Code == 1
}

func (t *Transaction) currentBranch(ctx context.Context) (string, error) {
	output, err := t.git(ctx, nil, "", "symbolic-ref", "--quiet", "--short", "HEAD")
	if err == nil {
		return strings.TrimSpace(string(output)), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	// Exit 1 means HEAD is detached, which has no branch; every other failure
	// must surface.
	if isDetachedHead(err) {
		return "", nil
	}
	return "", fmt.Errorf("resolve current branch: %w", err)
}

func (t *Transaction) mergeHashes(ctx context.Context) (map[string]string, error) {
	result := make(map[string]string, 3)
	for _, name := range []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE"} {
		path, err := gitPath(ctx, *t.Repo, name)
		if err != nil {
			return nil, err
		}
		hash, exists, err := hashFileIfExists(path)
		if err != nil {
			return nil, err
		}
		if exists {
			result[name] = hash
		}
	}
	return result, nil
}

func (t *Transaction) backupIndex() error {
	data, err := readFileFn(t.IndexPath)
	if errors.Is(err, os.ErrNotExist) {
		data = nil
	} else if err != nil {
		return err
	}
	if actual := sha256Hex(data); actual != t.IndexSHA256 {
		return recoveryf("effective index changed while preparing the transaction")
	}
	return writeFileAtomic(t.backupPath, data)
}

// verifyIndexBackup checks the saved index shape and digest before restaging.
// A missing backup is not equivalent to an originally empty index.
func (t *Transaction) verifyIndexBackup() error {
	info, err := os.Lstat(t.backupPath)
	if errors.Is(err, os.ErrNotExist) {
		return recoveryf("index backup %q is missing; journal and transaction directory preserved", t.backupPath)
	}
	if err != nil {
		return recoveryf("index backup %q cannot be inspected: %v; journal and transaction directory preserved", t.backupPath, err)
	}
	if !info.Mode().IsRegular() {
		return recoveryf("index backup %q is not a regular file; journal and transaction directory preserved", t.backupPath)
	}
	data, err := readFileFn(t.backupPath)
	if err != nil {
		return recoveryf("index backup %q cannot be read: %v; journal and transaction directory preserved", t.backupPath, err)
	}
	if sha256Hex(data) != t.Original.IndexSHA256 {
		return recoveryf("index backup %q does not match the original index; journal and transaction directory preserved", t.backupPath)
	}
	return nil
}

// verifyMatchedWorktree compares one coherent worktree snapshot against the
// checkpoint maps that apply: content always, Git mode only when core.filemode
// is respected, and permissions only when the checkpoint recorded them.
func (t *Transaction) verifyMatchedWorktree(ctx context.Context, expected Checkpoint) error {
	if err := t.validateWorktreePaths(t.matched); err != nil {
		return err
	}
	observed, err := t.snapshotWorktree(ctx, t.matched)
	if err != nil {
		return err
	}
	if !equalMaps(observed.Worktree, expected.Worktree) {
		return recoveryf("matched worktree content changed after the last verified checkpoint")
	}
	if t.modesOn && !equalMaps(observed.Modes, expected.Modes) {
		return recoveryf("matched worktree mode changed after the last verified checkpoint")
	}
	if expected.Perms != nil && !equalMaps(observed.Perms, expected.Perms) {
		return recoveryf("matched worktree permissions changed after the last verified checkpoint")
	}
	return nil
}

func (t *Transaction) addPaths(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	var input bytes.Buffer
	for _, path := range paths {
		input.WriteString(path)
		input.WriteByte(0)
	}
	_, err := t.git(ctx, &input, "", "--literal-pathspecs", "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul")
	return err
}

func (t *Transaction) checkProtected(ctx context.Context, expected Checkpoint) error {
	if err := t.checkIndexState(); err != nil {
		return err
	}
	return t.compareProtected(ctx, expected)
}

// compareProtected does not inspect a Git lock. A recovery comparator also
// calls it while Git's designated writer may hold its own index lock.
func (t *Transaction) compareProtected(ctx context.Context, expected Checkpoint) error {
	if err := t.checkProtectedRefs(ctx, expected); err != nil {
		return err
	}
	indexHash, err := hashFile(t.IndexPath)
	if err != nil {
		return err
	}
	if indexHash != expected.IndexSHA256 {
		return recoveryf("effective index changed outside the transaction")
	}
	return nil
}

func (t *Transaction) checkProtectedRefs(ctx context.Context, expected Checkpoint) error {
	head, err := t.currentHead(ctx)
	if err != nil {
		return fmt.Errorf("%w: read HEAD: %w", ErrRecoveryRequired, err)
	}
	if head != expected.Head {
		return recoveryf("HEAD changed from %q to %q outside the transaction", expected.Head, head)
	}
	branch, err := t.currentBranch(ctx)
	if err != nil {
		return fmt.Errorf("%w: read branch: %w", ErrRecoveryRequired, err)
	}
	if branch != expected.Branch {
		return recoveryf("branch changed from %q to %q outside the transaction", expected.Branch, branch)
	}
	merge, err := t.mergeHashes(ctx)
	if err != nil {
		return err
	}
	if !equalMaps(merge, expected.Merge) {
		return recoveryf("merge metadata changed outside the transaction")
	}
	return nil
}

func (t *Transaction) verifyUnrelatedIndex(ctx context.Context) error {
	base, err := t.allEntries(ctx, t.backupPath)
	if err != nil {
		return err
	}
	current, err := t.allEntries(ctx, t.IndexPath)
	if err != nil {
		return err
	}
	matched := make(map[string]struct{}, len(t.matched))
	for _, path := range t.matched {
		matched[path] = struct{}{}
	}
	for path, entry := range base {
		if _, ok := matched[path]; ok {
			continue
		}
		if current[path] != entry {
			return recoveryf("index entry %q changed outside the matched set", path)
		}
	}
	for path := range current {
		if _, ok := matched[path]; ok {
			continue
		}
		if _, ok := base[path]; !ok {
			return recoveryf("index gained the unrelated entry %q", path)
		}
	}
	return nil
}

func (t *Transaction) persist(phase string, original, intended, verified *Checkpoint) error {
	journal := Journal{
		SchemaVersion:  JournalSchemaVersion,
		ID:             t.ID,
		PID:            os.Getpid(),
		Phase:          phase,
		StartedAt:      t.startedAt,
		Dir:            t.Dir,
		Root:           t.Root,
		IndexRole:      t.IndexRole,
		ParentPrepared: t.IndexRole == IndexTemporaryCommit,
		CommitTree:     t.commitTree,
		Original:       *original,
		Files:          append([]string{}, t.matched...),
		Patches:        []PatchRecord{},
		Partials:       append([]PartialRecord{}, t.partials...),
	}
	intendedCheckpoint := cloneCheckpoint(*intended)
	journal.Intended = &intendedCheckpoint
	verifiedCheckpoint := cloneCheckpoint(*verified)
	journal.Verified = &verifiedCheckpoint
	if err := persistJournalFn(t.journalPath, journal); err != nil {
		return err
	}
	t.phase = phase
	return nil
}

func (t *Transaction) cleanup() error {
	if err := os.RemoveAll(t.Dir); err != nil {
		return err
	}
	// Make the removal durable before the journal is deleted; the txn parent may
	// not exist yet when preparation aborts very early.
	if err := syncDirIfExistsFn(filepath.Dir(t.Dir)); err != nil {
		return err
	}
	if err := os.Remove(t.journalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(filepath.Dir(t.journalPath))
}

func splitNUL(output []byte) []string {
	records := bytes.Split(output, []byte{0})
	result := make([]string, 0, len(records))
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		result = append(result, string(record))
	}
	return result
}
