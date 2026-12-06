package txn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
)

// recoverAbortedCommit restores only the worktree. Git discards its temporary
// index on abort, so there is no destination for Outgit to open or guess.
func (t *Transaction) recoverAbortedCommit(ctx context.Context, journal Journal, dryRun bool) error {
	t.Original = journal.Original
	t.IndexPath = journal.Original.IndexPath
	if !journal.ParentPrepared || journal.IndexRole != IndexTemporaryCommit || !temporaryCommitPath(*t.Repo, t.IndexPath) ||
		journal.Verified == nil || journal.Verified.IndexPath != t.IndexPath || validateIndexOID(journal.CommitTree) != nil {
		return recoveryf("no usable recorded post-commit index and journal does not prove a path-limited handoff")
	}
	t.Verified = *journal.Verified
	if err := t.checkAbortedCommit(ctx); err != nil {
		return err
	}
	paths, err := validateMatched(journal.Files)
	if err != nil || len(paths) == 0 || !slices.Equal(paths, journal.Files) {
		return recoveryf("invalid matched paths in aborted-commit journal: %v", err)
	}
	t.matched = paths
	if err := t.verifyIndexBackup(); err != nil {
		return err
	}
	if err := t.verifyOriginalWorktreeObjects(ctx); err != nil {
		return err
	}
	if err := t.verifyAbortedWorktree(ctx); err != nil || dryRun {
		return err
	}
	if err := t.checkAbortedCommit(ctx); err != nil {
		return err
	}
	// Keeping the handoff journal until verification lets a second run
	// recognize entries already restored by an interrupted recovery.
	if err := t.restoreOriginalWorktree(ctx); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Original); err != nil {
		return err
	}
	if err := t.checkAbortedCommit(ctx); err != nil {
		return err
	}
	journal.Phase = PhaseCommitted
	if err := persistJournal(t.journalPath, journal); err != nil {
		return err
	}
	return t.cleanup()
}

func (t *Transaction) checkAbortedCommit(ctx context.Context) error {
	if err := t.checkProtectedRefs(ctx, t.Original); err != nil {
		return fmt.Errorf("no usable recorded post-commit index; cannot prove Git aborted the path-limited commit: %w", err)
	}
	for _, path := range []string{t.IndexPath, t.IndexPath + ".lock"} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return recoveryf("cannot prove Git discarded its temporary commit index (%q); wait for Git to finish and retry", path)
		}
	}
	return nil
}

func (t *Transaction) verifyAbortedWorktree(ctx context.Context) error {
	if err := t.validateWorktreePaths(t.matched); err != nil {
		return err
	}
	observed, err := t.snapshotWorktree(ctx, t.matched)
	if err != nil {
		return err
	}
	for _, path := range t.matched {
		if _, err := permFor(t.Original.Perms, path); err != nil {
			return err
		}
		if !matchesWorktreeCheckpoint(observed, t.Original, path) && !matchesWorktreeCheckpoint(observed, t.Verified, path) {
			return recoveryf("matched worktree path %q is neither the original nor the verified Outgit result; no files were restored", path)
		}
	}
	return nil
}

func matchesWorktreeCheckpoint(observed worktreeSnapshot, checkpoint Checkpoint, path string) bool {
	oid, hasOID := checkpoint.Worktree[path]
	perm, hasPerm := checkpoint.Perms[path]
	return hasOID && hasPerm && observed.Worktree[path] == oid && observed.Perms[path] == perm
}
