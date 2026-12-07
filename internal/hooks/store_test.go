package hooks

import (
	"context"
	"encoding/json"
	"errors"

	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

func TestStatusReportsForeignNonRegularAndOmitsAbsentUnrelated(t *testing.T) {
	repo, _ := testRepository(t)
	hooksPath := filepath.Join(repo.GitDir, "hooks")
	if err := os.Mkdir(filepath.Join(hooksPath, "pre-commit-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(hooksPath, "commit-msg"), 0o755); err != nil {
		t.Fatal(err)
	}
	statuses, err := (Store{Repo: &repo}).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Name != "commit-msg" || statuses[0].State != "foreign" {
		t.Fatalf("statuses = %#v, want only foreign commit-msg", statuses)
	}
}

func TestInspectReportsForeignHookWithoutRecord(t *testing.T) {
	repo, _ := testRepository(t)
	hook := filepath.Join(repo.GitDir, "hooks", PostCommitHook)
	if err := os.WriteFile(hook, []byte("foreign\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	status, err := (Store{Repo: &repo}).Inspect(context.Background(), PostCommitHook)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != "foreign" || status.Owned || status.Configured || status.Internal {
		t.Fatalf("status = %#v, want foreign hook without roles", status)
	}
}

func TestWrapperScriptEscapesSingleQuotes(t *testing.T) {
	if got := shellQuote("''a'b'"); got != "''\\'''\\''a'\\''b'\\'''" {
		t.Fatalf("invalid POSIX quoting: %q", got)
	}
}

func TestRejectsRedirectInsideWorktree(t *testing.T) {
	repo, root := testRepository(t)
	target := filepath.Join(root, "kept")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "redirect")); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	if err := runGit(root, "config", "core.hooksPath", "redirect"); err != nil {
		t.Fatal(err)
	}
	if _, err := (Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("install through redirected hooks path: %v", err)
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 0 {
		t.Fatalf("redirect target was modified: %v, %v", entries, err)
	}
}

func TestRejectsGitMetadataAsHooksDirectory(t *testing.T) {
	repo, root := testRepository(t)
	if err := runGit(root, "config", "core.hooksPath", ".git/objects"); err != nil {
		t.Fatal(err)
	}
	if _, err := (Store{Repo: &repo}).Status(t.Context()); err == nil {
		t.Fatal("accepted Git objects directory as a hooks directory")
	}
}

func TestInstallCreatesNestedCustomHooksDirectory(t *testing.T) {
	repo, root := testRepository(t)
	if err := runGit(root, "config", "core.hooksPath", "custom/hook dir"); err != nil {
		t.Fatal(err)
	}
	if _, err := (Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "custom", "hook dir", "pre-commit")); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultHooksAreCommonAcrossLinkedWorktrees(t *testing.T) {
	repo, root := testRepository(t)
	if err := runGit(root, "config", "user.email", "test@example.invalid"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "config", "user.name", "Test User"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked"), []byte("tracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "add", "tracked"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "commit", "--quiet", "-m", "fixture"); err != nil {
		t.Fatal(err)
	}
	linkedRoot := filepath.Join(t.TempDir(), "linked")
	if err := runGit(root, "worktree", "add", "--detach", linkedRoot, "HEAD"); err != nil {
		t.Fatal(err)
	}
	linked, err := gitx.Discover(t.Context(), linkedRoot)
	if err != nil {
		t.Fatal(err)
	}
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	statuses, err := (Store{Repo: &linked}).Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != "owned" || !statuses[0].Owned {
		t.Fatalf("linked default status = %#v, want owned", statuses)
	}
	if err := runGit(root, "config", "extensions.worktreeConfig", "true"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(linkedRoot, "config", "--worktree", "core.hooksPath", "linked-hooks"); err != nil {
		t.Fatal(err)
	}
	statuses, err = (Store{Repo: &linked}).Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != "foreign" || statuses[0].Owned {
		t.Fatalf("linked changed-path status = %#v, want foreign", statuses)
	}
}

func TestHooksPathPreservesDirectoryWhitespaceAndPhysicalAlias(t *testing.T) {
	repo, root := testRepository(t)
	name := " hooks "
	if runtime.GOOS == "windows" {
		name = " hooks"
	}
	configured := filepath.Join(root, name)
	if err := os.Mkdir(configured, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "config", "core.hooksPath", name); err != nil {
		t.Fatal(err)
	}
	if _, err := (Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	registryBytes, err := os.ReadFile(filepath.Join(repo.GitDir, "outgit", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var registry Registry
	if err := json.Unmarshal(registryBytes, &registry); err != nil {
		t.Fatal(err)
	}
	physical := registry.Hooks["pre-commit"].HooksPath
	physicalInfo, err := os.Stat(physical)
	if err != nil {
		t.Fatal(err)
	}
	configuredInfo, err := os.Stat(configured)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(configuredInfo, physicalInfo) {
		t.Fatal("configured and physical hooks directories are not the same fixture")
	}
}

func TestRejectsInvalidRegistryMetadata(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{"schema unsupported", `{"schema_version":2,"hooks":{}}`, "invalid hook registry"},
		{"hooks null", `{"schema_version":1,"hooks":null}`, "invalid hook registry"},
		{"missing internal flag", `{"schema_version":1,"hooks":{"pre-commit":{}}}`, "missing internal flag"},
		{"missing configured flag", `{"schema_version":1,"hooks":{"pre-commit":{"internal":false}}}`, "missing configured flag"},
		{"missing role", `{"schema_version":1,"hooks":{"pre-commit":{"configured":false,"internal":false}}}`, "missing hook role"},
		{"digest wrong length", `{"schema_version":1,"hooks":{"pre-commit":{"sha256":"00","configured":true,"internal":false}}}`, "invalid SHA-256"},
		{"missing time", `{"schema_version":1,"hooks":{"pre-commit":{"sha256":"0000000000000000000000000000000000000000000000000000000000000000","configured":true,"internal":false}}}`, "missing installed_at"},
		{"duplicate schema key", `{"schema_version":1,"schema_version":1,"hooks":{}}`, "decode hook registry"},
		{"unknown top-level key", `{"schema_version":1,"hooks":{},"extra":true}`, "decode hook registry"},
		{"schema type mismatch", `{"schema_version":"1","hooks":{}}`, "decode hook registry"},
		{"unknown hook", `{"schema_version":1,"hooks":{"unknown":{"sha256":"0000000000000000000000000000000000000000000000000000000000000000","installed_at":"2026-01-01T00:00:00Z","hooks_path":"/tmp/hooks","configured":true,"internal":false}}}`, "invalid hook registry key"},
		{"digest", `{"schema_version":1,"hooks":{"pre-commit":{"sha256":"bad","installed_at":"2026-01-01T00:00:00Z","hooks_path":"/tmp/hooks","configured":true,"internal":false}}}`, "invalid SHA-256"},
		{"time", `{"schema_version":1,"hooks":{"pre-commit":{"sha256":"0000000000000000000000000000000000000000000000000000000000000000","installed_at":"not-time","hooks_path":"/tmp/hooks","configured":true,"internal":false}}}`, "decode hook registry"},
		{"path", `{"schema_version":1,"hooks":{"pre-commit":{"sha256":"0000000000000000000000000000000000000000000000000000000000000000","installed_at":"2026-01-01T00:00:00Z","hooks_path":"relative","configured":true,"internal":false}}}`, "invalid hooks_path"},
		{"internal flag", `{"schema_version":1,"hooks":{"pre-commit":{"sha256":"0000000000000000000000000000000000000000000000000000000000000000","installed_at":"2026-01-01T00:00:00Z","hooks_path":"/tmp/hooks","configured":true,"internal":true}}}`, "invalid internal flag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := testRepository(t)
			registryDir := filepath.Join(repo.GitDir, "outgit")
			if err := os.MkdirAll(registryDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(registryDir, "hooks.json"), []byte(tc.json), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := (Store{Repo: &repo}).Status(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Status error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRegistryMetadataCollisionsFailClosed(t *testing.T) {
	cases := []struct {
		name  string
		setup func(string) error
	}{
		{"outgit file", func(path string) error {
			return os.WriteFile(filepath.Join(path, "outgit"), []byte("not a directory"), 0o600)
		}},
		{"hooks registry directory", func(path string) error { return os.MkdirAll(filepath.Join(path, "outgit", "hooks.json"), 0o700) }},
		{"lock directory", func(path string) error {
			if err := os.MkdirAll(filepath.Join(path, "outgit"), 0o700); err != nil {
				return err
			}
			return os.Mkdir(filepath.Join(path, "outgit", "hooks.lock"), 0o700)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := testRepository(t)
			if err := tc.setup(repo.GitDir); err != nil {
				t.Fatal(err)
			}
			if _, err := (Store{Repo: &repo}).Status(t.Context()); err == nil {
				t.Fatal("accepted unsafe registry metadata")
			}
		})
	}
}

func TestTrimGitLinePreservesExactWhitespace(t *testing.T) {
	for _, tc := range []struct {
		value, want string
		windows     bool
	}{
		{" hooks \n", " hooks ", false},
		{" hooks \r\n", " hooks \r", false},
		{" hooks \r\n", " hooks ", true},
		{" hooks \n", " hooks ", true},
		{" hooks ", " hooks ", true},
	} {
		if got := TrimGitLine(tc.value, tc.windows); got != tc.want {
			t.Fatalf("TrimGitLine(%q, %v) = %q, want %q", tc.value, tc.windows, got, tc.want)
		}
	}
}

func TestStatusReportsRegisteredMissingHookAsDrifted(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo.GitDir, "hooks", "pre-commit")); err != nil {
		t.Fatal(err)
	}
	statuses, err := store.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != "drifted" || !statuses[0].Drifted || statuses[0].Owned {
		t.Fatalf("missing registered hook status = %#v, want drifted", statuses)
	}
}

func TestStatusRefusesHeldRegistryLease(t *testing.T) {
	repo, _ := testRepository(t)
	if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(filepath.Join(repo.GitDir, "outgit", "hooks.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	if _, err := (Store{Repo: &repo}).Status(t.Context()); !errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Status error = %v, want lockx.ErrHeld", err)
	}
}

func TestHooksPathRejectsExternalRootAndMetadataDirectories(t *testing.T) {
	cases := []struct {
		name  string
		value func(root string) string
	}{
		{"external", func(root string) string { return filepath.Join(t.TempDir(), "external-hooks") }},
		{"worktree root", func(root string) string { return "." }},
		{"common metadata", func(root string) string { return ".git/objects" }},
		{"worktree metadata", func(root string) string { return ".git/worktrees" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, root := testRepository(t)
			if err := runGit(root, "config", "core.hooksPath", tc.value(root)); err != nil {
				t.Fatal(err)
			}
			if _, err := (Store{Repo: &repo}).Status(t.Context()); err == nil || !strings.Contains(err.Error(), "unsafe") {
				t.Fatalf("hooks path %q accepted: %v", tc.value(root), err)
			}
		})
	}
}

func TestLinkedWorktreeUsesCommonOutgitRegistry(t *testing.T) {
	repo, root := testRepository(t)
	if err := runGit(root, "config", "user.email", "test@example.invalid"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "config", "user.name", "Test User"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked"), []byte("tracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "add", "tracked"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "commit", "--quiet", "-m", "fixture"); err != nil {
		t.Fatal(err)
	}
	linkedRoot := filepath.Join(t.TempDir(), "linked")
	if err := runGit(root, "worktree", "add", "--detach", linkedRoot, "HEAD"); err != nil {
		t.Fatal(err)
	}
	linked, err := gitx.Discover(t.Context(), linkedRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (Store{Repo: &linked}).Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	commonRegistry := filepath.Join(repo.GitDir, "outgit", "hooks.json")
	if _, err := os.Stat(commonRegistry); err != nil {
		t.Fatalf("common registry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(linked.GitDir, "outgit", "hooks.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("linked worktree registry stat = %v, want absent", err)
	}
}

func TestRegistryRejectsStrictMalformedShapes(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{"hooks wrong type", `{"schema_version":1,"hooks":[]}`, "decode hook registry"},
		{"record wrong type", `{"schema_version":1,"hooks":{"pre-commit":"record"}}`, "decode hook registry"},
		{"record field wrong type", `{"schema_version":1,"hooks":{"pre-commit":{"sha256":1,"installed_at":"2026-01-01T00:00:00Z","hooks_path":"/tmp/hooks","configured":true,"internal":false}}}`, "decode hook registry"},
		{"missing record field", `{"schema_version":1,"hooks":{"pre-commit":{"installed_at":"2026-01-01T00:00:00Z","hooks_path":"/tmp/hooks","configured":true,"internal":false}}}`, "invalid SHA-256"},
		{"duplicate record key", `{"schema_version":1,"hooks":{"pre-commit":{},"pre-commit":{}}}`, "decode hook registry"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := testRepository(t)
			registryDir := filepath.Join(repo.GitDir, "outgit")
			if err := os.MkdirAll(registryDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(registryDir, "hooks.json"), []byte(tc.json), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := (Store{Repo: &repo}).Status(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Status error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestStoreRejectsInvalidRepositoryAndPreservesLeaseOnOperationError(t *testing.T) {
	repo, _ := testRepository(t)
	bad := repo
	bad.Root = filepath.Join(t.TempDir(), "missing")
	if _, err := (Store{Repo: &bad}).Status(t.Context()); err == nil {
		t.Fatal("accepted unavailable Git repository")
	}
	store := Store{Repo: &repo}
	if _, err := store.Uninstall(t.Context(), []string{"post-commit"}); err == nil || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("uninstall missing post-commit: %v", err)
	}
	if _, err := store.Uninstall(t.Context(), []string{"pre-commit"}); err == nil || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("uninstall missing hook: %v", err)
	}
	if _, err := store.Status(t.Context()); err != nil {
		t.Fatalf("failed operation did not release lease: %v", err)
	}
}

func TestResolveHooksPathChecksBothGitSpellings(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(root, "git-metadata")
	gitDir := filepath.Join(root, "worktree-metadata")
	for _, dir := range []string{common, gitDir} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ raw, effective, want string }{
		{"\x00", root, "unsafe core.hooksPath"},
		{"safe/../other\x00", filepath.Join(root, "other"), "unsafe core.hooksPath"},
		{"git-metadata/objects\x00", filepath.Join(common, "objects"), "targets Git metadata"},
		{"worktree-metadata/other\x00", filepath.Join(gitDir, "other"), "targets Git metadata"},
		{"safe\x00", filepath.Join(root, "different"), "resolved path differs"},
	} {
		if _, err := resolveHooksPath(root, gitDir, common, tc.raw, tc.effective); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("resolve %q: %v, want %q", tc.raw, err, tc.want)
		}
	}
	defaultHooks := filepath.Join(common, "hooks")
	if got, err := resolveHooksPath(root, gitDir, common, defaultHooks+"\x00", defaultHooks); err != nil || !samePath(got, defaultHooks) {
		t.Fatalf("resolve explicit common hooks: %q, %v", got, err)
	}
	if _, err := resolveHooksPath(filepath.Join(root, "missing"), gitDir, common, "", defaultHooks); err == nil {
		t.Fatal("accepted missing worktree anchor")
	}
}

func TestRegistryRejectsLinkedOutgitDirectory(t *testing.T) {
	repo, _ := testRepository(t)
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(repo.GitDir, "outgit")); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	if _, err := (Store{Repo: &repo}).Status(t.Context()); err == nil || !strings.Contains(err.Error(), "unsafe hook registry directory") {
		t.Fatalf("status through linked registry directory: %v", err)
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 0 {
		t.Fatalf("status modified link target: %v, %v", entries, err)
	}
}

func TestResolveAcceptsAnAliasAbovePhysicalWorktree(t *testing.T) {
	worktree, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "worktree-alias")
	if err := os.Symlink(worktree, alias); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	common := filepath.Join(worktree, ".git")
	aliased := filepath.Join(alias, "hooks")
	got, err := resolveHooksPath(worktree, common, common, aliased+"\x00", aliased)
	if err != nil || !samePath(got, filepath.Join(worktree, "hooks")) {
		t.Fatalf("resolved aliased hooks directory = %q, %v", got, err)
	}
}

func TestReadMatchingRefusesAReplacementBetweenStatAndOpen(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"original", "replacement"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("same bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	before, err := root.Lstat("original")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readMatching(root, "replacement", before); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("readMatching accepted a same-byte replacement: %v", err)
	}
	if _, err := readMatching(root, "missing", before); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readMatching of vanished file: %v", err)
	}
}

func TestStoreReportsFilesystemAndGitMetadataFailures(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := store.openAtCommonDir(t.Context(), missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing common directory: %v", err)
	}
	dir := t.TempDir()
	if err := validateDirectories(dir, "invalid\x00name"); err == nil {
		t.Fatal("accepted invalid directory name")
	}
	if _, err := readRegistry(filepath.Join(dir, "invalid\x00name")); err == nil || !strings.Contains(err.Error(), "read hook registry") {
		t.Fatalf("invalid registry name: %v", err)
	}
	blocked := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("keep intact"), 0o600); err != nil {
		t.Fatal(err)
	}
	if lease, err := acquireRegistryLease(blocked); err == nil {
		_ = lease.Close()
		t.Fatal("registry lease accepted a non-directory parent")
	}
	state, err := store.open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Model the hooks directory becoming unreadable after path validation.
	state.hooks = blocked
	if state, _, err := state.loadHooks([]string{"pre-commit"}); err == nil {
		state.close()
		t.Fatal("read hook metadata through a non-directory")
	}
	if _, err := store.Status(t.Context()); err != nil {
		t.Fatalf("cannot reacquire lease after inspection failed: %v", err)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.hooksPath(cancelled, repo.GitDir); err == nil {
		t.Fatal("accepted cancelled Git queries")
	}

	configPath := filepath.Join(repo.GitDir, "config")
	file, err := os.OpenFile(configPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString("\n[broken\n")
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := configuredHooksPath(t.Context(), &repo); err == nil {
		t.Fatal("ignored invalid Git config")
	}
}

func TestReadVerifiedReportsInvalidDescriptor(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "closed-*")
	if err != nil {
		t.Fatal(err)
	}
	before, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readVerified(file, filepath.Base(file.Name()), before); err == nil {
		t.Fatal("read from closed descriptor")
	}
}

func TestStoreRejectsNilRepoAndRelativeBinary(t *testing.T) {
	if _, err := (Store{}).Status(t.Context()); err == nil || !strings.Contains(err.Error(), "repository is nil") {
		t.Fatalf("nil repository error = %v", err)
	}
	repo, _ := testRepository(t)
	if _, err := (Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, "relative", false); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative binary error = %v", err)
	}
	if _, err := (Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit", "pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewRegisteredListsRecordsAndReportsFailures(t *testing.T) {
	t.Run("records", func(t *testing.T) {
		repo, _ := testRepository(t)
		store := Store{Repo: &repo}
		if _, err := store.Install(t.Context(), []string{"pre-push", "pre-commit"}, testBinary(t), false); err != nil {
			t.Fatal(err)
		}
		names, err := store.PreviewRegistered(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(names, []string{"pre-commit", "pre-push"}) {
			t.Fatalf("PreviewRegistered() = %v, want sorted recorded hooks", names)
		}
	})

	t.Run("nil repository", func(t *testing.T) {
		if _, err := (Store{}).PreviewRegistered(t.Context()); err == nil || !strings.Contains(err.Error(), "repository is nil") {
			t.Fatalf("PreviewRegistered() error = %v, want nil repository", err)
		}
	})

	t.Run("git failure", func(t *testing.T) {
		repo, _ := testRepository(t)
		bad := repo
		bad.Root = filepath.Join(t.TempDir(), "missing")
		if _, err := (Store{Repo: &bad}).PreviewRegistered(t.Context()); err == nil {
			t.Fatal("PreviewRegistered() accepted an unavailable repository")
		}
	})

	t.Run("unsafe registry directory", func(t *testing.T) {
		repo, _ := testRepository(t)
		if err := os.WriteFile(filepath.Join(repo.GitDir, "outgit"), []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (Store{Repo: &repo}).PreviewRegistered(t.Context()); err == nil || !strings.Contains(err.Error(), "unsafe hook registry directory") {
			t.Fatalf("PreviewRegistered() error = %v, want unsafe registry directory", err)
		}
	})

	t.Run("invalid registry", func(t *testing.T) {
		repo, _ := testRepository(t)
		registryDir := filepath.Join(repo.GitDir, "outgit")
		if err := os.MkdirAll(registryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(registryDir, "hooks.json"), []byte(`{"schema_version":2,"hooks":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (Store{Repo: &repo}).PreviewRegistered(t.Context()); err == nil || !strings.Contains(err.Error(), "invalid hook registry") {
			t.Fatalf("PreviewRegistered() error = %v, want invalid registry", err)
		}
	})
}

func TestRegistryPathInCommonValidatesPhysicalDirectory(t *testing.T) {
	if _, err := registryPathInCommon(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing common directory: %v", err)
	}
	common := t.TempDir()
	if err := os.WriteFile(filepath.Join(common, "outgit"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := registryPathInCommon(common); err == nil || !strings.Contains(err.Error(), "unsafe hook registry directory") {
		t.Fatalf("non-directory registry: %v", err)
	}
	valid := t.TempDir()
	physical, err := filepath.EvalSymlinks(valid)
	if err != nil {
		t.Fatal(err)
	}
	got, err := registryPathInCommon(valid)
	if err != nil || !samePath(got, filepath.Join(physical, "outgit", "hooks.json")) {
		t.Fatalf("registry path = %q, %v", got, err)
	}
}

func TestInspectManyReportsHooksInOrderUnderOneLease(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), true); err != nil {
		t.Fatal(err)
	}
	statuses, err := store.InspectMany(t.Context(), "pre-commit", "post-commit")
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses = %#v, want two rows", statuses)
	}
	if pre := statuses[0]; pre.Name != "pre-commit" || !pre.Owned || !pre.Configured || pre.Internal {
		t.Fatalf("pre-commit = %#v", pre)
	}
	if post := statuses[1]; post.Name != "post-commit" || !post.Owned || post.Configured || !post.Internal {
		t.Fatalf("post-commit = %#v", post)
	}
}

func TestInspectManyRefusesHeldRegistryLease(t *testing.T) {
	repo, _ := testRepository(t)
	if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(filepath.Join(repo.GitDir, "outgit", "hooks.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	if _, err := (Store{Repo: &repo}).InspectMany(t.Context(), "pre-commit", "post-commit"); !errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("InspectMany error = %v, want lockx.ErrHeld", err)
	}
}

func TestInspectReportsOneHook(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), true); err != nil {
		t.Fatal(err)
	}
	pre, err := store.Inspect(t.Context(), "pre-commit")
	if err != nil {
		t.Fatal(err)
	}
	if !pre.Owned || !pre.Configured || pre.Internal {
		t.Fatalf("pre-commit = %#v", pre)
	}
	post, err := store.Inspect(t.Context(), "post-commit")
	if err != nil {
		t.Fatal(err)
	}
	if !post.Owned || post.Configured || !post.Internal {
		t.Fatalf("post-commit = %#v", post)
	}
	if _, err := store.Inspect(t.Context(), "not-a-hook"); err == nil {
		t.Fatal("Inspect accepted an unknown hook name")
	}
}
