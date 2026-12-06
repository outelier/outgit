package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	json "encoding/json/v2"
)

func (s Store) install(ctx context.Context, names []string, binary string, internal bool) ([]Status, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if !filepath.IsAbs(binary) {
		return nil, errors.New("hook binary path must be absolute")
	}
	state, entries, err := s.openHooks(ctx, sortedNames(names), internal)
	if err != nil {
		return nil, err
	}
	defer state.close()

	var statuses []Status
	var pending []hookChange
	for _, entry := range entries {
		status, previous := entry.status, entry.file
		name := status.Name
		wrapper := wrapperScript(binary, name, internal)
		switch status.State {
		case "absent":
			pending = append(pending, hookChange{name: name, file: fileSnapshot{data: wrapper}})
		case "owned":
			if !bytes.Equal(previous.data, wrapper) {
				return nil, fmt.Errorf("hook %q uses a different executable; uninstall it first", name)
			}
		default:
			return nil, fmt.Errorf("hook %q is %s", name, status.State)
		}
		statuses = append(statuses, Status{Name: name, State: "owned", Owned: true, Internal: internal})
	}
	if len(pending) == 0 {
		return statuses, nil
	}
	return statuses, state.install(pending, internal)
}

type hookChange struct {
	name string
	file fileSnapshot
}

func (s *storeState) install(pending []hookChange, internal bool) error {
	return s.publishHooks(pending, internal, s.writeRegistry)
}

func (s *storeState) publishHooks(pending []hookChange, internal bool, commit func() error) (err error) {
	if err := os.MkdirAll(s.hooks, 0o755); err != nil {
		return err
	}
	var created []hookChange
	defer func() {
		if err != nil {
			for _, change := range created {
				err = errors.Join(err, removeMatching(s.hooks, change))
			}
		}
	}()
	now := time.Now().UTC()
	for _, change := range pending {
		info, err := publish(s.hooks, change.name, change.file.data, 0o755)
		if info != nil {
			change.file.info = info
			created = append(created, change)
		}
		if err != nil {
			return fmt.Errorf("publish hook %q: %w", change.name, err)
		}
		s.registry.Hooks[change.name] = Record{SHA256: sha256Bytes(change.file.data), InstalledAt: now, HooksPath: s.hooks, Internal: internal}
	}
	return commit()
}

func (s Store) uninstall(ctx context.Context, names []string, internal bool) ([]Status, error) {
	if len(names) == 0 {
		return nil, nil
	}
	state, entries, err := s.openHooks(ctx, sortedNames(names), internal)
	if err != nil {
		return nil, err
	}
	defer state.close()

	var statuses []Status
	var pending []hookChange
	for _, entry := range entries {
		status, file := entry.status, entry.file
		name := status.Name
		if !status.Owned {
			return nil, fmt.Errorf("hook %q is %s", name, status.State)
		}
		pending = append(pending, hookChange{name: name, file: file})
		statuses = append(statuses, Status{Name: name, State: "absent", Internal: internal})
	}
	return statuses, state.uninstall(pending)
}

func (s *storeState) uninstall(pending []hookChange) error {
	return s.removeHooks(pending, s.writeRegistry)
}

func (s *storeState) removeHooks(pending []hookChange, commit func() error) (err error) {
	var removed []hookChange
	defer func() {
		if err != nil {
			for _, change := range removed {
				if _, restoreErr := publish(s.hooks, change.name, change.file.data, change.file.info.Mode().Perm()); restoreErr != nil {
					err = errors.Join(err, fmt.Errorf("restore hook %q: %w", change.name, restoreErr))
				}
			}
		}
	}()
	for _, change := range pending {
		if err := removeMatching(s.hooks, change); err != nil {
			return err
		}
		removed = append(removed, change)
		delete(s.registry.Hooks, change.name)
	}
	return commit()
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

func wrapperScript(binary, name string, internal bool) []byte {
	command := "hooks run " + name
	marker := ""
	if internal {
		command = "hooks run --internal " + name
		marker = "export OUTGIT_INTERNAL_POST_COMMIT=1\n"
	} else if name == "pre-commit" {
		marker = "export OUTGIT_INTERNAL_PRE_COMMIT=1\n"
	}
	return []byte("#!/bin/sh\n# managed by outgit; do not edit\nif [ \"${OUTGIT_SKIP_HOOKS:-}\" = \"1\" ]; then\n  exit 0\nfi\n" + marker + "exec " + shellQuote(filepath.ToSlash(binary)) + " -- " + command + " \"$@\"\n")
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func sortedNames(names []string) []string {
	result := slices.Clone(names)
	slices.Sort(result)
	return slices.Compact(result)
}
