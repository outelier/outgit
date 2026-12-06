package hooks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompanionInstallStatusUninstallTypedPath(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	binary := testBinary(t)

	status, err := store.InstallCompanion(context.Background(), CompanionPostCommit, binary)
	if err != nil {
		t.Fatal(err)
	}
	if status.Name != string(CompanionPostCommit) || !status.Internal || status.State != "owned" {
		t.Fatalf("install status = %#v", status)
	}
	path := filepath.Join(repo.GitDir, "hooks", "post-commit")
	wrapper, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wrapper), "exec "+shellQuote(filepath.ToSlash(binary))+" -- hooks run --internal post-commit \"$@\"") {
		t.Fatalf("companion wrapper = %q", wrapper)
	}
	status, err = store.CompanionStatus(context.Background(), CompanionPostCommit)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != "owned" || !status.Owned || !status.Internal {
		t.Fatalf("companion status = %#v", status)
	}
	status, err = store.UninstallCompanion(context.Background(), CompanionPostCommit)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != "absent" {
		t.Fatalf("uninstall status = %#v", status)
	}
}

func TestPostCommitIsNotAConfigHookKey(t *testing.T) {
	repo, _ := testRepository(t)
	_, err := (Store{Repo: &repo}).Install(context.Background(), []string{"post-commit"}, testBinary(t))
	if err == nil || !strings.Contains(err.Error(), "hook name") {
		t.Fatalf("Install error = %v, want ordinary-name refusal", err)
	}
}

func TestEmptyOperationsDoNotCreateRegistry(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if statuses, err := store.Install(context.Background(), nil, testBinary(t)); err != nil || statuses != nil {
		t.Fatalf("empty install = %#v, %v", statuses, err)
	}
	if statuses, err := store.Uninstall(context.Background(), nil); err != nil || statuses != nil {
		t.Fatalf("empty uninstall = %#v, %v", statuses, err)
	}
	if _, err := os.Stat(filepath.Join(repo.GitDir, "outgit", "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("registry stat = %v, want absent", err)
	}
}

func TestTypedCompanionReportsForeignHookWithoutRecord(t *testing.T) {
	repo, _ := testRepository(t)
	path := filepath.Join(repo.GitDir, "hooks", string(CompanionPostCommit))
	foreign := []byte("foreign companion\n")
	if err := os.WriteFile(path, foreign, 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := (Store{Repo: &repo}).CompanionStatus(t.Context(), CompanionPostCommit)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != "foreign" || status.Owned || status.Drifted || !status.Internal {
		t.Fatalf("foreign companion status = %#v, want foreign internal companion", status)
	}
}

func TestCompanionStatusStatesAndUnsupportedNames(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	status, err := store.CompanionStatus(t.Context(), CompanionPostCommit)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != "absent" || status.Owned || !status.Internal {
		t.Fatalf("absent companion status = %#v", status)
	}
	if _, err := store.InstallCompanion(t.Context(), Companion("pre-commit"), testBinary(t)); err == nil || !strings.Contains(err.Error(), "unsupported companion") {
		t.Fatalf("unsupported install error = %v", err)
	}
	if _, err := store.UninstallCompanion(t.Context(), Companion("pre-commit")); err == nil || !strings.Contains(err.Error(), "unsupported companion") {
		t.Fatalf("unsupported uninstall error = %v", err)
	}
	if _, err := store.CompanionStatus(t.Context(), Companion("pre-commit")); err == nil || !strings.Contains(err.Error(), "unsupported companion") {
		t.Fatalf("unsupported status error = %v", err)
	}
}

func TestCompanionDriftRefusesUninstallAndPreservesBytes(t *testing.T) {
	repo, _ := testRepository(t)
	store := Store{Repo: &repo}
	if _, err := store.InstallCompanion(t.Context(), CompanionPostCommit, testBinary(t)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo.GitDir, "hooks", string(CompanionPostCommit))
	foreign := []byte("changed companion\n")
	if err := os.WriteFile(path, foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	status, err := store.CompanionStatus(t.Context(), CompanionPostCommit)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != "drifted" || !status.Drifted || status.Owned || !status.Internal {
		t.Fatalf("drifted companion status = %#v", status)
	}
	if _, err := store.UninstallCompanion(t.Context(), CompanionPostCommit); err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatalf("drifted companion uninstall error = %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(foreign) {
		t.Fatalf("drifted companion changed: %q", got)
	}
}

func TestCompanionRegistryRecordIsInternal(t *testing.T) {
	repo, _ := testRepository(t)
	if _, err := (Store{Repo: &repo}).InstallCompanion(t.Context(), CompanionPostCommit, testBinary(t)); err != nil {
		t.Fatal(err)
	}
	registry, err := os.ReadFile(filepath.Join(repo.GitDir, "outgit", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(registry), `"post-commit"`) || !strings.Contains(string(registry), `"internal":true`) {
		t.Fatalf("companion registry = %s", registry)
	}
}
