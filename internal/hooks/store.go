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

type Record struct {
	SHA256      string    `json:"sha256"`
	InstalledAt time.Time `json:"installed_at"`
	HooksPath   string    `json:"hooks_path"`
	Internal    bool      `json:"internal"`
}

type Registry struct {
	SchemaVersion int               `json:"schema_version"`
	Hooks         map[string]Record `json:"hooks"`
}

type Status struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Owned    bool   `json:"owned"`
	Drifted  bool   `json:"drifted"`
	Internal bool   `json:"internal"`
}

func (s Store) Install(ctx context.Context, names []string, binary string) ([]Status, error) {
	if err := validateNames(names); err != nil {
		return nil, err
	}
	return s.install(ctx, names, binary, false)
}

func (s Store) Uninstall(ctx context.Context, names []string) ([]Status, error) {
	if err := validateNames(names); err != nil {
		return nil, err
	}
	return s.uninstall(ctx, names, false)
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
	entries, err := state.inspectAll(config.SupportedHookNames(), false)
	if err != nil {
		return nil, err
	}
	companion := string(CompanionPostCommit)
	if _, registered := state.registry.Hooks[companion]; registered {
		internal, err := state.inspectAll([]string{companion}, true)
		if err != nil {
			return nil, err
		}
		entries = append(entries, internal...)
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

func (s Store) openHooks(ctx context.Context, names []string, internal bool) (*storeState, []inspectedHook, error) {
	state, err := s.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	return state.loadHooks(names, internal)
}

func (s *storeState) loadHooks(names []string, internal bool) (*storeState, []inspectedHook, error) {
	entries, err := s.inspectAll(names, internal)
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
	value, err := repo.Run(ctx, "config", "--null", "--path", "--get", "core.hooksPath")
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
			Internal *bool `json:"internal"`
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
		internal := name == string(CompanionPostCommit)
		if !internal && !config.IsHookName(name) {
			return Registry{}, fmt.Errorf("invalid hook registry key %q", name)
		}
		if entry.Internal == nil {
			return Registry{}, fmt.Errorf("missing internal flag for hook %q", name)
		}
		entry.Record.Internal = *entry.Internal
		if err := validateRecord(entry.Record, internal); err != nil {
			return Registry{}, fmt.Errorf("invalid hook registry record %q: %w", name, err)
		}
		registry.Hooks[name] = entry.Record
	}
	return registry, nil
}

func validateRecord(record Record, internal bool) error {
	if record.Internal != internal {
		return errors.New("invalid internal flag")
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

func (s *storeState) inspectAll(names []string, internal bool) ([]inspectedHook, error) {
	result := make([]inspectedHook, 0, len(names))
	for _, name := range names {
		status, file, err := s.inspect(name, internal)
		if err != nil {
			return nil, err
		}
		result = append(result, inspectedHook{status: status, file: file})
	}
	return result, nil
}

func (s *storeState) inspect(name string, internal bool) (Status, fileSnapshot, error) {
	status := Status{Name: name, Internal: internal}
	record, recorded := s.registry.Hooks[name]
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
