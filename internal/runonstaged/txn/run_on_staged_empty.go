package txn

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrEmptyStagedResult marks a refusal to finish a run whose tasks turned an
// originally nonempty staged selection into an empty effective Git index diff.
// It is a plain exit-1 diagnostic, not ErrRecoveryRequired: the refusal happens
// before any live index write, so the caller may perform the ordinary verified
// rollback and remove the transaction data.
var ErrEmptyStagedResult = errors.New("refusing to leave an empty staged result")

func emptyStagedResultf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrEmptyStagedResult, fmt.Sprintf(format, args...))
}

// refuseEmptyStagedResult proves that restaging would not leave the effective
// index equal to the transaction HEAD when the original staged selection was
// nonempty. It never stages anything: the expected object IDs were already
// computed by expectedStagedOIDs, and HEAD metadata plus the original index
// supply the only other comparison inputs.
//
// Unrelated staged paths keep the result nonempty. An unborn HEAD has the empty
// tree, so the result is empty only when every changed entry is deleted.
func (t *Transaction) refuseEmptyStagedResult(ctx context.Context, toRestage []string, expected map[string]string) error {
	if len(toRestage) == 0 {
		return nil
	}
	baseline, err := t.baselineStagedPaths(ctx)
	if err != nil {
		return recoveryf("inspect the original staged state: %v", err)
	}
	// An intentionally empty staged selection is preserved.
	if len(baseline) == 0 {
		return nil
	}
	restaged := make(map[string]struct{}, len(toRestage))
	for _, path := range toRestage {
		restaged[path] = struct{}{}
	}
	// A staged path outside the changed set keeps its original difference from
	// HEAD, so the result cannot be empty.
	for _, path := range baseline {
		if _, ok := restaged[path]; !ok {
			return nil
		}
	}

	if t.Head == "" {
		// The empty tree has no entries, so only deletions make an empty result.
		for _, path := range toRestage {
			if expected[path] != "" {
				return nil
			}
		}
		return emptyStagedResultf("the tasks reverted the original staged selection to HEAD; no staged changes would remain to commit")
	}

	head, err := t.headTreeEntries(ctx, toRestage)
	if err != nil {
		return recoveryf("read HEAD entries for the empty-result proof: %v", err)
	}
	var modes map[string]string
	if !t.modesOn {
		modes, err = t.originalIndexModes(ctx, toRestage)
		if err != nil {
			return recoveryf("read original index modes for the empty-result proof: %v", err)
		}
	}
	for _, path := range toRestage {
		want := expected[path]
		entry, present := head[path]
		if want == "" {
			// A deletion equals HEAD only when HEAD has no entry for the path.
			if present {
				return nil
			}
			continue
		}
		if !present {
			return nil
		}
		mode := t.Verified.Modes[path]
		if !t.modesOn {
			// Git ignores the worktree mode when core.filemode is not respected,
			// so the staged entry keeps the original index mode.
			mode = modes[path]
		}
		if entry.OID != want || entry.Mode != mode {
			return nil
		}
	}
	return emptyStagedResultf("the tasks reverted the original staged selection to HEAD; no staged changes would remain to commit")
}

// baselineStagedPaths returns the paths whose original effective-index entry
// differs from the transaction HEAD. For an unborn HEAD that is every recorded
// index path. The read uses the verified original index backup, not the live
// index, and stages nothing.
func (t *Transaction) baselineStagedPaths(ctx context.Context) ([]string, error) {
	if t.Head == "" {
		list, err := t.entriesFor(ctx, t.backupPath, nil)
		if err != nil {
			return nil, err
		}
		paths := make([]string, 0, len(list))
		for _, entry := range list {
			paths = append(paths, entry.Path)
		}
		return paths, nil
	}
	output, err := t.git(ctx, nil, t.backupPath, "diff-index", "--cached", "--name-only", "-z",
		"--no-renames", "--ignore-submodules=none", t.Head, "--")
	if err != nil {
		return nil, err
	}
	return splitNUL(output), nil
}

// originalIndexModes reads the verified original effective-index mode for every
// requested path. It reuses the index-entry parser and never consults the
// worktree. Prepare already proved every requested path has a stage-0 entry.
func (t *Transaction) originalIndexModes(ctx context.Context, paths []string) (map[string]string, error) {
	list, err := t.entriesFor(ctx, t.backupPath, paths)
	if err != nil {
		return nil, err
	}
	modes := make(map[string]string, len(list))
	for _, entry := range list {
		modes[entry.Path] = entry.Mode
	}
	return modes, nil
}

// headEntry is one literal HEAD tree record: its Git mode and blob or object ID.
type headEntry struct {
	Mode string
	OID  string
}

// headTreeEntries reads the literal HEAD entries for the requested paths. A
// path absent from HEAD is simply absent from the map. Git already guarantees
// one well-formed record per path, so only the record shape is parsed.
func (t *Transaction) headTreeEntries(ctx context.Context, paths []string) (map[string]headEntry, error) {
	argv := []string{"--literal-pathspecs", "ls-tree", "-r", "-z", "--full-tree", t.Head, "--"}
	argv = append(argv, paths...)
	output, err := t.git(ctx, nil, "", argv...)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]headEntry, len(paths))
	for _, record := range splitNUL(output) {
		tab := strings.IndexByte(record, '\t')
		if tab < 0 {
			return nil, fmt.Errorf("malformed ls-tree record %q: missing path separator", record)
		}
		fields := strings.SplitN(record[:tab], " ", 3)
		if len(fields) != 3 {
			return nil, fmt.Errorf("malformed ls-tree record %q: want mode, type, and object ID", record)
		}
		entries[record[tab+1:]] = headEntry{Mode: fields[0], OID: fields[2]}
	}
	return entries, nil
}
