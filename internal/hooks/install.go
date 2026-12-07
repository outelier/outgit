package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	json "encoding/json/v2"
)

// Install publishes the named configured hooks. When the batch selects
// pre-commit, cleanup is the desired automatic role of the single post-commit
// wrapper, so a reinstall also reconciles that role in either direction.
func (s Store) Install(ctx context.Context, names []string, binary string, cleanup bool) ([]Status, error) {
	names = sortedNames(names)
	if err := validateNames(names); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, nil
	}
	if !filepath.IsAbs(binary) {
		return nil, errors.New("hook binary path must be absolute")
	}

	preSelected := slices.Contains(names, "pre-commit")
	postSelected := slices.Contains(names, PostCommitHook)
	inspectNames := slices.Clone(names)
	if preSelected && !postSelected {
		inspectNames = append(inspectNames, PostCommitHook)
	}
	state, entries, err := s.openHooks(ctx, sortedNames(inspectNames))
	if err != nil {
		return nil, err
	}
	defer state.close()

	affectedPost := false
	if preSelected && !postSelected {
		record, recorded := state.registry.Hooks[PostCommitHook]
		affectedPost = cleanup || (recorded && record.Internal)
	}
	if preSelected && !postSelected && !affectedPost {
		entries = slices.DeleteFunc(entries, func(entry inspectedHook) bool { return entry.status.Name == PostCommitHook })
	}

	desired := desiredInstallRoles(entries, names, cleanup)
	plan, statuses, err := state.planRoles(entries, desired, binary)
	if err != nil {
		return nil, err
	}
	if !plan.empty() {
		if err := state.applyPlan(plan, state.writeRegistry); err != nil {
			return nil, err
		}
	}
	return statuses, nil
}

func desiredInstallRoles(entries []inspectedHook, names []string, cleanup bool) map[string]desiredHook {
	selected := make(map[string]struct{}, len(names))
	for _, name := range names {
		selected[name] = struct{}{}
	}
	preSelected := slices.Contains(names, "pre-commit")
	result := make(map[string]desiredHook, len(entries))
	for _, entry := range entries {
		current := entry.status
		desired := desiredHook{
			present:    current.State != "absent",
			configured: current.Configured,
			internal:   current.Internal,
		}
		if _, ok := selected[current.Name]; ok {
			desired.present = true
			desired.configured = true
			desired.internal = current.Name == PostCommitHook && (current.Internal || (preSelected && cleanup))
		} else {
			// The caller only adds an entry outside the selection for the
			// post-commit wrapper it reconciles with its cleanup role.
			desired.configured = current.Configured
			desired.internal = cleanup
			desired.present = desired.configured || desired.internal
		}
		result[current.Name] = desired
	}
	return result
}

// Uninstall removes the selected owned wrappers. Uninstalling pre-commit also
// drops the automatic cleanup reason; uninstalling post-commit only disables
// configured commands while cleanup still needs the wrapper.
func (s Store) Uninstall(ctx context.Context, names []string) ([]Status, error) {
	names = sortedNames(names)
	if err := validateNames(names); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, nil
	}

	preSelected := slices.Contains(names, "pre-commit")
	postSelected := slices.Contains(names, PostCommitHook)
	inspectNames := slices.Clone(names)
	if preSelected && !postSelected {
		inspectNames = append(inspectNames, PostCommitHook)
	}
	state, entries, err := s.openHooks(ctx, sortedNames(inspectNames))
	if err != nil {
		return nil, err
	}
	defer state.close()

	if preSelected && !postSelected {
		record, recorded := state.registry.Hooks[PostCommitHook]
		if !recorded || !record.Internal {
			entries = slices.DeleteFunc(entries, func(entry inspectedHook) bool { return entry.status.Name == PostCommitHook })
		}
	}

	desired := desiredUninstallRoles(entries, names)
	plan, statuses, err := state.planRoles(entries, desired, "")
	if err != nil {
		return nil, err
	}
	if !plan.empty() {
		if err := state.applyPlan(plan, state.writeRegistry); err != nil {
			return nil, err
		}
	}
	return statuses, nil
}

func desiredUninstallRoles(entries []inspectedHook, names []string) map[string]desiredHook {
	selected := make(map[string]struct{}, len(names))
	for _, name := range names {
		selected[name] = struct{}{}
	}
	preSelected := slices.Contains(names, "pre-commit")
	result := make(map[string]desiredHook, len(entries))
	for _, entry := range entries {
		current := entry.status
		desired := desiredHook{configured: current.Configured, internal: current.Internal, present: current.State != "absent"}
		if _, ok := selected[current.Name]; ok {
			if current.Name == PostCommitHook {
				// A simultaneous pre-commit uninstall removes the driver of the
				// cleanup reason; otherwise the wrapper stays for cleanup.
				desired.configured = false
				if preSelected {
					desired.internal = false
				}
				desired.required = true
				desired.present = desired.internal
			} else {
				desired = desiredHook{required: true}
			}
		} else {
			// The caller retains an entry outside the selection only for the
			// recorded post-commit wrapper that still carries cleanup.
			desired.internal = false
			desired.present = desired.configured
		}
		result[current.Name] = desired
	}
	return result
}

