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
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t)); err != nil {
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

func TestStatusSurfacesCompanionHookReadFailure(t *testing.T) {
	skipIfPrivilegedReader(t)
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.InstallCompanion(t.Context(), CompanionPostCommit, testBinary(t)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo.GitDir, "hooks", string(CompanionPostCommit))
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

	t.Run("companion", func(t *testing.T) {
		repo, _ := testRepository(t)
		store := Store{Repo: &repo}
		if _, err := store.InstallCompanion(t.Context(), CompanionPostCommit, testBinary(t)); err != nil {
			t.Fatal(err)
		}
		replaceInspectionSnapshot(t, func(dir, name string, read bool) (fileSnapshot, error) {
			if name == string(CompanionPostCommit) {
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

// TestStatusReportsDualOwnedHooksWithInternalCompanion guards the status view
// used by path-limited Run on Staged: an owned ordinary hook and the owned
// internal companion are reported together with the right Internal flags.
func TestStatusReportsDualOwnedHooksWithInternalCompanion(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.Install(t.Context(), []string{"pre-commit"}, testBinary(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InstallCompanion(t.Context(), CompanionPostCommit, testBinary(t)); err != nil {
		t.Fatal(err)
	}

	statuses, err := store.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses = %#v, want exactly two owned hooks", statuses)
	}
	companion, ordinary := statuses[0], statuses[1]
	if companion.Name != string(CompanionPostCommit) || companion.State != "owned" || !companion.Owned || !companion.Internal {
		t.Fatalf("companion status = %#v", companion)
	}
	if ordinary.Name != "pre-commit" || ordinary.State != "owned" || !ordinary.Owned || ordinary.Internal {
		t.Fatalf("ordinary status = %#v", ordinary)
	}
}
