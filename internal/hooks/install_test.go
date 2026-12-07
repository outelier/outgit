package hooks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

func testRepository(t *testing.T) (gitx.Repository, string) {
	t.Helper()
	root := t.TempDir()
	if err := runGit(root, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Discover(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	return repo, root
}

func runGit(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	return cmd.Run()
}

func testBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outgit-bin")
	if err := os.WriteFile(path, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstallRefusesForeignHookBeforeWritingAnything(t *testing.T) {
	repo, _ := testRepository(t)
	hooksPath := filepath.Join(repo.GitDir, "hooks")
	foreign := []byte("#!/bin/sh\necho foreign\n")
	if err := os.WriteFile(filepath.Join(hooksPath, "pre-commit"), foreign, 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := (Store{Repo: &repo}).Install(context.Background(), []string{"pre-commit"}, testBinary(t), false)
	if err == nil || !strings.Contains(err.Error(), "foreign") {
		t.Fatalf("Install error = %v, want foreign refusal", err)
	}
	got, readErr := os.ReadFile(filepath.Join(hooksPath, "pre-commit"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !reflect.DeepEqual(got, foreign) {
		t.Fatalf("foreign hook changed: %q", got)
	}
}

func TestInstallOwnsAndUninstallRemoves(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}

	statuses, err := store.Install(context.Background(), []string{"pre-commit"}, testBinary(t), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != "owned" || !statuses[0].Owned {
		t.Fatalf("install statuses = %#v", statuses)
	}
	wrapper, err := os.ReadFile(filepath.Join(repo.GitDir, "hooks", "pre-commit"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(wrapper), "#!/bin/sh\n# managed by outgit; do not edit\n") {
		t.Fatalf("wrapper header = %q", wrapper)
	}

	statuses, err = store.Uninstall(context.Background(), []string{"pre-commit"})
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != "absent" {
		t.Fatalf("uninstall statuses = %#v", statuses)
	}
	if _, err := os.Stat(filepath.Join(repo.GitDir, "hooks", "pre-commit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook stat error = %v, want not exist", err)
	}
}

func TestModifiedOwnedHookIsDriftedAndRefused(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo.GitDir, "hooks", "pre-commit")
	if err := os.WriteFile(path, []byte("modified\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	statuses, err := store.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != "drifted" || !statuses[0].Drifted {
		t.Fatalf("status = %#v", statuses)
	}
	if _, err := store.Uninstall(context.Background(), []string{"pre-commit"}); err == nil {
		t.Fatal("Uninstall unexpectedly removed drifted hook")
	}
}

func TestInstallIdempotentForUnchangedWrapper(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	binary := testBinary(t)
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo.GitDir, "hooks", "pre-commit")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("idempotent install changed wrapper bytes")
	}
}

func TestStatusJSONExactShape(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(context.Background(), []string{"pre-push", "pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	statuses, err := store.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !sort.SliceIsSorted(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name }) {
		t.Fatalf("statuses not sorted: %#v", statuses)
	}
	payload, err := json.Marshal(struct {
		SchemaVersion int      `json:"schema_version"`
		Hooks         []Status `json:"hooks"`
	}{1, statuses})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `"schema_version":1`) || !strings.Contains(string(payload), `"internal":false`) {
		t.Fatalf("JSON = %s", payload)
	}
}

func TestRegistryUsesSHA256AndNeverGitIndexLock(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(repo.GitDir, "outgit", "hooks.json")
	data, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	var registry Registry
	if err := json.Unmarshal(data, &registry); err != nil {
		t.Fatal(err)
	}
	wrapper, err := os.ReadFile(filepath.Join(repo.GitDir, "hooks", "pre-commit"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(wrapper)
	if registry.Hooks["pre-commit"].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("registry checksum does not match wrapper")
	}
	if _, err := os.Stat(repo.IndexPath + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("index lock = %v", err)
	}
}

func TestRegistryLockSerializesInstall(t *testing.T) {
	repo, _ := testRepository(t)
	lockDir := filepath.Join(repo.GitDir, "outgit")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := lockx.Acquire(filepath.Join(lockDir, "hooks.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	_, err = (Store{Repo: &repo}).Install(context.Background(), []string{"pre-commit"}, testBinary(t), false)
	if !errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Install error = %v, want lockx.ErrHeld", err)
	}
	store := Store{Repo: &repo}
	if _, err := store.Uninstall(t.Context(), []string{"pre-commit"}); !errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Uninstall error = %v, want lockx.ErrHeld", err)
	}
	if _, err := store.Inspect(t.Context(), PostCommitHook); !errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Inspect error = %v, want lockx.ErrHeld", err)
	}
}

func TestInstallUnchangedLeavesRegistryBytesUntouched(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	binary := testBinary(t)
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(repo.GitDir, "outgit", "hooks.json")
	before, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("unchanged install rewrote registry: before %q after %q", before, after)
	}
}

func TestStageFileWritesCompleteDurableTempWithMode(t *testing.T) {
	dir := t.TempDir()
	data := []byte("complete\n")
	staged, err := stageFile(dir, data, 0o751)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(staged.path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o751 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
	got, err := os.ReadFile(staged.path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("temp bytes = %q", got)
	}
}

func TestInstallPreflightsAllNamesBeforeWriting(t *testing.T) {
	repo, _ := testRepository(t)
	hooksPath := filepath.Join(repo.GitDir, "hooks")
	foreign := []byte("#!/bin/sh\nforeign\n")
	foreignPath := filepath.Join(hooksPath, "pre-push")
	if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(repo.GitDir, "outgit", "hooks.json")

	_, err := (Store{Repo: &repo}).Install(context.Background(), []string{"pre-commit", "pre-push"}, testBinary(t), false)
	if err == nil || !strings.Contains(err.Error(), `hook "pre-push" is foreign`) {
		t.Fatalf("Install error = %v, want second-name foreign refusal", err)
	}
	if _, err := os.Stat(filepath.Join(hooksPath, "pre-commit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first hook stat = %v, want absent", err)
	}
	got, err := os.ReadFile(foreignPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, foreign) {
		t.Fatalf("foreign hook changed: %q", got)
	}
	if _, err := os.Stat(registryPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("registry stat = %v, want absent", err)
	}
}

func TestInstallPreservesIndexLockWhileRegistryLeaseIsHeld(t *testing.T) {
	repo, _ := testRepository(t)
	indexLock := repo.IndexPath + ".lock"
	before := []byte("caller-owned index lock\n")
	if err := os.WriteFile(indexLock, before, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeState, err := snapshot(filepath.Dir(indexLock), filepath.Base(indexLock), true)
	if err != nil {
		t.Fatal(err)
	}
	lockDir := filepath.Join(repo.GitDir, "outgit")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := lockx.Acquire(filepath.Join(lockDir, "hooks.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	_, err = (Store{Repo: &repo}).Install(context.Background(), []string{"pre-commit"}, testBinary(t), false)
	if !errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Install error = %v, want held registry lease", err)
	}
	afterState, err := snapshot(filepath.Dir(indexLock), filepath.Base(indexLock), true)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(indexLock)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeState.info, afterState.info) || !bytes.Equal(before, after) {
		t.Fatal("index lock identity or bytes changed")
	}
}

func TestInstallIdempotentPreservesWrapperAndRegistryIdentity(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	binary := testBinary(t)
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(repo.GitDir, "hooks", "pre-commit")
	registryPath := filepath.Join(repo.GitDir, "outgit", "hooks.json")
	wrapperInfo, err := os.Lstat(hookPath)
	if err != nil {
		t.Fatal(err)
	}
	wrapper, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal(err)
	}
	registryInfo, err := os.Lstat(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}
	wrapperInfoAfter, _ := os.Lstat(hookPath)
	registryInfoAfter, _ := os.Lstat(registryPath)
	wrapperAfter, _ := os.ReadFile(hookPath)
	registryAfter, _ := os.ReadFile(registryPath)
	if !os.SameFile(wrapperInfo, wrapperInfoAfter) || !bytes.Equal(wrapper, wrapperAfter) {
		t.Fatal("idempotent install changed wrapper identity or bytes")
	}
	if !os.SameFile(registryInfo, registryInfoAfter) || !bytes.Equal(registry, registryAfter) {
		t.Fatal("idempotent install changed registry identity or bytes")
	}
	if _, err := store.Install(context.Background(), []string{"pre-push"}, binary, false); err != nil {
		t.Fatal(err)
	}
	wrapperInfoAfterSecond, _ := os.Lstat(hookPath)
	wrapperAfterSecond, _ := os.ReadFile(hookPath)
	if !os.SameFile(wrapperInfo, wrapperInfoAfterSecond) || !bytes.Equal(wrapper, wrapperAfterSecond) {
		t.Fatal("adding second hook rewrote first wrapper")
	}
	var final Registry
	finalBytes, _ := os.ReadFile(registryPath)
	if err := json.Unmarshal(finalBytes, &final); err != nil {
		t.Fatal(err)
	}
	var original Registry
	if err := json.Unmarshal(registry, &original); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original.Hooks["pre-commit"], final.Hooks["pre-commit"]) {
		t.Fatal("adding second hook changed first registry record")
	}
}

func TestStateInstallRollsBackAfterLateForeignHook(t *testing.T) {
	dir := t.TempDir()
	foreign := []byte("foreign\n")
	foreignPath := filepath.Join(dir, "pre-push")
	if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	state := &storeState{hooks: dir, registryPath: filepath.Join(t.TempDir(), "hooks.json"), registry: Registry{SchemaVersion: 1, Hooks: map[string]Record{}}}
	pending := []hookChange{
		{name: "pre-commit", file: fileSnapshot{data: []byte("new\n")}},
		{name: "pre-push", file: fileSnapshot{data: []byte("other\n")}},
	}
	if err := state.install(pending, false); err == nil {
		t.Fatal("state.install unexpectedly succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "pre-commit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rolled-back hook stat = %v", err)
	}
	got, err := os.ReadFile(foreignPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, foreign) {
		t.Fatal("late foreign hook changed")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "pre-push" {
		t.Fatalf("directory entries after rollback = %#v", entries)
	}
}

func TestStateInstallRegistryRenameFailureCleansWrapperAndTemp(t *testing.T) {
	dir := t.TempDir()
	foreign := []byte("foreign\n")
	foreignPath := filepath.Join(dir, "foreign-hook")
	if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(t.TempDir(), "hooks.json")
	if err := os.Mkdir(registryPath, 0o755); err != nil {
		t.Fatal(err)
	}
	foreignInfo, err := os.Lstat(foreignPath)
	if err != nil {
		t.Fatal(err)
	}
	state := &storeState{hooks: dir, registryPath: registryPath, registry: Registry{SchemaVersion: 1, Hooks: map[string]Record{}}}
	err = state.install([]hookChange{{name: "pre-commit", file: fileSnapshot{data: []byte("new\n")}}}, false)
	if err == nil || !strings.Contains(err.Error(), "replace hook registry") {
		t.Fatalf("state.install error = %v, want registry replacement failure", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pre-commit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrapper stat = %v, want absent", err)
	}
	got, err := os.ReadFile(foreignPath)
	if err != nil {
		t.Fatal(err)
	}
	gotInfo, _ := os.Lstat(foreignPath)
	if !bytes.Equal(got, foreign) || !os.SameFile(foreignInfo, gotInfo) {
		t.Fatal("foreign file changed")
	}
	entries, err := os.ReadDir(filepath.Dir(registryPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".outgit-hook-") {
			t.Fatalf("temporary registry file remains: %s", entry.Name())
		}
	}
}

func TestUninstallRejectsStaleSnapshotsByIdentityAndBytes(t *testing.T) {
	dir := t.TempDir()
	data := []byte("owned\n")
	path := filepath.Join(dir, "pre-commit")
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
	stale, err := snapshot(dir, "pre-commit", true)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "replacement")
	if err := os.WriteFile(replacement, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	replacementInfo, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(stale.info, replacementInfo) {
		t.Fatal("replacement unexpectedly reused stale identity")
	}
	state := &storeState{hooks: dir, registryPath: filepath.Join(t.TempDir(), "hooks.json")}
	if err := state.uninstall([]hookChange{{name: "pre-commit", file: stale}}); err == nil {
		t.Fatal("uninstall removed same-byte replacement")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, data) {
		t.Fatal("replacement bytes changed")
	}

	current, err := snapshot(dir, "pre-commit", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("modified\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := state.uninstall([]hookChange{{name: "pre-commit", file: current}}); err == nil {
		t.Fatal("uninstall removed hash-only modification")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallRestoresRemovedEntriesAfterSecondFailure(t *testing.T) {
	dir := t.TempDir()
	first := []byte("first\n")
	second := []byte("second\n")
	if err := os.WriteFile(filepath.Join(dir, "pre-commit"), first, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pre-push"), []byte("foreign\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	firstSnapshot, _ := snapshot(dir, "pre-commit", true)
	secondSnapshot, _ := snapshot(dir, "pre-push", true)
	state := &storeState{hooks: dir, registryPath: filepath.Join(t.TempDir(), "hooks.json")}
	err := state.uninstall([]hookChange{{name: "pre-commit", file: firstSnapshot}, {name: "pre-push", file: fileSnapshot{info: secondSnapshot.info, data: second}}})
	if err == nil {
		t.Fatal("uninstall unexpectedly succeeded")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "pre-commit")); !bytes.Equal(got, first) {
		t.Fatal("removed first entry was not restored")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "pre-push")); !bytes.Equal(got, []byte("foreign\n")) {
		t.Fatal("second entry was clobbered")
	}
}

func TestUninstallRestoresAllEntriesAfterRegistryCommitFailure(t *testing.T) {
	dir := t.TempDir()
	pending := make([]hookChange, 2)
	for i, name := range []string{"pre-commit", "pre-push"} {
		data := []byte(name + "\n")
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Fatal(err)
		}
		pending[i].name = name
		pending[i].file, _ = snapshot(dir, name, true)
	}
	registryPath := filepath.Join(t.TempDir(), "hooks.json")
	if err := os.Mkdir(registryPath, 0o755); err != nil {
		t.Fatal(err)
	}
	state := &storeState{hooks: dir, registryPath: registryPath}
	if err := state.uninstall(pending); err == nil {
		t.Fatal("uninstall unexpectedly succeeded")
	}
	for _, change := range pending {
		got, err := os.ReadFile(filepath.Join(dir, change.name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, change.file.data) {
			t.Fatalf("%s was not restored", change.name)
		}
	}
}

func TestRollbackReportsConcurrentReplacementWithoutClobber(t *testing.T) {
	for _, action := range []string{"install", "uninstall"} {
		t.Run(action, func(t *testing.T) {
			repo, _ := testRepository(t)
			store := Store{Repo: &repo}
			binary := testBinary(t)
			const name = "pre-commit"
			data := wrapperScript(binary, name)
			if action == "uninstall" {
				if _, err := store.Install(t.Context(), []string{name}, binary, false); err != nil {
					t.Fatal(err)
				}
			}
			state, err := store.open(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer state.close()
			path := filepath.Join(state.hooks, name)
			replacement := filepath.Join(state.hooks, "replacement")
			// Create the different file before removing the original so that even
			// a filesystem that recycles IDs sees a distinct replacement.
			if err := os.WriteFile(replacement, data, 0o755); err != nil {
				t.Fatal(err)
			}
			commitFailure := errors.New("registry replacement failed")
			commit := func() error {
				if action == "install" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Rename(replacement, path); err != nil {
					t.Fatal(err)
				}
				return commitFailure
			}
			if action == "install" {
				err = state.publishHooks([]hookChange{{name: name, file: fileSnapshot{data: data}}}, false, commit)
			} else {
				file, snapshotErr := snapshot(state.hooks, name, true)
				if snapshotErr != nil {
					t.Fatal(snapshotErr)
				}
				err = state.removeHooks([]hookChange{{name: name, file: file}}, commit)
			}
			if !errors.Is(err, commitFailure) || !strings.Contains(err.Error(), map[string]string{"install": "replaced hook", "uninstall": "restore hook"}[action]) {
				t.Fatalf("got %v, want commit and rollback failures", err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(data, got) {
				t.Fatalf("replacement changed: %q, %v", got, err)
			}
		})
	}
}

func TestInstallRefusesDifferentExecutableWithoutChangingExistingWrapper(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err == nil || !strings.Contains(err.Error(), "different executable") {
		t.Fatalf("Install error = %v, want executable mismatch", err)
	}
	status, err := store.Status(t.Context())
	if err != nil || len(status) != 1 || !status[0].Owned {
		t.Fatalf("existing wrapper no longer owned: %v, %v", status, err)
	}
}

func TestPublishDoesNotClobberExistingEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pre-commit")
	before := []byte("existing\n")
	if err := os.WriteFile(path, before, 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publish(dir, "pre-commit", []byte("new\n"), 0o755); err == nil {
		t.Fatal("publish unexpectedly replaced existing entry")
	}
	afterInfo, _ := os.Lstat(path)
	after, _ := os.ReadFile(path)
	if !os.SameFile(info, afterInfo) || !bytes.Equal(before, after) {
		t.Fatal("existing entry was clobbered")
	}
}

func TestStageAndFillFileReportRealFilesystemErrors(t *testing.T) {
	if _, err := stageFile(filepath.Join(t.TempDir(), "missing"), []byte("data"), 0o600); err == nil {
		t.Fatal("stageFile unexpectedly succeeded in missing directory")
	}
	file, err := os.CreateTemp(t.TempDir(), "closed-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fillFile(file, []byte("data"), 0o600); err == nil {
		t.Fatal("fillFile unexpectedly succeeded on closed file")
	}
}

func TestHookStagingAndRemovalFailuresLeaveExistingFilesAlone(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("leave intact"), 0o600); err != nil {
		t.Fatal(err)
	}
	change := hookChange{name: "pre-push", file: fileSnapshot{data: []byte("new\n")}}
	state := &storeState{hooks: blocked}
	if err := state.install([]hookChange{change}, false); err == nil {
		t.Fatal("install accepted a file as its hooks directory")
	}
	if _, err := publish(blocked, change.name, change.file.data, 0o755); err == nil {
		t.Fatal("publish accepted a file as its hooks directory")
	}
	if err := removeMatching(blocked, change); err == nil {
		t.Fatal("removal accepted a file as its hooks directory")
	}
	if err := removeMatching(dir, hookChange{name: "invalid\x00name"}); err == nil {
		t.Fatal("removal accepted an invalid hook pathname")
	}
	if got, err := os.ReadFile(blocked); err != nil || string(got) != "leave intact" {
		t.Fatalf("pre-existing file changed: %q, %v", got, err)
	}
	file, err := os.CreateTemp(dir, "closed-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := finishStaging(file, change.file.data, 0o755); err == nil {
		t.Fatal("staging accepted a closed file descriptor")
	}
	if _, err := os.Stat(file.Name()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed staging left a temporary file: %v", err)
	}
}

func TestInvalidOrUnavailableRegistryCannotBeCommitted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hooks.json")
	state := &storeState{
		registryPath: path,
		registry: Registry{SchemaVersion: 1, Hooks: map[string]Record{
			"pre-commit": {InstalledAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
		}},
	}
	if err := state.writeRegistry(); err == nil {
		t.Fatal("committed a registry with an unencodable timestamp")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed marshal created a registry: %v", err)
	}
	state.registry.Hooks = map[string]Record{}
	state.registryPath = filepath.Join(dir, "missing", "hooks.json")
	if err := state.writeRegistry(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write registry into missing directory: %v", err)
	}
}

func TestUninstallRefusesSymlinkedOwnedHook(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	binary := testBinary(t)
	if _, err := store.Install(context.Background(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(repo.GitDir, "hooks", "pre-commit")
	original, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, original, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(hookPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, hookPath); err != nil {
		t.Skipf("file symlinks unavailable: %v", err)
	}
	if _, err := store.Uninstall(context.Background(), []string{"pre-commit"}); err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatalf("Uninstall error = %v, want symlink refusal", err)
	}
	if _, err := os.Lstat(hookPath); err != nil {
		t.Fatalf("hook symlink lost: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatal("symlink target changed")
	}
}

func TestInstallRejectsUnknownHookName(t *testing.T) {
	if _, err := (Store{}).Install(context.Background(), []string{"bogus"}, "binary", false); err == nil || !strings.Contains(err.Error(), "invalid hook name") {
		t.Fatalf("Install error = %v, want invalid hook name", err)
	}
	if _, err := (Store{}).Uninstall(context.Background(), []string{"bogus"}); err == nil || !strings.Contains(err.Error(), "invalid hook name") {
		t.Fatalf("Uninstall error = %v, want invalid hook name", err)
	}
}

func TestEmptyOperationsDoNotCreateRegistry(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if statuses, err := store.Install(context.Background(), nil, testBinary(t), false); err != nil || statuses != nil {
		t.Fatalf("empty install = %#v, %v", statuses, err)
	}
	if statuses, err := store.Uninstall(context.Background(), nil); err != nil || statuses != nil {
		t.Fatalf("empty uninstall = %#v, %v", statuses, err)
	}
	if _, err := os.Stat(filepath.Join(repo.GitDir, "outgit", "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("registry stat = %v, want absent", err)
	}
}

func TestPlanRolesSkipsAbsentUnrequiredHook(t *testing.T) {
	state := &storeState{hooks: t.TempDir(), registry: Registry{SchemaVersion: 1, Hooks: map[string]Record{}}}
	entries := []inspectedHook{{status: Status{Name: "pre-push", State: "absent"}}}
	plan, statuses, err := state.planRoles(entries, map[string]desiredHook{"pre-push": {}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.empty() || len(statuses) != 0 {
		t.Fatalf("plan = %#v, statuses = %#v, want a no-op", plan, statuses)
	}
}

func TestApplyPlanEmptyIsNoOp(t *testing.T) {
	state := &storeState{
		hooks:        t.TempDir(),
		registryPath: filepath.Join(t.TempDir(), "hooks.json"),
		registry:     Registry{SchemaVersion: 1, Hooks: map[string]Record{}},
	}
	commitCalled := false
	err := state.applyPlan(hookPlan{}, func() error {
		commitCalled = true
		return errors.New("empty plan must not commit")
	})
	if err != nil {
		t.Fatalf("applyPlan(empty) error = %v", err)
	}
	if commitCalled {
		t.Fatal("applyPlan(empty) invoked commit")
	}
	if _, err := os.Stat(state.registryPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty plan wrote a registry: %v", err)
	}
}

func TestApplyPlanDefaultsToRegistryWriter(t *testing.T) {
	dir := t.TempDir()
	data := []byte("new pre-commit\n")
	state := &storeState{
		hooks:        dir,
		registryPath: filepath.Join(t.TempDir(), "hooks.json"),
		registry:     Registry{SchemaVersion: 1, Hooks: map[string]Record{}},
	}
	plan := hookPlan{
		creates: []hookChange{{name: "pre-commit", file: fileSnapshot{data: data}}},
		records: map[string]Record{"pre-commit": recordFor("pre-commit", data, dir, true, false)},
	}
	if err := state.applyPlan(plan, nil); err != nil {
		t.Fatalf("applyPlan(nil commit) error = %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "pre-commit")); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("hook bytes = %q, %v", got, err)
	}
	registry, err := readRegistry(state.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if record := registry.Hooks["pre-commit"]; record.SHA256 != sha256Bytes(data) || !record.Configured {
		t.Fatalf("registry record = %#v", record)
	}
}

func TestInstallReportsRemovalRefusal(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	binary := testBinary(t)
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, binary, true); err != nil {
		t.Fatal(err)
	}
	postPath := filepath.Join(repo.GitDir, "hooks", PostCommitHook)
	wrapper, err := os.ReadFile(postPath)
	if err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(t.TempDir(), "decoy")
	if err := os.WriteFile(decoy, wrapper, 0o755); err != nil {
		t.Fatal(err)
	}
	decoyInfo, err := os.Lstat(decoy)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the wrapper being replaced between inspection and removal while
	// keeping identical bytes, so only the file identity differs.
	replaceInspectionSnapshot(t, func(dir, name string, read bool) (fileSnapshot, error) {
		if name == PostCommitHook {
			return fileSnapshot{info: decoyInfo, data: wrapper}, nil
		}
		return snapshot(dir, name, read)
	})
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, binary, false); err == nil || !strings.Contains(err.Error(), "refuse to remove") {
		t.Fatalf("Install error = %v, want removal refusal", err)
	}
	if got, err := os.ReadFile(postPath); err != nil || !bytes.Equal(got, wrapper) {
		t.Fatalf("post-commit changed: %q, %v", got, err)
	}
}

func TestUninstallReportsRemovalRefusal(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	binary := testBinary(t)
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, binary, false); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(repo.GitDir, "hooks", "pre-commit")
	wrapper, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(t.TempDir(), "decoy")
	if err := os.WriteFile(decoy, wrapper, 0o755); err != nil {
		t.Fatal(err)
	}
	decoyInfo, err := os.Lstat(decoy)
	if err != nil {
		t.Fatal(err)
	}
	replaceInspectionSnapshot(t, func(dir, name string, read bool) (fileSnapshot, error) {
		if name == "pre-commit" {
			return fileSnapshot{info: decoyInfo, data: wrapper}, nil
		}
		return snapshot(dir, name, read)
	})
	if _, err := store.Uninstall(t.Context(), []string{"pre-commit"}); err == nil || !strings.Contains(err.Error(), "refuse to remove") {
		t.Fatalf("Uninstall error = %v, want removal refusal", err)
	}
	if _, err := os.Stat(hookPath); err != nil {
		t.Fatalf("pre-commit disappeared: %v", err)
	}
}

func TestUninstallRefusesDriftedPostCommitWithoutBinary(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), true); err != nil {
		t.Fatal(err)
	}
	postPath := filepath.Join(repo.GitDir, "hooks", PostCommitHook)
	if err := os.WriteFile(postPath, []byte("drifted\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Uninstall(t.Context(), []string{PostCommitHook}); err == nil || !strings.Contains(err.Error(), "is drifted") {
		t.Fatalf("Uninstall error = %v, want drifted refusal", err)
	}
}

func TestUninstallRemovesSelectedPreAndPostCommit(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), true); err != nil {
		t.Fatal(err)
	}
	statuses, err := store.Uninstall(t.Context(), []string{"pre-commit", PostCommitHook})
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || statuses[0].State != "absent" || statuses[1].State != "absent" {
		t.Fatalf("uninstall statuses = %#v, want both absent", statuses)
	}
	for _, name := range []string{"pre-commit", PostCommitHook} {
		if _, err := os.Stat(filepath.Join(repo.GitDir, "hooks", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s stat = %v, want absent", name, err)
		}
	}
}

func TestUninstallPreCommitRemovesAutomaticPostCommit(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Uninstall(t.Context(), []string{"pre-commit"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pre-commit", PostCommitHook} {
		if _, err := os.Stat(filepath.Join(repo.GitDir, "hooks", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s stat = %v, want absent", name, err)
		}
	}
}

func TestPlanRolesUpdatesOwnedHookRoles(t *testing.T) {
	dir := t.TempDir()
	state := &storeState{
		hooks: dir,
		registry: Registry{SchemaVersion: 1, Hooks: map[string]Record{
			PostCommitHook: recordFor(PostCommitHook, []byte("wrapper"), dir, false, true),
		}},
	}
	entries := []inspectedHook{{status: Status{Name: PostCommitHook, State: "owned", Owned: true, Internal: true}}}
	desired := map[string]desiredHook{PostCommitHook: {present: true, configured: true, internal: true}}
	plan, statuses, err := state.planRoles(entries, desired, "")
	if err != nil {
		t.Fatal(err)
	}
	updated, ok := plan.updates[PostCommitHook]
	if !ok || !updated.Configured || !updated.Internal {
		t.Fatalf("plan updates = %#v, want an updated post-commit record", plan.updates)
	}
	if len(statuses) != 1 || !statuses[0].Configured || !statuses[0].Internal {
		t.Fatalf("statuses = %#v", statuses)
	}
}

func recordFor(name string, data []byte, dir string, configured, internal bool) Record {
	_ = name
	return Record{
		SHA256:      sha256Bytes(data),
		InstalledAt: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		HooksPath:   dir,
		Configured:  configured,
		Internal:    internal,
	}
}

func TestHookMutationRollsBackRolesAndFiles(t *testing.T) {
	t.Run("publication failure keeps existing bytes modes and registry", func(t *testing.T) {
		dir := t.TempDir()
		existing := []byte("existing pre-commit\n")
		prePath := filepath.Join(dir, "pre-commit")
		if err := os.WriteFile(prePath, existing, 0o751); err != nil {
			t.Fatal(err)
		}
		preInfo, err := os.Stat(prePath)
		if err != nil {
			t.Fatal(err)
		}
		foreign := []byte("foreign pre-push\n")
		foreignPath := filepath.Join(dir, "pre-push")
		if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
			t.Fatal(err)
		}
		registryPath := filepath.Join(t.TempDir(), "hooks.json")
		registryBefore := []byte(`{"schema_version":1,"hooks":{}}` + "\n")
		if err := os.WriteFile(registryPath, registryBefore, 0o600); err != nil {
			t.Fatal(err)
		}
		state := &storeState{hooks: dir, registryPath: registryPath, registry: Registry{SchemaVersion: 1, Hooks: map[string]Record{}}}

		plan := hookPlan{
			creates: []hookChange{
				{name: "post-commit", file: fileSnapshot{data: []byte("new post-commit\n")}},
				{name: "pre-push", file: fileSnapshot{data: []byte("new pre-push\n")}},
			},
			records: map[string]Record{
				"post-commit": recordFor("post-commit", []byte("new post-commit\n"), dir, false, true),
				"pre-push":    recordFor("pre-push", []byte("new pre-push\n"), dir, true, false),
			},
		}
		if err := state.applyPlan(plan, state.writeRegistry); err == nil {
			t.Fatal("applyPlan unexpectedly published over a foreign file")
		}
		got, err := os.ReadFile(prePath)
		if err != nil || !bytes.Equal(got, existing) {
			t.Fatalf("existing wrapper changed: %q, %v", got, err)
		}
		info, err := os.Stat(prePath)
		if err != nil || info.Mode() != preInfo.Mode() {
			t.Fatalf("existing wrapper mode = %v, %v; before %v", info, err, preInfo.Mode())
		}
		got, err = os.ReadFile(foreignPath)
		if err != nil || !bytes.Equal(got, foreign) {
			t.Fatalf("foreign file changed: %q, %v", got, err)
		}
		assertNoPostCommit(t, dir)
		got, err = os.ReadFile(registryPath)
		if err != nil || !bytes.Equal(got, registryBefore) {
			t.Fatalf("registry changed: %q, %v", got, err)
		}
	})

	t.Run("registry failure restores removed and created wrappers", func(t *testing.T) {
		dir := t.TempDir()
		owned := []byte("owned post-commit\n")
		postPath := filepath.Join(dir, "post-commit")
		if err := os.WriteFile(postPath, owned, 0o751); err != nil {
			t.Fatal(err)
		}
		postInfo, err := os.Lstat(postPath)
		if err != nil {
			t.Fatal(err)
		}
		registryPath := filepath.Join(t.TempDir(), "hooks.json")
		registryBefore := []byte(`{"schema_version":1,"hooks":{}}` + "\n")
		if err := os.WriteFile(registryPath, registryBefore, 0o600); err != nil {
			t.Fatal(err)
		}
		postRecord := recordFor("post-commit", owned, dir, true, true)
		state := &storeState{
			hooks:        dir,
			registryPath: registryPath,
			registry:     Registry{SchemaVersion: 1, Hooks: map[string]Record{"post-commit": postRecord}},
		}
		postSnapshot, err := snapshot(dir, "post-commit", true)
		if err != nil {
			t.Fatal(err)
		}
		plan := hookPlan{
			creates: []hookChange{{name: "pre-commit", file: fileSnapshot{data: []byte("new pre-commit\n")}}},
			removes: []hookChange{{name: "post-commit", file: postSnapshot}},
			records: map[string]Record{"pre-commit": recordFor("pre-commit", []byte("new pre-commit\n"), dir, true, false)},
		}
		commitFailure := errors.New("registry replacement failed")
		err = state.applyPlan(plan, func() error { return commitFailure })
		if !errors.Is(err, commitFailure) {
			t.Fatalf("applyPlan error = %v, want %v", err, commitFailure)
		}
		got, err := os.ReadFile(postPath)
		if err != nil || !bytes.Equal(got, owned) {
			t.Fatalf("removed wrapper not restored: %q, %v", got, err)
		}
		restoredInfo, _ := os.Lstat(postPath)
		if restoredInfo == nil || restoredInfo.Mode().Perm() != postInfo.Mode().Perm() {
			t.Fatalf("restored wrapper mode = %v, want %v", restoredInfo, postInfo.Mode().Perm())
		}
		if _, statErr := os.Stat(filepath.Join(dir, "pre-commit")); !os.IsNotExist(statErr) {
			t.Fatalf("created wrapper remains: %v", statErr)
		}
		got, err = os.ReadFile(registryPath)
		if err != nil || !bytes.Equal(got, registryBefore) {
			t.Fatalf("registry changed: %q, %v", got, err)
		}
		if state.registry.Hooks["post-commit"] != postRecord {
			t.Fatalf("in-memory registry not restored: %#v", state.registry.Hooks)
		}
	})

	t.Run("rollback never removes an unrelated replacement", func(t *testing.T) {
		dir := t.TempDir()
		registryPath := filepath.Join(t.TempDir(), "hooks.json")
		state := &storeState{hooks: dir, registryPath: registryPath, registry: Registry{SchemaVersion: 1, Hooks: map[string]Record{}}}
		data := []byte("new pre-commit\n")
		commitFailure := errors.New("registry replacement failed")
		plan := hookPlan{
			creates: []hookChange{
				{name: "pre-commit", file: fileSnapshot{data: data}},
				{name: "pre-push", file: fileSnapshot{data: []byte("new pre-push\n")}},
			},
			records: map[string]Record{
				"pre-commit": recordFor("pre-commit", data, dir, true, false),
				"pre-push":   recordFor("pre-push", []byte("new pre-push\n"), dir, true, false),
			},
		}
		commit := func() error {
			replacement := filepath.Join(dir, "replacement")
			if err := os.Rename(filepath.Join(dir, "pre-commit"), replacement); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "pre-commit"), data, 0o755); err != nil {
				t.Fatal(err)
			}
			return commitFailure
		}
		err := state.applyPlan(plan, commit)
		if !errors.Is(err, commitFailure) || !strings.Contains(err.Error(), "replaced hook") {
			t.Fatalf("applyPlan error = %v, want commit and replacement failures", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "pre-commit"))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("replacement changed: %q, %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "replacement")); err != nil {
			t.Fatalf("unrelated replacement removed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "pre-push")); !os.IsNotExist(err) {
			t.Fatalf("cleanly created wrapper remains: %v", err)
		}
	})

	t.Run("role-only updates leave wrapper bytes and install time unchanged", func(t *testing.T) {
		repo, _ := testRepository(t)
		store := Store{Repo: &repo}
		binary := testBinary(t)
		if _, err := store.Install(t.Context(), []string{"pre-commit"}, binary, true); err != nil {
			t.Fatal(err)
		}
		state, err := store.open(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer state.close()
		postPath := filepath.Join(state.hooks, "post-commit")
		wrapper, err := os.ReadFile(postPath)
		if err != nil {
			t.Fatal(err)
		}
		wrapperInfo, err := os.Lstat(postPath)
		if err != nil {
			t.Fatal(err)
		}
		postRecord := state.registry.Hooks["post-commit"]
		updated := postRecord
		updated.Configured = true
		if err := state.applyPlan(hookPlan{updates: map[string]Record{"post-commit": updated}}, state.writeRegistry); err != nil {
			t.Fatal(err)
		}
		afterWrapper, err := os.ReadFile(postPath)
		if err != nil {
			t.Fatal(err)
		}
		afterInfo, err := os.Lstat(postPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(wrapper, afterWrapper) || !os.SameFile(wrapperInfo, afterInfo) {
			t.Fatal("role-only update rewrote the wrapper")
		}
		reloaded, err := readRegistry(state.registryPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := reloaded.Hooks["post-commit"]; got.Configured != true || got.Internal != true || !got.InstalledAt.Equal(postRecord.InstalledAt) || got.SHA256 != postRecord.SHA256 {
			t.Fatalf("role-only update changed the record: %#v", got)
		}
	})
}

func assertNoPostCommit(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "post-commit" {
			t.Fatalf("post-commit remains in %s", dir)
		}
	}
}
