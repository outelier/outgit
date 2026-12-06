package txn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/outelier/core/gitx"
)

// RecoveryResult describes the result, or the would-be result of a dry run.
// Required includes refusals that deliberately preserve all transaction evidence.
type RecoveryResult struct {
	SchemaVersion int    `json:"schema_version"`
	State         string `json:"state"`
	Journal       string `json:"journal"`
}

// Recover considers only durable evidence. It does not load configuration or
// rerun tasks. A dry run never opens the lease or writes any state.
func Recover(ctx context.Context, repo gitx.Repository, dryRun bool) (RecoveryResult, error) {
	result := RecoveryResult{SchemaVersion: JournalSchemaVersion, State: "required"}
	t, err := locateJournalTransaction(ctx, repo)
	if err != nil {
		return result, fmt.Errorf("%w: inspect recovery state: %w", ErrRecoveryRequired, err)
	}
	if t == nil {
		result.State = "none"
		return result, nil
	}
	result.Journal = t.journalPath
	if !dryRun {
		if err := t.acquireJournalLease(); err != nil {
			return result, err
		}
		defer func() { _ = t.Close() }()
	}
	journal, err := readJournal(t.journalPath)
	if err != nil {
		return result, fmt.Errorf("%w: read journal %s: %w", ErrRecoveryRequired, t.journalPath, err)
	}
	if err := t.admitJournal(journal); err != nil {
		return result, err
	}
	if journal.PID <= 0 || journal.StartedAt.IsZero() {
		return result, recoveryf("journal at %s lacks transaction diagnostics", t.journalPath)
	}
	state, err := t.recoverJournal(ctx, journal, dryRun)
	if err != nil {
		return result, fmt.Errorf("%w: preserved journal at %s: %w", ErrRecoveryRequired, t.journalPath, err)
	}
	result.State = state
	return result, nil
}

func (t *Transaction) recoverJournal(ctx context.Context, journal Journal, dryRun bool) (string, error) {
	switch journal.Phase {
	case PhaseCommitted:
		return "committed", t.recoveryCleanup(dryRun)
	case PhaseAwaitingPostCommit:
		if journal.PostCommitIndex == "" && journal.PostCommitHead == "" {
			return "restored", t.recoverAbortedCommit(ctx, journal, dryRun)
		}
		return "committed", t.recoverPostCommit(ctx, journal, dryRun)
	}
	if err := t.recoverEffectiveIndex(ctx, journal, dryRun); err != nil {
		return "", err
	}
	return "restored", nil
}

func (t *Transaction) recoveryCleanup(dryRun bool) error {
	if dryRun {
		return nil
	}
	return t.cleanup()
}

func (t *Transaction) recoverPostCommit(ctx context.Context, journal Journal, dryRun bool) error {
	if !filepath.IsAbs(journal.PostCommitIndex) || journal.PostCommitIndex != filepath.Clean(journal.PostCommitIndex) {
		return recoveryf("no usable recorded post-commit index; inspect HEAD and the transaction evidence without guessing a destination")
	}
	if !journal.ParentPrepared || journal.IndexRole != IndexTemporaryCommit || !temporaryCommitPath(*t.Repo, journal.Original.IndexPath) || validateIndexOID(journal.PostCommitHead) != nil {
		return recoveryf("journal does not prove an owned post-commit destination and HEAD")
	}
	if _, err := resolvePostCommitIndex(*t.Repo, journal.PostCommitIndex); err != nil {
		return err
	}
	t.Original = journal.Original
	if err := t.verifyIndexBackup(); err != nil {
		return err
	}
	if !dryRun {
		return t.finishPostCommit(ctx, journal)
	}
	compare, err := t.postCommitComparison(ctx, journal)
	if err != nil {
		return err
	}
	_, err = compare(ctx)
	return err
}

