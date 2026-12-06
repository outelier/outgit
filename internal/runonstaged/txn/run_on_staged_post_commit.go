package txn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

// writePostCommitJournal is the atomic journal write used once the destination
// has been resolved. It is a variable so a deterministic fault can prove the
// refusal path without relying on platform-specific write permissions.
var writePostCommitJournal = persistJournal

func indexModes(entries map[string]IndexEntry) map[string]string {
	modes := make(map[string]string, len(entries))
	for path, entry := range entries {
		modes[path] = entry.Mode
	}
	return modes
}

func (t *Transaction) awaitPostCommit(ctx context.Context) error {
	// write-tree may update its cache-tree extension. Run it on a verified
	// private copy so Git's prepared parent and effective index stay untouched.
	data, err := os.ReadFile(t.IndexPath)
	if err != nil || sha256Hex(data) != t.Verified.IndexSHA256 {
		return recoveryf("cannot prove temporary index for post-commit handoff: %v", err)
	}
	copyPath := filepath.Join(t.Dir, "commit-index")
	if err := writeFileAtomic(copyPath, data); err != nil {
		return recoveryf("capture verified commit index: %v", err)
	}
	tree, err := t.git(ctx, nil, copyPath, "write-tree")
	if err != nil {
		return recoveryf("resolve verified commit tree: %v", err)
	}
	t.commitTree = strings.TrimSpace(string(tree))
	if err := validateIndexOID(t.commitTree); err != nil {
		return recoveryf("invalid verified commit tree: %v", err)
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.persist(PhaseAwaitingPostCommit, &t.Original, &t.Intended, &t.Verified); err != nil {
		return err
	}
	return t.Close()
}

// PostCommit reconciles only the destination exported by Git. A normal commit
// has no handoff, so its companion does nothing. Authorization is checked for
// an active handoff before accepting an export or writing any journal bytes.
func PostCommit(ctx context.Context, repo gitx.Repository, export string, authorize func() error) error {
	t, err := openJournalTransaction(ctx, repo)
	if err != nil || t == nil {
		return err
	}
	defer func() { _ = t.Close() }()
	if err := authorize(); err != nil {
		return recoveryf("%v; preserved journal at %s", err, t.journalPath)
	}
	journal, err := readJournal(t.journalPath)
	if err != nil {
		return recoveryf("read post-commit journal: %v", err)
	}
	if err := t.admitJournal(journal); err != nil {
		return err
	}
	if journal.Phase != PhaseAwaitingPostCommit || !journal.ParentPrepared || journal.IndexRole != IndexTemporaryCommit || !temporaryCommitPath(repo, journal.Original.IndexPath) {
		return recoveryf("journal at %s is not a verified path-limited handoff; do not overwrite it", t.journalPath)
	}
	index, err := resolvePostCommitIndex(repo, export)
	if err != nil {
		return err
	}
	if journal.PostCommitIndex != "" && !sameIndexLocation(journal.PostCommitIndex, index) {
		return recoveryf("post-commit export %q differs from recorded destination %q", index, journal.PostCommitIndex)
	}
	t.IndexPath = index
	head, err := t.verifyPostCommitHead(ctx, journal)
	if err != nil {
		return err
	}
	journal.PostCommitIndex = index
	journal.PostCommitHead = head
	if err := writePostCommitJournal(t.journalPath, journal); err != nil {
		return recoveryf("record post-commit destination: %v", err)
	}
	return t.finishPostCommit(ctx, journal)
}

func resolvePostCommitIndex(repo gitx.Repository, export string) (string, error) {
	if export == "" {
		return "", recoveryf("Git did not export GIT_INDEX_FILE for post-commit; preserve the journal and inspect the commit's actual index")
	}
	index := exportedIndex(repo.Root, export)
	if IsLockPath(index) {
		return "", recoveryf("post-commit index %q is a lock path; no index was changed", index)
	}
	if err := checkIndexFile(index); err != nil {
		return "", recoveryf("post-commit index %q is unsafe: %v", index, err)
	}
	file, err := os.Open(index)
	if err != nil {
		return "", recoveryf("post-commit index %q is unreadable; preserve the journal and inspect the exported index: %v", index, err)
	}
	return index, file.Close()
}

// openJournalTransaction leases the worktree before loading journal evidence.
func openJournalTransaction(ctx context.Context, repo gitx.Repository) (*Transaction, error) {
	t, err := locateJournalTransaction(ctx, repo)
	if err != nil || t == nil {
		return nil, err
	}
	if err := t.acquireJournalLease(); err != nil {
		return nil, err
	}
	return t, nil
}

// locateJournalTransaction does not open the lease or read the journal. An
// absent journal does not create state.
func locateJournalTransaction(ctx context.Context, repo gitx.Repository) (*Transaction, error) {
	root := filepath.Join(repo.GitDir, "outgit", "run-on-staged")
	if err := admitMetadataLayout(repo, root); err != nil {
		return nil, err
	}
	root, err := gitPath(ctx, repo, "outgit/run-on-staged")
	if err != nil {
		return nil, err
	}
	if err := admitMetadataLayout(repo, root); err != nil {
		return nil, err
	}
	path := filepath.Join(root, "journal.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		txnRoot := filepath.Join(root, "txn")
		if err := admitMetadataLayout(repo, txnRoot); err != nil {
			return nil, err
		}
		return nil, refuseStrandedTransactions(txnRoot)
	}
	if err := requireRegularJournal(path, info, err); err != nil {
		return nil, err
	}
	return &Transaction{Repo: &repo, Root: repo.Root, journalPath: path}, nil
}

// requireRegularJournal accepts only a statted regular journal file.
func requireRegularJournal(path string, info os.FileInfo, err error) error {
	if err != nil || !info.Mode().IsRegular() {
		return recoveryf("cannot inspect regular journal at %s: %v", path, err)
	}
	return nil
}

func (t *Transaction) acquireJournalLease() error {
	lease, err := lockx.Acquire(filepath.Join(filepath.Dir(t.journalPath), "lock"))
	if err != nil {
		return fmt.Errorf("%w: acquire transaction lease (wait for the holder; do not remove the lock): %w", ErrRecoveryRequired, err)
	}
	t.Lease = lease
	return nil
}

func (t *Transaction) admitJournal(journal Journal) error {
	if err := validateID(journal.ID); err != nil {
		return recoveryf("invalid journal transaction ID: %v", err)
	}
	dir := filepath.Join(filepath.Dir(t.journalPath), "txn", journal.ID)
	if !sameFileOrPath(dir, journal.Dir) || !sameFileOrPath(t.Root, journal.Root) {
		return recoveryf("journal paths do not identify this worktree and transaction")
	}
	if err := admitMetadataLayout(*t.Repo, dir); err != nil {
		return err
	}
	t.Dir = dir
	t.backupPath = filepath.Join(dir, "index.backup")
	return nil
}

func (t *Transaction) postCommitComparison(ctx context.Context, journal Journal) (func(context.Context) ([]IndexEntry, error), error) {
	t.IndexPath = journal.PostCommitIndex
	if journal.Verified == nil || validateIndexOID(journal.CommitTree) != nil {
		return nil, recoveryf("post-commit journal lacks a verified commit tree and entries")
	}
	paths, err := validateMatched(journal.Files)
	if err != nil || len(paths) == 0 || !slices.Equal(paths, journal.Files) {
		return nil, recoveryf("invalid matched paths in post-commit journal: %v", err)
	}
	before, err := checkpointEntries(journal.Original, paths)
	if err != nil {
		return nil, err
	}
	after, err := checkpointEntries(*journal.Verified, paths)
	if err != nil {
		return nil, err
	}
	if err := t.verifyCommitEntries(ctx, journal.CommitTree, paths, after); err != nil {
		return nil, err
	}
	return func(ctx context.Context) ([]IndexEntry, error) {
		if _, err := t.verifyPostCommitHead(ctx, journal); err != nil {
			return nil, err
		}
		return t.reconciliationChanges(ctx, paths, before, after)
	}, nil
}

func (t *Transaction) finishPostCommit(ctx context.Context, journal Journal) error {
	compare, err := t.postCommitComparison(ctx, journal)
	if err != nil {
		return err
	}
	changes, err := compare(ctx)
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		if err := t.compareAndUpdateIndex(ctx, compare); err != nil {
			return err
		}
		changes, err = compare(ctx)
		if err != nil || len(changes) != 0 {
			return recoveryf("post-commit index could not be verified after reconciliation: %v", err)
		}
	}
	journal.Phase = PhaseCommitted
	if err := persistJournal(t.journalPath, journal); err != nil {
		return recoveryf("record completed post-commit reconciliation: %v", err)
	}
	if err := t.cleanup(); err != nil {
		return recoveryf("clean up completed post-commit reconciliation: %v", err)
	}
	return nil
}

