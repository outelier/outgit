package hooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	json "encoding/json/v2"

	"github.com/outelier/core/execx"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/config"
)

type Store struct{ Repo *gitx.Repository }

// PostCommitHook is the single wrapper that can carry either the configured
// commands reason or the automatic path-limited cleanup reason.
const PostCommitHook = "post-commit"

type Record struct {
	SHA256      string    `json:"sha256"`
	InstalledAt time.Time `json:"installed_at"`
	HooksPath   string    `json:"hooks_path"`
	Configured  bool      `json:"configured"`
	Internal    bool      `json:"internal"`
}

type Registry struct {
	SchemaVersion int               `json:"schema_version"`
	Hooks         map[string]Record `json:"hooks"`
}

// Status reports one hook. Configured means the user installed that hook's
// commands; Internal means automatic path-limited cleanup is enabled.
type Status struct {
	Name       string `json:"name"`
	State      string `json:"state"`
	Owned      bool   `json:"owned"`
	Drifted    bool   `json:"drifted"`
	Configured bool   `json:"configured"`
	Internal   bool   `json:"internal"`
}

func validateNames(names []string) error {
	for _, name := range names {
		if !config.IsHookName(name) {
			return fmt.Errorf("invalid hook name %q", name)
		}
	}
	return nil
}

func (s Store) Status(ctx context.Context) ([]Status, error) {
	state, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	defer state.close()
	entries, err := state.inspectAll(config.SupportedHookNames())
	if err != nil {
		return nil, err
	}
	var result []Status
	for _, entry := range entries {
		if entry.status.State != "absent" {
			result = append(result, entry.status)
		}
	}
	slices.SortFunc(result, func(a, b Status) int { return strings.Compare(a.Name, b.Name) })
	return result, nil
}

// Inspect reports one hook without inspecting the rest of the supported set.
func (s Store) Inspect(ctx context.Context, name string) (Status, error) {
	if !config.IsHookName(name) {
		return Status{}, fmt.Errorf("invalid hook name %q", name)
	}
	state, err := s.open(ctx)
	if err != nil {
		return Status{}, err
	}
	defer state.close()
	status, _, err := state.inspect(name)
	return status, err
}

// InspectMany inspects the named hooks under one registry lease and reports
// their statuses in the supplied order. The first inspection failure is
// returned once, without retrying or splitting the lease.
func (s Store) InspectMany(ctx context.Context, names ...string) ([]Status, error) {
	state, entries, err := s.openHooks(ctx, names)
	if err != nil {
		return nil, err
	}
	defer state.close()
	statuses := make([]Status, 0, len(entries))
	for _, entry := range entries {
		statuses = append(statuses, entry.status)
	}
	return statuses, nil
}

// PreviewRegistered lists recorded hooks from the atomically published registry
// without acquiring the lease or creating registry metadata. It is a preview:
// it reports records, not live file ownership or actual removals.
func (s Store) PreviewRegistered(ctx context.Context) ([]string, error) {
	if s.Repo == nil {
		return nil, errors.New("repository is nil")
	}
	commonOutput, err := s.gitPath(ctx, "--git-common-dir")
	if err != nil {
		return nil, err
	}
	registryPath, err := registryPathInCommon(commonOutput)
	if err != nil {
		return nil, err
	}
	registry, err := readRegistry(registryPath)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(registry.Hooks))
	for name := range registry.Hooks {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

// registryPathInCommon validates the physical Git common directory and returns
// its registry path without acquiring the lease or creating registry metadata.
func registryPathInCommon(commonOutput string) (string, error) {
	common, err := filepath.EvalSymlinks(commonOutput)
	if err != nil {
		return "", fmt.Errorf("resolve physical Git common directory: %w", err)
	}
	if err := validateDirectories(common, "outgit"); err != nil {
		return "", fmt.Errorf("unsafe hook registry directory: %w", err)
	}
	return filepath.Join(common, "outgit", "hooks.json"), nil
}

func (s Store) openHooks(ctx context.Context, names []string) (*storeState, []inspectedHook, error) {
	state, err := s.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	return state.loadHooks(names)
}

func (s *storeState) loadHooks(names []string) (*storeState, []inspectedHook, error) {
	entries, err := s.inspectAll(names)
	if err != nil {
		s.close()
		return nil, nil, err
	}
	return s, entries, nil
}

type storeState struct {
	hooks, registryPath string
	registry            Registry
	lease               io.Closer
}

func (s *storeState) close() { _ = s.lease.Close() }

func (s Store) open(ctx context.Context) (*storeState, error) {
	if s.Repo == nil {
		return nil, errors.New("repository is nil")
	}
	commonOutput, err := s.gitPath(ctx, "--git-common-dir")
	if err != nil {
		return nil, err
	}
	return s.openAtCommonDir(ctx, commonOutput)
}

func (s Store) openAtCommonDir(ctx context.Context, path string) (*storeState, error) {
	common, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve physical Git common directory: %w", err)
	}
	hooks, err := s.hooksPath(ctx, common)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(common, "outgit")
	if err := validateDirectories(common, "outgit"); err != nil {
		return nil, fmt.Errorf("unsafe hook registry directory: %w", err)
	}
	lease, err := acquireRegistryLease(dir)
	if err != nil {
		return nil, err
	}
	state := &storeState{hooks: hooks, registryPath: filepath.Join(dir, "hooks.json"), lease: lease}
	state.registry, err = readRegistry(state.registryPath)
	if err != nil {
		state.close()
		return nil, err
	}
	return state, nil
}

