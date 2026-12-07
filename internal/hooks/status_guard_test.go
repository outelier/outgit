package hooks

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func skipIfPrivilegedReader(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("file permissions do not deny reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("a privileged user can read mode 000 files")
	}
}

func TestStatusSurfacesSupportedHookReadFailure(t *testing.T) {
	skipIfPrivilegedReader(t)
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo.GitDir, "hooks", "pre-commit")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(path, 0o755) }()

	statuses, err := store.Status(t.Context())
	if err == nil {
		t.Fatalf("Status() = %#v, want a read failure", statuses)
	}
	if statuses != nil {
		t.Fatalf("Status() statuses = %#v, want nil on error", statuses)
	}
}

func TestStatusSurfacesPostCommitHookReadFailure(t *testing.T) {
	skipIfPrivilegedReader(t)
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), true); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo.GitDir, "hooks", PostCommitHook)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(path, 0o755) }()

	statuses, err := store.Status(t.Context())
	if err == nil {
		t.Fatalf("Status() = %#v, want a read failure", statuses)
	}
	if statuses != nil {
		t.Fatalf("Status() statuses = %#v, want nil on error", statuses)
	}
}

// TestStatusSurfacesInspectionFailures covers both inspection error returns
// without relying on POSIX permission denial.
func TestStatusSurfacesInspectionFailures(t *testing.T) {
	t.Run("supported", func(t *testing.T) {
		repo, _ := testRepository(t)
		replaceInspectionSnapshot(t, func(dir, name string, read bool) (fileSnapshot, error) {
			if name == "pre-commit" {
				return fileSnapshot{}, errors.New("injected inspection failure")
			}
			return snapshot(dir, name, read)
		})

		statuses, err := (Store{Repo: &repo}).Status(t.Context())
		if err == nil || !strings.Contains(err.Error(), "injected inspection failure") {
			t.Fatalf("Status() error = %v, want the injected inspection failure", err)
		}
		if statuses != nil {
			t.Fatalf("Status() statuses = %#v, want nil on error", statuses)
		}
	})

	t.Run("post-commit", func(t *testing.T) {
		repo, _ := testRepository(t)
		store := Store{Repo: &repo}
		if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), true); err != nil {
			t.Fatal(err)
		}
		replaceInspectionSnapshot(t, func(dir, name string, read bool) (fileSnapshot, error) {
			if name == PostCommitHook {
				return fileSnapshot{}, errors.New("injected inspection failure")
			}
			return snapshot(dir, name, read)
		})

		statuses, err := store.Status(t.Context())
		if err == nil || !strings.Contains(err.Error(), "injected inspection failure") {
			t.Fatalf("Status() error = %v, want the injected inspection failure", err)
		}
		if statuses != nil {
			t.Fatalf("Status() statuses = %#v, want nil on error", statuses)
		}
	})
}

func replaceInspectionSnapshot(t *testing.T, replacement func(string, string, bool) (fileSnapshot, error)) {
	t.Helper()
	previous := snapshotHookFile
	snapshotHookFile = replacement
	t.Cleanup(func() { snapshotHookFile = previous })
}

// TestStatusReportsPostCommitRoles guards the status view used by
// path-limited Run on Staged: one owned pre-commit wrapper and one owned
// post-commit wrapper with the automatic cleanup role.
func TestStatusReportsPostCommitRoles(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t), true); err != nil {
		t.Fatal(err)
	}

	statuses, err := store.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses = %#v, want exactly two owned hooks", statuses)
	}
	post, ordinary := statuses[0], statuses[1]
	if post.Name != PostCommitHook || post.State != "owned" || !post.Owned || post.Configured || !post.Internal {
		t.Fatalf("post-commit status = %#v", post)
	}
	if ordinary.Name != "pre-commit" || ordinary.State != "owned" || !ordinary.Owned || !ordinary.Configured || ordinary.Internal {
		t.Fatalf("ordinary status = %#v", ordinary)
	}
}