func (t *Transaction) verifyPostCommitHead(ctx context.Context, journal Journal) (string, error) {
	head, err := t.currentHead(ctx)
	if err != nil || head == "" || head == journal.Original.Head {
		return "", recoveryf("cannot verify a new HEAD after path-limited commit: %v", err)
	}
	branch, err := t.currentBranch(ctx)
	if err != nil || branch != journal.Original.Branch {
		return "", recoveryf("post-commit branch differs from the recorded branch: %v", err)
	}
	if journal.PostCommitHead != "" && head != journal.PostCommitHead {
		return "", recoveryf("HEAD changed after the post-commit export was recorded")
	}
	commit, err := t.git(ctx, nil, "", "--no-replace-objects", "show", "-s", "--format=%T%n%P", "--no-notes", "--no-show-signature", head)
	tree, parents, _ := strings.Cut(string(commit), "\n")
	if err != nil || tree != journal.CommitTree {
		return "", recoveryf("new HEAD does not match the verified path-limited commit tree: %v", err)
	}
	if journal.PostCommitHead != "" || strings.TrimSpace(parents) == journal.Original.Head {
		return head, nil
	}
	// Git also permits path-limited amend; it keeps the original parents.
	originalParents, err := t.git(ctx, nil, "", "--no-replace-objects", "show", "-s", "--format=%P", "--no-notes", "--no-show-signature", journal.Original.Head)
	if err != nil || strings.TrimSpace(parents) != strings.TrimSpace(string(originalParents)) {
		return "", recoveryf("new HEAD has unexpected parents after path-limited commit: %v", err)
	}
	return head, nil
}