type desiredHook struct {
	present    bool
	required   bool
	configured bool
	internal   bool
}

// planRoles preflights the complete desired set before any file or registry
// bytes change. Role-only changes reuse the existing wrapper and install time.
func (s *storeState) planRoles(entries []inspectedHook, desired map[string]desiredHook, binary string) (hookPlan, []Status, error) {
	plan := hookPlan{
		records: make(map[string]Record),
		updates: make(map[string]Record),
	}
	now := time.Now().UTC()
	statuses := make([]Status, 0, len(entries))
	for _, entry := range entries {
		current := entry.status
		want := desired[current.Name]
		if !want.present {
			if current.State == "absent" {
				if want.required {
					return hookPlan{}, nil, fmt.Errorf("hook %q is absent", current.Name)
				}
				continue
			}
			if current.State != "owned" {
				return hookPlan{}, nil, fmt.Errorf("hook %q is %s", current.Name, current.State)
			}
			plan.removes = append(plan.removes, hookChange{name: current.Name, file: entry.file})
			statuses = append(statuses, Status{Name: current.Name, State: "absent"})
			continue
		}
		created := false
		if binary == "" && current.State != "owned" {
			return hookPlan{}, nil, fmt.Errorf("hook %q is %s", current.Name, current.State)
		}
		if binary != "" {
			wrapper := wrapperScript(binary, current.Name)
			switch current.State {
			case "absent":
				plan.creates = append(plan.creates, hookChange{name: current.Name, file: fileSnapshot{data: wrapper}})
				plan.records[current.Name] = Record{
					SHA256:      sha256Bytes(wrapper),
					InstalledAt: now,
					HooksPath:   s.hooks,
					Configured:  want.configured,
					Internal:    want.internal,
				}
				created = true
			case "owned":
				if !bytes.Equal(entry.file.data, wrapper) {
					return hookPlan{}, nil, fmt.Errorf("hook %q uses a different executable; uninstall it first", current.Name)
				}
			default:
				return hookPlan{}, nil, fmt.Errorf("hook %q is %s", current.Name, current.State)
			}
		}
		if !created && (want.configured != current.Configured || want.internal != current.Internal) {
			// Inspection reports owned only for a recorded hook, so the lookup
			// always finds the record that just changed roles.
			record := s.registry.Hooks[current.Name]
			record.Configured = want.configured
			record.Internal = want.internal
			plan.updates[current.Name] = record
		}
		statuses = append(statuses, Status{
			Name:       current.Name,
			State:      "owned",
			Owned:      true,
			Configured: want.configured,
			Internal:   want.internal,
		})
	}
	slices.SortFunc(statuses, func(a, b Status) int { return strings.Compare(a.Name, b.Name) })
	return plan, statuses, nil
}

type hookPlan struct {
	creates []hookChange
	removes []hookChange
	records map[string]Record
	updates map[string]Record
}

func (p hookPlan) empty() bool {
	return len(p.creates) == 0 && len(p.removes) == 0 && len(p.updates) == 0
}

type hookChange struct {
	name string
	file fileSnapshot
}

// applyPlan publishes creates, removes files by identity, and rewrites the
// registry once. Any failure rolls the complete batch back.
func (s *storeState) applyPlan(plan hookPlan, commit func() error) (err error) {
	if plan.empty() {
		return nil
	}
	previous := maps.Clone(s.registry.Hooks)
	var created, removed []hookChange
	defer func() {
		if err == nil {
			return
		}
		for _, change := range created {
			err = errors.Join(err, removeMatching(s.hooks, change))
		}
		for _, change := range removed {
			if _, restoreErr := publish(s.hooks, change.name, change.file.data, change.file.info.Mode().Perm()); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore hook %q: %w", change.name, restoreErr))
			}
		}
		s.registry.Hooks = previous
	}()
	if err := os.MkdirAll(s.hooks, 0o755); err != nil {
		return err
	}
	for _, change := range plan.creates {
		info, publishErr := publish(s.hooks, change.name, change.file.data, 0o755)
		if info != nil {
			change.file.info = info
			created = append(created, change)
		}
		if publishErr != nil {
			return fmt.Errorf("publish hook %q: %w", change.name, publishErr)
		}
		s.registry.Hooks[change.name] = plan.records[change.name]
	}
	for _, change := range plan.removes {
		if removeErr := removeMatching(s.hooks, change); removeErr != nil {
			return removeErr
		}
		removed = append(removed, change)
		delete(s.registry.Hooks, change.name)
	}
	for name, record := range plan.updates {
		s.registry.Hooks[name] = record
	}
	if commit == nil {
		commit = s.writeRegistry
	}
	return commit()
}