func acquireRegistryLease(dir string) (io.Closer, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create registry directory: %w", err)
	}
	// Core refuses final links and non-regular files. Its lease assumes a stable parent.
	return lockx.Acquire(filepath.Join(dir, "hooks.lock"))
}

func (s Store) gitPath(ctx context.Context, args ...string) (string, error) {
	output, err := s.Repo.Run(ctx, append([]string{"rev-parse", "--path-format=absolute"}, args...)...)
	if err != nil {
		return "", fmt.Errorf("resolve Git path %v: %w", args, err)
	}
	return filepath.FromSlash(TrimGitLine(string(output), runtime.GOOS == "windows")), nil
}

func (s Store) hooksPath(ctx context.Context, common string) (string, error) {
	// rev-parse can resolve symlinks, so also inspect the configured spelling.
	value, configErr := configuredHooksPath(ctx, s.Repo)
	effective, pathErr := s.gitPath(ctx, "--git-path", "hooks")
	if err := errors.Join(configErr, pathErr); err != nil {
		return "", err
	}
	return resolveHooksPath(s.Repo.Root, s.Repo.GitDir, common, value, effective)
}

func configuredHooksPath(ctx context.Context, repo *gitx.Repository) (string, error) {
	value, err := repo.Run(ctx, "config", "get", "--null", "--type=path", "core.hooksPath")
	var exit *execx.ExitError
	if errors.As(err, &exit) && exit.Code == 1 {
		return "", nil
	}
	return string(value), err
}

func resolveHooksPath(worktree, gitDir, common, value, effective string) (string, error) {
	root, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return "", err
	}
	anchor, relative := common, "hooks"
	if len(value) != 0 {
		configured := filepath.FromSlash(strings.TrimSuffix(value, "\x00"))
		if configured == "" || slices.Contains(strings.Split(filepath.ToSlash(configured), "/"), "..") {
			return "", errors.New("unsafe core.hooksPath")
		}
		if !filepath.IsAbs(configured) {
			configured = filepath.Join(root, configured)
		}
		if !samePath(filepath.Join(common, "hooks"), configured) && relativeToAnchor(common, configured) != "hooks" {
			anchor, relative = root, relativeToAnchor(root, configured)
			if relative == "" || relative == "." {
				return "", errors.New("unsafe hooks directory: expected a worktree descendant")
			}
			for part := range strings.SplitSeq(filepath.ToSlash(relative), "/") {
				if strings.EqualFold(part, ".git") {
					return "", errors.New("unsafe hooks directory: targets Git metadata")
				}
			}
			candidate := filepath.Join(root, relative)
			if relativeToAnchor(common, candidate) != "" || relativeToAnchor(gitDir, candidate) != "" {
				return "", errors.New("unsafe hooks directory: targets Git metadata")
			}
		}
	}
	if err := validateDirectories(anchor, relative); err != nil {
		return "", fmt.Errorf("unsafe Git hooks directory: %w", err)
	}
	hooks := filepath.Join(anchor, relative)
	effective = filepath.FromSlash(effective)
	if !samePath(hooks, effective) && !samePath(hooks, filepath.Join(anchor, relativeToAnchor(anchor, effective))) {
		return "", errors.New("unsafe hooks directory: resolved path differs from the validated path")
	}
	return hooks, nil
}

// TrimGitLine removes one Git record terminator without changing valid path bytes.
func TrimGitLine(value string, windows bool) string {
	if windows && strings.HasSuffix(value, "\r\n") {
		return strings.TrimSuffix(value, "\r\n")
	}
	return strings.TrimSuffix(value, "\n")
}

func samePath(a, b string) bool {
	rel, _ := filepath.Rel(a, b)
	return rel == "."
}

// Resolve aliases only up to the anchor, never in the remaining descendants.
func relativeToAnchor(anchor, path string) string {
	if rel, _ := filepath.Rel(anchor, path); filepath.IsLocal(rel) {
		return rel
	}
	parent := filepath.Dir(path)
	if parent != path {
		if rel := relativeToAnchor(anchor, parent); rel != "" {
			return filepath.Join(rel, filepath.Base(path))
		}
	}
	physical, err := filepath.EvalSymlinks(path)
	if err == nil && samePath(anchor, physical) {
		return "."
	}
	return ""
}

