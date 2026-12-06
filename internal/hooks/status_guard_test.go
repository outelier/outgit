package hooks

import (
	"os"
	"path/filepath"
	"runtime"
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