// install and uninstall remain the narrow batch primitives used by the
// rollback tests; the lifecycle methods above build richer plans.
func (s *storeState) install(pending []hookChange, internal bool) error {
	records := make(map[string]Record, len(pending))
	now := time.Now().UTC()
	for _, change := range pending {
		records[change.name] = Record{
			SHA256:      sha256Bytes(change.file.data),
			InstalledAt: now,
			HooksPath:   s.hooks,
			Configured:  !internal,
			Internal:    internal,
		}
	}
	return s.applyPlan(hookPlan{creates: pending, records: records}, s.writeRegistry)
}

func (s *storeState) uninstall(pending []hookChange) error {
	return s.applyPlan(hookPlan{removes: pending}, s.writeRegistry)
}

func (s *storeState) publishHooks(pending []hookChange, internal bool, commit func() error) error {
	records := make(map[string]Record, len(pending))
	now := time.Now().UTC()
	for _, change := range pending {
		records[change.name] = Record{
			SHA256:      sha256Bytes(change.file.data),
			InstalledAt: now,
			HooksPath:   s.hooks,
			Configured:  !internal,
			Internal:    internal,
		}
	}
	return s.applyPlan(hookPlan{creates: pending, records: records}, commit)
}

func (s *storeState) removeHooks(pending []hookChange, commit func() error) error {
	return s.applyPlan(hookPlan{removes: pending}, commit)
}

func removeMatching(dir string, change hookChange) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open hooks directory before removal: %w", err)
	}
	defer func() { _ = root.Close() }()
	current, err := snapshotRoot(root, change.name, true)
	if err != nil {
		return fmt.Errorf("recheck hook %q: %w", change.name, err)
	}
	if !os.SameFile(change.file.info, current.info) || !bytes.Equal(change.file.data, current.data) {
		return fmt.Errorf("refuse to remove changed or replaced hook %q", change.name)
	}
	// The lease serializes Outgit writers, not unrelated changes between check and unlink.
	return root.Remove(change.name)
}

func publish(dir, name string, data []byte, mode os.FileMode) (info os.FileInfo, err error) {
	file, err := stageFile(dir, data, mode)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.Remove(file.path)) }()
	// A hard link publishes the complete file and cannot replace an existing entry.
	if err := os.Link(file.path, filepath.Join(dir, name)); err != nil {
		return nil, err
	}
	return file.info, nil
}

func (s *storeState) writeRegistry() error {
	data, err := json.Marshal(s.registry)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.registryPath)
	file, err := stageFile(dir, append(data, '\n'), 0o600)
	if err != nil {
		return err
	}
	// Sync the file before replacing it under the lease. This does not sync the
	// directory or make the wrappers and registry one crash-atomic transaction.
	if err := os.Rename(file.path, s.registryPath); err != nil {
		return errors.Join(fmt.Errorf("replace hook registry: %w", err), os.Remove(file.path))
	}
	return nil
}

type stagedFile struct {
	path string
	info os.FileInfo
}

func stageFile(dir string, data []byte, mode os.FileMode) (stagedFile, error) {
	file, err := os.CreateTemp(dir, ".outgit-hook-*")
	if err != nil {
		return stagedFile{}, err
	}
	return finishStaging(file, data, mode)
}

func finishStaging(file *os.File, data []byte, mode os.FileMode) (stagedFile, error) {
	writeErr := fillFile(file, data, mode)
	info, statErr := file.Stat()
	result := stagedFile{path: file.Name(), info: info}
	if err := errors.Join(writeErr, statErr, file.Close()); err != nil {
		return stagedFile{}, errors.Join(err, os.Remove(result.path))
	}
	return result, nil
}

func fillFile(file *os.File, data []byte, mode os.FileMode) error {
	_, err := file.Write(data)
	return errors.Join(err, file.Chmod(mode), file.Sync())
}

// wrapperScript is deliberately role-independent and exports no cleanup or
// context marker. The post-commit wrapper runs the ordinary entry point;
// ownership and roles are checked at native dispatch, and the pre-commit
// transaction marker is injected only into the direct Run on Staged child.
func wrapperScript(binary, name string) []byte {
	return []byte("#!/bin/sh\n# managed by outgit; do not edit\nif [ \"${OUTGIT_SKIP_HOOKS:-}\" = \"1\" ]; then\n  exit 0\nfi\nexec " + shellQuote(filepath.ToSlash(binary)) + " -- hooks run " + name + " \"$@\"\n")
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func sortedNames(names []string) []string {
	result := slices.Clone(names)
	slices.Sort(result)
	return slices.Compact(result)
}