func validateDirectories(anchor, relative string) error {
	for part := range strings.SplitSeq(filepath.ToSlash(relative), "/") {
		anchor = filepath.Join(anchor, part)
		info, err := os.Lstat(anchor)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%q is not a physical directory", anchor)
		}
	}
	return nil
}

func readRegistry(path string) (Registry, error) {
	file, err := snapshot(filepath.Dir(path), filepath.Base(path), true)
	if err != nil {
		return Registry{}, fmt.Errorf("read hook registry: %w", err)
	}
	if file.info == nil {
		return Registry{SchemaVersion: 1, Hooks: map[string]Record{}}, nil
	}
	var wire struct {
		SchemaVersion int `json:"schema_version"`
		Hooks         map[string]struct {
			Record
			Configured *bool `json:"configured"`
			Internal   *bool `json:"internal"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(file.data, &wire, json.RejectUnknownMembers(true)); err != nil {
		return Registry{}, fmt.Errorf("decode hook registry: %w", err)
	}
	if wire.SchemaVersion != 1 || wire.Hooks == nil {
		return Registry{}, errors.New("invalid hook registry")
	}
	registry := Registry{SchemaVersion: 1, Hooks: make(map[string]Record, len(wire.Hooks))}
	for name, entry := range wire.Hooks {
		if !config.IsHookName(name) {
			return Registry{}, fmt.Errorf("invalid hook registry key %q", name)
		}
		if entry.Internal == nil {
			return Registry{}, fmt.Errorf("missing internal flag for hook %q", name)
		}
		if entry.Configured == nil {
			return Registry{}, fmt.Errorf("missing configured flag for hook %q", name)
		}
		entry.Record.Internal = *entry.Internal
		entry.Record.Configured = *entry.Configured
		if err := validateRecord(name, entry.Record); err != nil {
			return Registry{}, fmt.Errorf("invalid hook registry record %q: %w", name, err)
		}
		registry.Hooks[name] = entry.Record
	}
	return registry, nil
}

func validateRecord(name string, record Record) error {
	if record.Internal && name != PostCommitHook {
		return errors.New("invalid internal flag")
	}
	if !record.Configured && !record.Internal {
		return errors.New("missing hook role")
	}
	digest, err := hex.DecodeString(record.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("invalid SHA-256")
	}
	if record.InstalledAt.IsZero() {
		return errors.New("missing installed_at")
	}
	if !filepath.IsAbs(record.HooksPath) || filepath.Clean(record.HooksPath) != record.HooksPath {
		return errors.New("invalid hooks_path")
	}
	return nil
}

type fileSnapshot struct {
	info os.FileInfo
	data []byte
}

// snapshotHookFile is the inspection snapshot. Tests replace it to exercise
// read failures on platforms where file permissions do not deny reads.
var snapshotHookFile = snapshot

func snapshot(dir, name string, read bool) (fileSnapshot, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return missingOrError(err)
	}
	defer func() { _ = root.Close() }()
	return snapshotRoot(root, name, read)
}

func snapshotRoot(root *os.Root, name string, read bool) (fileSnapshot, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return missingOrError(err)
	}
	state := fileSnapshot{info: info}
	if !read || !info.Mode().IsRegular() {
		return state, nil
	}
	state.data, err = readMatching(root, name, info)
	return state, err
}

func readMatching(root *os.Root, name string, before os.FileInfo) ([]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return readVerified(file, name, before)
}

func readVerified(file *os.File, name string, before os.FileInfo) ([]byte, error) {
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, opened) {
		return nil, fmt.Errorf("%q was replaced while opening", name)
	}
	return io.ReadAll(file)
}

func missingOrError(err error) (fileSnapshot, error) {
	if errors.Is(err, os.ErrNotExist) {
		return fileSnapshot{}, nil
	}
	return fileSnapshot{}, err
}

type inspectedHook struct {
	status Status
	file   fileSnapshot
}

func (s *storeState) inspectAll(names []string) ([]inspectedHook, error) {
	result := make([]inspectedHook, 0, len(names))
	for _, name := range names {
		status, file, err := s.inspect(name)
		if err != nil {
			return nil, err
		}
		result = append(result, inspectedHook{status: status, file: file})
	}
	return result, nil
}

func (s *storeState) inspect(name string) (Status, fileSnapshot, error) {
	status := Status{Name: name}
	record, recorded := s.registry.Hooks[name]
	if recorded {
		status.Configured = record.Configured
		status.Internal = record.Internal
	}
	matchingPath := recorded && samePath(record.HooksPath, s.hooks)
	entry, err := snapshotHookFile(s.hooks, name, matchingPath)
	if err != nil {
		return status, entry, fmt.Errorf("inspect hook %q: %w", name, err)
	}
	switch {
	case matchingPath:
		if entry.data != nil && sha256Bytes(entry.data) == record.SHA256 {
			status.State, status.Owned = "owned", true
		} else {
			status.State, status.Drifted = "drifted", true
		}
	case recorded || entry.info != nil:
		status.State = "foreign"
	default:
		status.State = "absent"
	}
	return status, entry, nil
}

func sha256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