func (t *Transaction) verifyCommitEntries(ctx context.Context, tree string, paths []string, expected map[string]IndexEntry) error {
	args := []string{"--no-replace-objects", "--literal-pathspecs", "ls-tree", "-z", "--full-tree", "--format=%(objectmode) %(objectname) 0%x09%(path)", tree, "--"}
	output, err := t.git(ctx, nil, "", append(args, paths...)...)
	if err != nil {
		return recoveryf("read verified commit entries: %v", err)
	}
	entries, err := parseIndexEntries(output)
	if err != nil || len(entries) != len(expected) {
		return recoveryf("verified commit tree does not match the recorded entries: %v", err)
	}
	for _, entry := range entries {
		if entry != expected[entry.Path] {
			return recoveryf("verified commit entry for %q differs from the journal", entry.Path)
		}
	}
	return nil
}

func checkpointEntries(cp Checkpoint, paths []string) (map[string]IndexEntry, error) {
	entries := make(map[string]IndexEntry, len(paths))
	for _, path := range paths {
		oid, ok := cp.OIDs[path]
		mode := cp.IndexModes[path]
		if ok && oid == "" && mode == "" {
			continue // A verified deletion has an explicit empty OID.
		}
		if !ok || validateIndexOID(oid) != nil || mode != "100644" && mode != "100755" {
			return nil, recoveryf("invalid journal index entry for %q", path)
		}
		entries[path] = IndexEntry{Path: path, OID: oid, Mode: mode, Stage: "0"}
	}
	return entries, nil
}

func (t *Transaction) matchedIndexEntries(ctx context.Context, paths []string) (map[string]IndexEntry, error) {
	list, err := t.entriesFor(ctx, t.IndexPath, paths)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]IndexEntry, len(list))
	for _, entry := range list {
		_, duplicate := entries[entry.Path]
		_, matched := slices.BinarySearch(paths, entry.Path)
		if duplicate || !matched || entry.Stage != "0" {
			return nil, recoveryf("unexpected or unmerged index entry for %q", entry.Path)
		}
		entries[entry.Path] = entry
	}
	return entries, nil
}

func (t *Transaction) reconciliationChanges(ctx context.Context, paths []string, before, after map[string]IndexEntry) ([]IndexEntry, error) {
	entries, err := t.matchedIndexEntries(ctx, paths)
	if err != nil {
		return nil, err
	}
	var changes []IndexEntry
	var changedPaths []string
	for _, path := range paths {
		if entries[path] == after[path] {
			continue
		}
		if entries[path] != before[path] {
			return nil, recoveryf("unexpected destination index entry for %q; left the index unchanged", path)
		}
		next, exists := after[path]
		if !exists {
			next = IndexEntry{Mode: "0", OID: strings.Repeat("0", len(before[path].OID)), Path: path}
		}
		changes = append(changes, next)
		if _, exists := entries[path]; exists {
			changedPaths = append(changedPaths, path)
		}
	}
	if err := t.validateIndexFlags(ctx, changedPaths); err != nil {
		return nil, err
	}
	return changes, nil
}