func (t *Transaction) recoverEffectiveIndex(ctx context.Context, journal Journal, dryRun bool) error {
	if journal.IndexRole != IndexReal && journal.IndexRole != IndexAlternateStandalone {
		return recoveryf("interrupted commit index is not a standalone recovery target; finish or abort the Git commit and inspect the journal")
	}
	t.Original = journal.Original
	t.IndexPath = t.Original.IndexPath
	if !filepath.IsAbs(t.IndexPath) || t.IndexPath != filepath.Clean(t.IndexPath) || IsLockPath(t.IndexPath) {
		return recoveryf("unsafe recorded effective index %q", t.IndexPath)
	}
	paths, err := validateMatched(journal.Files)
	if err != nil || !slices.Equal(paths, journal.Files) {
		return recoveryf("invalid matched paths in recovery journal: %v", err)
	}
	t.matched = paths
	if journal.Phase == PhasePrepared {
		if err := t.checkProtected(ctx, t.Original); err != nil {
			return err
		}
		if err := t.verifyMatchedWorktree(ctx, t.Original); err != nil {
			return err
		}
		// Begin publishes the initial journal before writing the optional empty
		// index backup; no mutations can have happened at that checkpoint.
		if _, err := os.Lstat(t.backupPath); len(paths) != 0 || !errors.Is(err, os.ErrNotExist) {
			if err := t.verifyIndexBackup(); err != nil {
				return err
			}
		}
		return t.recoveryCleanup(dryRun)
	}
	if journal.Verified == nil || len(paths) == 0 {
		return recoveryf("journal is missing the last verified checkpoint or matched paths")
	}
	t.Verified = *journal.Verified
	if t.Verified.IndexPath != t.IndexPath || t.Verified.Head != t.Original.Head ||
		t.Verified.Branch != t.Original.Branch || !equalMaps(t.Verified.Merge, t.Original.Merge) {
		return recoveryf("verified checkpoint does not describe the original repository state")
	}
	if err := t.checkIndexState(); err != nil {
		return err
	}
	if err := t.verifyIndexBackup(); err != nil {
		return err
	}
	if err := t.verifyOriginalWorktreeObjects(ctx); err != nil {
		return err
	}
	compare, err := t.rollbackComparison(ctx)
	if err != nil {
		return err
	}
	changes, err := compare(ctx)
	if err != nil || dryRun {
		return err
	}
	return t.restoreWithJournal(ctx, journal, compare, len(changes) != 0)
}

func (t *Transaction) rollbackComparison(ctx context.Context) (func(context.Context) ([]IndexEntry, error), error) {
	backup := Transaction{Repo: t.Repo, Root: t.Root, IndexPath: t.backupPath}
	original, err := backup.matchedIndexEntries(ctx, t.matched)
	if err != nil {
		return nil, err
	}
	if len(original) != len(t.matched) {
		return nil, recoveryf("index backup does not contain every original matched path")
	}
	for path, entry := range original {
		if entry.OID != t.Original.OIDs[path] {
			return nil, recoveryf("index backup and journal disagree for %q", path)
		}
		if _, err := permFor(t.Original.Perms, path); err != nil {
			return nil, err
		}
	}
	return func(ctx context.Context) ([]IndexEntry, error) {
		if err := t.compareProtected(ctx, t.Verified); err != nil {
			return nil, err
		}
		if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
			return nil, err
		}
		observed, err := t.matchedIndexEntries(ctx, t.matched)
		if err != nil {
			return nil, err
		}
		for _, path := range t.matched {
			if oid, known := t.Verified.OIDs[path]; !known || observed[path].OID != oid {
				return nil, recoveryf("last verified index entry for %q is not proven", path)
			}
		}
		return t.reconciliationChanges(ctx, t.matched, observed, original)
	}, nil
}

func (t *Transaction) restoreWithJournal(ctx context.Context, journal Journal, compare func(context.Context) ([]IndexEntry, error), changeIndex bool) error {
	journal.Phase, journal.Intended = PhaseRestoring, &t.Original
	if err := persistJournal(t.journalPath, journal); err != nil {
		return err
	}
	if changeIndex {
		if err := t.compareAndUpdateIndex(ctx, compare); err != nil {
			return err
		}
		if err := t.observeRecoveredIndex(ctx); err != nil {
			return err
		}
		journal.Verified = &t.Verified
		if err := persistJournal(t.journalPath, journal); err != nil {
			return err
		}
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.restoreOriginalWorktree(ctx); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Original); err != nil {
		return err
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	journal.Phase = PhaseCommitted
	if err := persistJournal(t.journalPath, journal); err != nil {
		return err
	}
	return t.cleanup()
}

func (t *Transaction) observeRecoveredIndex(ctx context.Context) error {
	digest, err := hashFile(t.IndexPath)
	if err != nil {
		return err
	}
	backup := Transaction{Repo: t.Repo, Root: t.Root, IndexPath: t.backupPath}
	original, err := backup.matchedIndexEntries(ctx, t.matched)
	if err != nil {
		return err
	}
	observed, err := t.matchedIndexEntries(ctx, t.matched)
	if err != nil {
		return err
	}
	if !maps.Equal(original, observed) {
		return recoveryf("recovered index does not match the original staged entries")
	}
	if err := t.verifyUnrelatedIndex(ctx); err != nil {
		return err
	}
	verified := cloneCheckpoint(t.Verified)
	verified.IndexSHA256, verified.OIDs = digest, cloneMap(t.Original.OIDs)
	if err := t.checkProtected(ctx, verified); err != nil {
		return err
	}
	t.Verified = verified
	return nil
}
