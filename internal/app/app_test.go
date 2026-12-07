package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/hooks"
	"github.com/outelier/outgit/internal/testgit"
)

func TestNewIdentifiesOutgit(t *testing.T) {
	a := New("1.2.3")
	if a.Name() != "outgit" || a.Version() != "1.2.3" || a.ConfigStem() != "outgit" {
		t.Fatalf("app identity = %q %q %q", a.Name(), a.Version(), a.ConfigStem())
	}
	if len(a.StarterConfig()) == 0 || !bytes.Contains(a.StarterConfig(), []byte("#")) {
		t.Fatalf("starter is not commented: %q", a.StarterConfig())
	}
}

func TestRunRejectsUnknownProductCommand(t *testing.T) {
	err := New("devel").Run(context.Background(), cli.Invocation{Args: []string{"unknown"}})
	var usage *cli.UsageError
	if !errors.As(err, &usage) {
		t.Fatalf("error = %T %v, want *cli.UsageError", err, err)
	}
}

func TestHooksRejectsMissingArgumentsAndUnknownCommand(t *testing.T) {
	for _, args := range [][]string{{}, {"hooks"}, {"hooks", "unknown"}} {
		err := New("devel").Run(context.Background(), cli.Invocation{Args: args})
		var usage *cli.UsageError
		if !errors.As(err, &usage) {
			t.Fatalf("args %q error = %T %v, want *cli.UsageError", args, err, err)
		}
	}
}

func TestHooksPostCommitRequiresRepository(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"--cwd", dir, "hooks", "install", "post-commit"}, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	if code != cli.ExitError {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitError, errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestHooksStatusDryRunIsUnsupportedBeforeRepositoryLookup(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"--cwd", dir, "--dry-run", "hooks", "status"}, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	if code != cli.ExitUsage {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitUsage, errOut.String())
	}
}

func TestHooksStatusNoRepositoryIsOperationalFailure(t *testing.T) {
	dir := t.TempDir()
	result := runCLI(t, dir, "", "hooks", "status")
	if result.code != cli.ExitError {
		t.Fatalf("status exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
	}
}

func TestHooksStatusJSONUsesExactEmptyEnvelope(t *testing.T) {
	dir := initRepository(t)
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"--cwd", dir, "--json", "hooks", "status"}, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitOK, errOut.String())
	}
	if out.String() != "{\"schema_version\":1,\"hooks\":[]}\n" {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestHooksLifecycleJSONIsSortedAndExact(t *testing.T) {
	dir, configPath := configuredRepository(t)
	install := runCLI(t, dir, configPath, "--json", "hooks", "install", "pre-push", "pre-commit")
	if install.code != cli.ExitOK {
		t.Fatalf("install exit = %d, stderr=%q", install.code, install.err)
	}
	if install.out != "{\"schema_version\":1,\"hooks\":[{\"name\":\"pre-commit\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false},{\"name\":\"pre-push\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false}]}\n" {
		t.Fatalf("install JSON = %q", install.out)
	}
	status := runCLI(t, dir, "", "--json", "hooks", "status")
	if status.code != cli.ExitOK || status.out != install.out {
		t.Fatalf("status = %d %q, want %d %q", status.code, status.out, cli.ExitOK, install.out)
	}
	uninstall := runCLI(t, dir, configPath, "--json", "hooks", "uninstall", "pre-push", "pre-commit")
	if uninstall.code != cli.ExitOK {
		t.Fatalf("uninstall exit = %d, stderr=%q", uninstall.code, uninstall.err)
	}
	if uninstall.out != "{\"schema_version\":1,\"hooks\":[{\"name\":\"pre-commit\",\"state\":\"absent\",\"owned\":false,\"drifted\":false,\"configured\":false,\"internal\":false},{\"name\":\"pre-push\",\"state\":\"absent\",\"owned\":false,\"drifted\":false,\"configured\":false,\"internal\":false}]}\n" {
		t.Fatalf("uninstall JSON = %q", uninstall.out)
	}
}

func TestHooksPostCommitUsesOrdinaryCLIPath(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  post-commit: [[tool]]\n")
	install := runCLI(t, dir, configPath, "--json", "hooks", "install", "post-commit")
	if install.code != cli.ExitOK || !strings.Contains(install.out, `"name":"post-commit"`) {
		t.Fatalf("post-commit install = %d %q (%s)", install.code, install.out, install.err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "post-commit")); err != nil {
		t.Fatal(err)
	}
	status := runCLI(t, dir, "", "--json", "hooks", "status")
	if status.code != cli.ExitOK || status.out != install.out {
		t.Fatalf("status missed the installed post-commit = %d %q (%s)", status.code, status.out, status.err)
	}

	uninstall := runCLI(t, dir, configPath, "--json", "hooks", "uninstall", "post-commit")
	if uninstall.code != cli.ExitOK || !strings.Contains(uninstall.out, `"state":"absent"`) {
		t.Fatalf("post-commit uninstall = %d %q (%s)", uninstall.code, uninstall.out, uninstall.err)
	}
}

func TestHooksStatusRejectsExtraArguments(t *testing.T) {
	dir := t.TempDir()
	result := runCLI(t, dir, "", "hooks", "status", "--companion", "post-commit")
	if result.code != cli.ExitUsage {
		t.Fatalf("status companion flag exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
}

func TestHooksMutationNoRepositoryIsOperationalFailure(t *testing.T) {
	dir := t.TempDir()
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")
	for _, args := range [][]string{
		{"--dry-run", "hooks", "install", "pre-commit"},
		{"hooks", "install", "pre-commit"},
	} {
		result := runCLI(t, dir, configPath, args...)
		if result.code != cli.ExitError {
			t.Fatalf("args %q exit = %d, want %d (%s)", args, result.code, cli.ExitError, result.err)
		}
	}
}

func TestDryRunOutputModesInProcess(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks: {}\n")
	var jsonOut, jsonErr bytes.Buffer
	jsonCode := cli.Run(context.Background(), []string{"--cwd", dir, "--config", configPath, "--dry-run", "--json", "hooks", "install"}, cli.Streams{Out: &jsonOut, Err: &jsonErr}, New("devel"))
	if jsonCode != cli.ExitOK || jsonOut.String() != "{\"schema_version\":1,\"action\":\"install\",\"hooks\":[],\"dry_run\":true}\n" {
		t.Fatalf("JSON dry-run = %d out=%q err=%q", jsonCode, jsonOut.String(), jsonErr.String())
	}
	var quietOut, quietErr bytes.Buffer
	quietCode := cli.Run(context.Background(), []string{"--cwd", dir, "--config", configPath, "--quiet", "--dry-run", "hooks", "install"}, cli.Streams{Out: &quietOut, Err: &quietErr}, New("devel"))
	if quietCode != cli.ExitOK || quietOut.Len() != 0 || quietErr.Len() != 0 {
		t.Fatalf("quiet dry-run = %d out=%q err=%q", quietCode, quietOut.String(), quietErr.String())
	}
}

func TestHooksEmptyMutationJSONUsesEmptyArray(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks: {}\n")
	result := runCLI(t, dir, configPath, "--json", "hooks", "install")
	want := "{\"schema_version\":1,\"hooks\":[]}\n"
	if result.code != cli.ExitOK || result.out != want {
		t.Fatalf("empty install = %d %q (%s), want %q", result.code, result.out, result.err, want)
	}
}

func TestRealCLITextAndQuietOutput(t *testing.T) {
	dir, configPath := configuredRepository(t)
	text := runRealCLI(t, dir, configPath, "hooks", "install", "pre-commit")
	if text.code != cli.ExitOK || text.out != "" || text.err != "pre-commit: owned\n" {
		t.Fatalf("text install = %d out=%q err=%q", text.code, text.out, text.err)
	}
	quiet := runRealCLI(t, dir, configPath, "--quiet", "hooks", "status")
	if quiet.code != cli.ExitOK || quiet.out != "" || quiet.err != "" {
		t.Fatalf("quiet status = %d out=%q err=%q", quiet.code, quiet.out, quiet.err)
	}
}

func TestRealCLIDryRunEmptyJSONUsesEmptyArray(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks: {}\n")
	result := runRealCLI(t, dir, configPath, "--dry-run", "--json", "hooks", "install")
	if result.code != cli.ExitOK || result.out != "{\"schema_version\":1,\"action\":\"install\",\"hooks\":[],\"dry_run\":true}\n" {
		t.Fatalf("dry-run empty JSON = %d %q (%s)", result.code, result.out, result.err)
	}
	quiet := runRealCLI(t, dir, configPath, "--quiet", "--dry-run", "hooks", "install")
	if quiet.code != cli.ExitOK || quiet.out != "" || quiet.err != "" {
		t.Fatalf("quiet dry-run = %d out=%q err=%q", quiet.code, quiet.out, quiet.err)
	}
}

func TestHooksStatusStoreFailureIsOperational(t *testing.T) {
	dir := initRepository(t)
	if err := os.MkdirAll(filepath.Join(dir, ".git", "outgit"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "outgit", "hooks.json"), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := New("devel").Run(context.Background(), cli.Invocation{CWD: dir, Args: []string{"hooks", "status"}})
	if err == nil {
		t.Fatal("status unexpectedly succeeded with an invalid registry")
	}
	t.Logf("status failure: %v", err)
}

func TestRealCLIStatusJSONAndOperationalExit(t *testing.T) {
	dir, configPath := configuredRepository(t)
	install := runRealCLI(t, dir, configPath, "--json", "hooks", "install", "pre-push", "pre-commit")
	if install.code != cli.ExitOK {
		t.Fatalf("real install exit = %d, stderr=%q", install.code, install.err)
	}
	status := runRealCLI(t, dir, "", "--json", "hooks", "status")
	want := "{\"schema_version\":1,\"hooks\":[{\"name\":\"pre-commit\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false},{\"name\":\"pre-push\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false}]}\n"
	if status.code != cli.ExitOK || status.out != want {
		t.Fatalf("real status = %d %q (%s), want %q", status.code, status.out, status.err, want)
	}
	hookPath := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hookPath, []byte("modified\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	drift := runRealCLI(t, dir, configPath, "hooks", "uninstall", "pre-commit")
	if drift.code != cli.ExitError {
		t.Fatalf("real drift exit = %d, want %d (%s)", drift.code, cli.ExitError, drift.err)
	}
}

func TestRealCLIContentionExit(t *testing.T) {
	dir := initRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(filepath.Join(repo.GitDir, "outgit", "hooks.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	result := runRealCLI(t, dir, "", "hooks", "status")
	if result.code != cli.ExitRecovery {
		t.Fatalf("real contention exit = %d, want %d (%s)", result.code, cli.ExitRecovery, result.err)
	}
}

func TestHooksMutationSurfacesExecutableFailure(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  post-commit: [[tool]]\n")
	a := New("devel").(*App)
	a.executable = func() (string, error) { return "", errors.New("executable unavailable") }
	err := a.Run(context.Background(), cli.Invocation{CWD: dir, ConfigPath: configPath, Args: []string{"hooks", "install", "post-commit"}})
	if err == nil || !strings.Contains(err.Error(), "executable unavailable") {
		t.Fatalf("error = %v, want executable failure", err)
	}
}

func TestHooksPostCommitMutationFailuresAreOperational(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  post-commit: [[tool]]\n")
	missing := runCLI(t, dir, configPath, "hooks", "uninstall", "post-commit")
	if missing.code != cli.ExitError {
		t.Fatalf("missing post-commit exit = %d, want %d (%s)", missing.code, cli.ExitError, missing.err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "hooks", "post-commit"), []byte("foreign\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := runCLI(t, dir, configPath, "hooks", "install", "post-commit")
	if foreign.code != cli.ExitError {
		t.Fatalf("foreign post-commit exit = %d, want %d (%s)", foreign.code, cli.ExitError, foreign.err)
	}
}

func TestWriteStatusesSurfacesStreamFailure(t *testing.T) {
	failure := errors.New("stream failed")
	for _, inv := range []cli.Invocation{
		{JSON: true, Streams: cli.Streams{Out: failingWriter{err: failure}}},
		{Streams: cli.Streams{Err: failingWriter{err: failure}}},
	} {
		if err := writeStatuses(inv, []hooks.Status{{Name: "pre-commit", State: "owned"}}); !errors.Is(err, failure) {
			t.Fatalf("writeStatuses error = %v, want %v", err, failure)
		}
	}
	if err := writeDryRun(cli.Invocation{JSON: true, Streams: cli.Streams{Out: failingWriter{err: failure}}}, "install", nil); !errors.Is(err, failure) {
		t.Fatalf("writeDryRun JSON error = %v, want %v", err, failure)
	}
	if err := writeDryRun(cli.Invocation{Streams: cli.Streams{Out: failingWriter{err: failure}}}, "install", []string{"pre-commit"}); !errors.Is(err, failure) {
		t.Fatalf("writeDryRun text error = %v, want %v", err, failure)
	}
}

func TestHooksStatusFiltersUnrelatedHooksWithoutConfig(t *testing.T) {
	dir, configPath := configuredRepository(t)
	if result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit"); result.code != cli.ExitOK {
		t.Fatalf("install = %d (%s)", result.code, result.err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "hooks", "not-a-git-hook"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	status := runCLI(t, dir, "", "--json", "hooks", "status")
	want := "{\"schema_version\":1,\"hooks\":[{\"name\":\"pre-commit\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false}]}\n"
	if status.code != cli.ExitOK || status.out != want {
		t.Fatalf("status = %d %q (%s), want %q", status.code, status.out, status.err, want)
	}
}

func TestHooksMapsForeignAndDriftToOperationalExit(t *testing.T) {
	dir, configPath := configuredRepository(t)
	hookPath := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nforeign\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
	if foreign.code != cli.ExitError {
		t.Fatalf("foreign exit = %d, want %d (%s)", foreign.code, cli.ExitError, foreign.err)
	}
	if err := os.Remove(hookPath); err != nil {
		t.Fatal(err)
	}
	if result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit"); result.code != cli.ExitOK {
		t.Fatalf("install after foreign removal = %d (%s)", result.code, result.err)
	}
	if err := os.WriteFile(hookPath, []byte("modified\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	drift := runCLI(t, dir, configPath, "hooks", "uninstall", "pre-commit")
	if drift.code != cli.ExitError {
		t.Fatalf("drift exit = %d, want %d (%s)", drift.code, cli.ExitError, drift.err)
	}
}

func TestHooksMapsConfigAndMissingKeyToUsage(t *testing.T) {
	dir := initRepository(t)
	missing := runCLI(t, dir, filepath.Join(dir, "missing.yaml"), "hooks", "install", "pre-commit")
	if missing.code != cli.ExitUsage || strings.Contains(missing.err, "open ") {
		t.Fatalf("missing config = %d %q", missing.code, missing.err)
	}
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-push: [[tool]]\n")
	unknown := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
	if unknown.code != cli.ExitUsage {
		t.Fatalf("missing configured key = %d, want %d (%s)", unknown.code, cli.ExitUsage, unknown.err)
	}
}

func TestHooksHeldLeaseIsRecoveryForStatusAndDryRunDoesNotProbe(t *testing.T) {
	dir, configPath := configuredRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(filepath.Join(repo.GitDir, "outgit", "hooks.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	status := runCLI(t, dir, "", "hooks", "status")
	if status.code != cli.ExitRecovery {
		t.Fatalf("held status exit = %d, want %d (%s)", status.code, cli.ExitRecovery, status.err)
	}
	dryRun := runCLI(t, dir, configPath, "--dry-run", "hooks", "install", "pre-commit")
	if dryRun.code != cli.ExitOK {
		t.Fatalf("held dry-run exit = %d, want %d (%s)", dryRun.code, cli.ExitOK, dryRun.err)
	}
}

func TestHooksInstallDryRunDoesNotWriteAndReportsSortedNames(t *testing.T) {
	dir := initRepository(t)
	configPath := writeStarter(t, dir)
	if err := os.WriteFile(configPath, []byte("version: 1\nhooks:\n  pre-commit: [[tool]]\n  pre-push: [[tool]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"--cwd", dir, "--config", configPath, "--dry-run", "hooks", "install", "pre-push", "pre-commit", "pre-push"}, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitOK, errOut.String())
	}
	if got := out.String(); got != "dry-run: install hooks: pre-commit, pre-push (does not inspect or claim file ownership)\n" {
		t.Fatalf("stdout = %q", got)
	}
	if after := snapshot(t, dir); !bytes.Equal(before, after) {
		t.Fatal("dry-run mutated repository or configuration")
	}
}

func TestValidateConfigDecodesAlreadyResolvedSection(t *testing.T) {
	if err := New("devel").ValidateConfig([]byte("version: 1\n"), t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func nestedConfigRepository(t *testing.T) (string, string) {
	t.Helper()
	root := initRepository(t)
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "shared"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := writeConfigAt(t, filepath.Join(root, "sub", "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [\"**/*\"]\n      cwd: shared\n      commands: [[tool]]\nhooks:\n  pre-commit: [[true]]\n")
	return root, path
}

func TestValidateConfigUsesGitRootInsideRepository(t *testing.T) {
	root, _ := nestedConfigRepository(t)
	section := []byte("version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [\"**/*\"]\n      cwd: shared\n      commands: [[tool]]\n")
	if err := New("devel").ValidateConfig(section, filepath.Join(root, "sub")); err != nil {
		t.Fatalf("nested config validate = %v", err)
	}
	standalone := t.TempDir()
	if err := New("devel").ValidateConfig([]byte("version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [\"**/*\"]\n      cwd: shared\n      commands: [[tool]]\n"), standalone); err != nil {
		t.Fatalf("standalone config validate = %v", err)
	}
}

func TestNestedDoctorAndHookCommandsUseGitRootConfig(t *testing.T) {
	root, _ := nestedConfigRepository(t)
	sub := filepath.Join(root, "sub")
	doctor := runCLI(t, sub, "", "--json", "doctor")
	if doctor.code != cli.ExitOK || !strings.Contains(doctor.out, `"name":"config","status":"pass"`) {
		t.Fatalf("nested doctor = %d %q %q", doctor.code, doctor.out, doctor.err)
	}
	dryRun := runCLI(t, sub, "", "--dry-run", "hooks", "install")
	if dryRun.code != cli.ExitOK {
		t.Fatalf("nested hook dry-run = %d %q", dryRun.code, dryRun.err)
	}
	hookRun := runCLI(t, sub, "", "hooks", "run", "pre-commit")
	if hookRun.code != cli.ExitOK {
		t.Fatalf("nested hook run = %d %q", hookRun.code, hookRun.err)
	}
}

func TestDoctorNoRepository(t *testing.T) {
	report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Checks) != 1 || report.Checks[0].Status != "fail" || report.Checks[0].Name != "git" {
		t.Fatalf("report = %#v", report)
	}
}

func TestDoctorMissingConfig(t *testing.T) {
	dir := initRepository(t)
	report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	if check := checkNamed(t, report, "config"); check.Status != "fail" || check.Detail != "configuration unavailable" {
		t.Fatalf("config check = %#v", check)
	}
	if check := checkNamed(t, report, "hooks"); check.Status != "pass" {
		t.Fatalf("hooks check = %#v", check)
	}
}

func TestDoctorHookPortalsAreReadOnly(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*testing.T, string)
		status    string
		detail    string
	}{
		{
			name: "missing hooks directory",
			configure: func(t *testing.T, dir string) {
				runGit(t, dir, "config", "core.hooksPath", "missing-hooks")
			},
			status: "pass",
		},
		{
			name: "regular file as hooks path",
			configure: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "hooks-file"), []byte("fixture"), 0o644); err != nil {
					t.Fatal(err)
				}
				runGit(t, dir, "config", "core.hooksPath", "hooks-file")
			},
			status: "fail",
			detail: "hooks path is not a directory",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := initRepository(t)
			writeStarter(t, dir)
			tc.configure(t, dir)
			before := snapshot(t, dir)

			report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: dir})
			if err != nil {
				t.Fatal(err)
			}
			check := checkNamed(t, report, "hooks")
			if check.Status != tc.status || check.Detail != tc.detail {
				t.Fatalf("hooks check = %#v", check)
			}
			if after := snapshot(t, dir); !bytes.Equal(before, after) {
				t.Fatal("doctor mutated fixture")
			}
		})
	}
}

func TestDoctorHookQueryFailureUsesSafeDiagnostic(t *testing.T) {
	dir := initRepository(t)
	writeStarter(t, dir)
	a := New("devel").(*App)
	a.hooksPath = func(context.Context, gitx.Repository) ([]byte, error) {
		return nil, errors.New("secret hook query failure")
	}

	report, err := a.Doctor(context.Background(), cli.Invocation{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	check := checkNamed(t, report, "hooks")
	if check.Status != "fail" || check.Detail != "hooks path unavailable" || strings.Contains(check.Detail, "secret") {
		t.Fatalf("hooks check = %#v", check)
	}
}

func TestDoctorIsReadOnlyAndFindsEffectiveHooks(t *testing.T) {
	dir := initRepository(t)
	configPath := writeStarter(t, dir)
	before := snapshot(t, dir)

	report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: dir, ConfigPath: configPath})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Checks) != 3 {
		t.Fatalf("checks = %d, want 3", len(report.Checks))
	}
	for _, check := range report.Checks {
		if check.Status != "pass" {
			t.Errorf("%s = %s (%s)", check.Name, check.Status, check.Detail)
		}
		if strings.Contains(check.Detail, "version:") || strings.Contains(check.Detail, "GIT_") {
			t.Errorf("check detail may expose config data: %q", check.Detail)
		}
	}
	if after := snapshot(t, dir); !bytes.Equal(before, after) {
		t.Fatal("doctor mutated repository or configuration")
	}
}

func initRepository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := testgit.Init(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func configuredRepository(t *testing.T) (string, string) {
	dir := initRepository(t)
	return dir, writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n  pre-push: [[tool]]\n")
}

func writeConfig(t *testing.T, dir, contents string) string {
	t.Helper()
	path := filepath.Join(dir, "outgit.yaml")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAppSubprocess(t *testing.T) {
	if os.Getenv("OUTGIT_APP_HELPER") != "1" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("OUTGIT_APP_ARGS")), &args); err != nil {
		os.Exit(cli.ExitUsage)
	}
	os.Exit(cli.Run(context.Background(), args, cli.Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}, New("devel")))
}

func runRealCLI(t *testing.T, dir, configPath string, args ...string) struct {
	code int
	out  string
	err  string
} {
	t.Helper()
	argv := []string{"--cwd", dir}
	if configPath != "" {
		argv = append(argv, "--config", configPath)
	}
	argv = append(argv, args...)
	encoded, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestAppSubprocess")
	cmd.Env = append(os.Environ(), "OUTGIT_APP_HELPER=1", "OUTGIT_APP_ARGS="+string(encoded))
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return struct {
		code int
		out  string
		err  string
	}{code, out.String(), errOut.String()}
}

func runCLI(t *testing.T, dir, configPath string, args ...string) struct {
	code int
	out  string
	err  string
} {
	t.Helper()
	argv := []string{"--cwd", dir}
	if configPath != "" {
		argv = append(argv, "--config", configPath)
	}
	argv = append(argv, args...)
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), argv, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	return struct {
		code int
		out  string
		err  string
	}{code, out.String(), errOut.String()}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func writeStarter(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "outgit.yaml")
	if err := os.WriteFile(path, config.Starter(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	argv := append([]string{"-C", dir}, args...)
	if output, err := exec.Command("git", argv...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func checkNamed(t *testing.T, report cli.Report, name string) cli.Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("missing %s check in %#v", name, report)
	return cli.Check{}
}

func snapshot(t *testing.T, dir string) []byte {
	t.Helper()
	var result bytes.Buffer
	for _, path := range []string{
		filepath.Join(dir, "outgit.yaml"),
		filepath.Join(dir, ".git", "HEAD"),
		filepath.Join(dir, ".git", "config"),
		filepath.Join(dir, ".git", "index"),
	} {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			result.WriteString("<missing>\x00")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		result.Write(data)
		result.WriteByte(0)
	}
	return result.Bytes()
}

func snapshotRepository(t *testing.T, dir string) []byte {
	t.Helper()
	var result bytes.Buffer
	result.Write(snapshot(t, dir))
	for _, tree := range []string{filepath.Join(dir, ".git", "refs"), filepath.Join(dir, ".git", "hooks"), filepath.Join(dir, ".git", "outgit")} {
		err := filepath.WalkDir(tree, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return walkErr
			}
			relative, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			result.WriteString(relative)
			result.WriteByte(0)
			if entry.IsDir() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			result.Write(data)
			result.WriteByte(0)
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return result.Bytes()
}

func writeConfigAt(t *testing.T, path, contents string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func repositoryRoot(t *testing.T, dir string) string {
	t.Helper()
	repository, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return repository.Root
}

func writeRepoFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

const cleanupHooksConfig = `version: 1
hooks:
  pre-commit:
    - [outgit, run-on-staged]
  post-commit:
    - [tool]
run-on-staged:
  tasks:
    - name: format
      include: ["*.txt"]
      commands: [[tool]]
`

type hookStatusRow struct {
	Name       string `json:"name"`
	State      string `json:"state"`
	Owned      bool   `json:"owned"`
	Drifted    bool   `json:"drifted"`
	Configured bool   `json:"configured"`
	Internal   bool   `json:"internal"`
}

func decodeHookStatuses(t *testing.T, payload string) []hookStatusRow {
	t.Helper()
	var envelope struct {
		SchemaVersion int             `json:"schema_version"`
		Hooks         []hookStatusRow `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		t.Fatalf("decode status %q: %v", payload, err)
	}
	if envelope.SchemaVersion != 1 {
		t.Fatalf("schema version = %d", envelope.SchemaVersion)
	}
	return envelope.Hooks
}

func hookStatus(t *testing.T, dir, configPath string) []hookStatusRow {
	t.Helper()
	result := runCLI(t, dir, configPath, "--json", "hooks", "status")
	if result.code != cli.ExitOK {
		t.Fatalf("status exit = %d (%s)", result.code, result.err)
	}
	return decodeHookStatuses(t, result.out)
}

func statusFor(rows []hookStatusRow, name string) (hookStatusRow, int) {
	count := 0
	var found hookStatusRow
	for _, row := range rows {
		if row.Name == name {
			found = row
			count++
		}
	}
	return found, count
}

func readFileIfExists(t *testing.T, path string) ([]byte, bool, os.FileInfo) {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return data, true, info
}

func assertUnchanged(t *testing.T, path string, want []byte, wantPresent bool) {
	t.Helper()
	got, present, _ := readFileIfExists(t, path)
	if present != wantPresent {
		t.Fatalf("%s presence = %v, want %v", path, present, wantPresent)
	}
	if wantPresent && !bytes.Equal(got, want) {
		t.Fatalf("%s bytes = %q, want %q", path, got, want)
	}
}

func installPreCommit(t *testing.T, dir, configPath string) {
	t.Helper()
	result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
	if result.code != cli.ExitOK {
		t.Fatalf("install pre-commit exit = %d (%s)", result.code, result.err)
	}
}

func TestHookInstallBatchPreservesForeignPostCommit(t *testing.T) {
	t.Run("foreign post-commit", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		hooksDir := filepath.Join(dir, ".git", "hooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		foreignPath := filepath.Join(hooksDir, "post-commit")
		foreign := []byte("#!/bin/sh\nforeign post-commit\n")
		if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
			t.Fatal(err)
		}
		indexPath := filepath.Join(dir, ".git", "index")
		indexBefore, indexPresent, indexInfo := readFileIfExists(t, indexPath)
		registryPath := filepath.Join(dir, ".git", "outgit", "hooks.json")

		result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
		if result.code != cli.ExitError {
			t.Fatalf("install exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
		}
		assertUnchanged(t, foreignPath, foreign, true)
		assertUnchanged(t, filepath.Join(hooksDir, "pre-commit"), nil, false)
		assertUnchanged(t, registryPath, nil, false)
		indexAfter, indexAfterPresent, indexAfterInfo := readFileIfExists(t, indexPath)
		if indexPresent != indexAfterPresent || !bytes.Equal(indexBefore, indexAfter) {
			t.Fatal("hook install changed the Git index")
		}
		if indexPresent && !os.SameFile(indexInfo, indexAfterInfo) {
			t.Fatal("hook install replaced the Git index")
		}
	})

	t.Run("drifted owned post-commit", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("install post-commit exit = %d (%s)", result.code, result.err)
		}
		hooksDir := filepath.Join(dir, ".git", "hooks")
		postPath := filepath.Join(hooksDir, "post-commit")
		drifted := []byte("#!/bin/sh\nedited by hand\n")
		if err := os.WriteFile(postPath, drifted, 0o755); err != nil {
			t.Fatal(err)
		}
		registryPath := filepath.Join(dir, ".git", "outgit", "hooks.json")
		registryBefore, _, _ := readFileIfExists(t, registryPath)

		result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
		if result.code != cli.ExitError {
			t.Fatalf("install exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
		}
		assertUnchanged(t, postPath, drifted, true)
		assertUnchanged(t, filepath.Join(hooksDir, "pre-commit"), nil, false)
		assertUnchanged(t, registryPath, registryBefore, true)
	})
}

func TestPostCommitHookRoles(t *testing.T) {
	t.Run("cleanup then configured commands", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)

		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		wrapperAfterCleanup, present, _ := readFileIfExists(t, postPath)
		if !present {
			t.Fatal("pre-commit install did not add the cleanup wrapper")
		}
		rows := hookStatus(t, dir, "")
		if len(rows) != 2 {
			t.Fatalf("status rows = %#v, want exactly pre-commit and post-commit", rows)
		}
		post, count := statusFor(rows, "post-commit")
		if count != 1 || post.State != "owned" || !post.Owned || post.Configured || !post.Internal {
			t.Fatalf("cleanup post-commit = %#v", post)
		}
		pre, count := statusFor(rows, "pre-commit")
		if count != 1 || !pre.Owned || !pre.Configured || pre.Internal {
			t.Fatalf("pre-commit = %#v", pre)
		}

		registryPath := filepath.Join(dir, ".git", "outgit", "hooks.json")
		registryBefore := mustRead(t, registryPath)

		if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("install post-commit exit = %d (%s)", result.code, result.err)
		}
		wrapperAfterInstall, _, _ := readFileIfExists(t, postPath)
		if !bytes.Equal(wrapperAfterCleanup, wrapperAfterInstall) {
			t.Fatal("enabling configured commands rewrote the post-commit wrapper")
		}
		var before, after struct {
			Hooks map[string]struct {
				SHA256      string `json:"sha256"`
				InstalledAt string `json:"installed_at"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(registryBefore, &before); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(mustRead(t, registryPath), &after); err != nil {
			t.Fatal(err)
		}
		if before.Hooks["post-commit"].InstalledAt != after.Hooks["post-commit"].InstalledAt || before.Hooks["post-commit"].SHA256 != after.Hooks["post-commit"].SHA256 {
			t.Fatal("enabling configured commands changed install identity")
		}
		post, _ = statusFor(hookStatus(t, dir, ""), "post-commit")
		if !post.Owned || !post.Configured || !post.Internal {
			t.Fatalf("configured cleanup post-commit = %#v", post)
		}

		if result := runCLI(t, dir, configPath, "hooks", "uninstall", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("uninstall post-commit exit = %d (%s)", result.code, result.err)
		}
		post, _ = statusFor(hookStatus(t, dir, ""), "post-commit")
		if !post.Owned || post.Configured || !post.Internal {
			t.Fatalf("cleanup-only post-commit = %#v", post)
		}
		assertUnchanged(t, postPath, wrapperAfterCleanup, true)
	})

	t.Run("configured then cleanup", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("install post-commit exit = %d (%s)", result.code, result.err)
		}
		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		before, _, _ := readFileIfExists(t, postPath)
		installPreCommit(t, dir, configPath)

		post, _ := statusFor(hookStatus(t, dir, ""), "post-commit")
		if !post.Owned || !post.Configured || !post.Internal {
			t.Fatalf("post-commit after pre-commit install = %#v", post)
		}
		assertUnchanged(t, postPath, before, true)

		if result := runCLI(t, dir, configPath, "hooks", "uninstall", "pre-commit"); result.code != cli.ExitOK {
			t.Fatalf("uninstall pre-commit exit = %d (%s)", result.code, result.err)
		}
		post, _ = statusFor(hookStatus(t, dir, ""), "post-commit")
		if !post.Owned || !post.Configured || post.Internal {
			t.Fatalf("post-commit after pre-commit uninstall = %#v", post)
		}
		assertUnchanged(t, postPath, before, true)
	})

	t.Run("reinstalling pre-commit without the run-on-staged command drops cleanup", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		if _, present, _ := readFileIfExists(t, filepath.Join(dir, ".git", "hooks", "post-commit")); !present {
			t.Fatal("cleanup wrapper was not installed")
		}

		writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")
		installPreCommit(t, dir, configPath)
		assertUnchanged(t, filepath.Join(dir, ".git", "hooks", "post-commit"), nil, false)
		rows := hookStatus(t, dir, "")
		if len(rows) != 1 || rows[0].Name != "pre-commit" {
			t.Fatalf("status after cleanup removal = %#v", rows)
		}
	})

	t.Run("plain pre-commit installs no cleanup role", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")
		installPreCommit(t, dir, configPath)
		assertUnchanged(t, filepath.Join(dir, ".git", "hooks", "post-commit"), nil, false)
		rows := hookStatus(t, dir, "")
		if len(rows) != 1 || rows[0].Name != "pre-commit" || rows[0].Internal {
			t.Fatalf("plain pre-commit status = %#v", rows)
		}
	})

	t.Run("dry run reports the automatic cleanup target", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		result := runCLI(t, dir, configPath, "--dry-run", "--json", "hooks", "install", "pre-commit")
		if result.code != cli.ExitOK {
			t.Fatalf("dry run exit = %d (%s)", result.code, result.err)
		}
		var payload struct {
			Hooks []string `json:"hooks"`
		}
		if err := json.Unmarshal([]byte(result.out), &payload); err != nil {
			t.Fatal(err)
		}
		if strings.Join(payload.Hooks, ",") != "post-commit,pre-commit" {
			t.Fatalf("dry-run hooks = %#v", payload.Hooks)
		}
		assertUnchanged(t, filepath.Join(dir, ".git", "hooks", "pre-commit"), nil, false)
		assertUnchanged(t, filepath.Join(dir, ".git", "hooks", "post-commit"), nil, false)
	})

	t.Run("repeated and duplicate install is idempotent", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		result := runCLI(t, dir, configPath, "hooks", "install", "post-commit", "pre-commit", "post-commit")
		if result.code != cli.ExitOK {
			t.Fatalf("install exit = %d (%s)", result.code, result.err)
		}
		rows := hookStatus(t, dir, "")
		if len(rows) != 2 {
			t.Fatalf("status rows = %#v", rows)
		}
		_, count := statusFor(rows, "post-commit")
		if count != 1 {
			t.Fatalf("post-commit rows = %d", count)
		}
		if !sort.SliceIsSorted(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name }) {
			t.Fatalf("status rows are not sorted: %#v", rows)
		}
		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		before, _, _ := readFileIfExists(t, postPath)
		if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("repeat install exit = %d (%s)", result.code, result.err)
		}
		assertUnchanged(t, postPath, before, true)
	})

	t.Run("uninstall without usable YAML", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		if err := os.Remove(configPath); err != nil {
			t.Fatal(err)
		}
		if result := runCLI(t, dir, "", "hooks", "uninstall"); result.code != cli.ExitOK {
			t.Fatalf("no-name uninstall without YAML exit = %d (%s)", result.code, result.err)
		}
		rows := hookStatus(t, dir, "")
		if len(rows) != 0 {
			t.Fatalf("status after uninstall = %#v", rows)
		}

		dir = initRepository(t)
		configPath = writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		writeConfig(t, dir, "version: [\ninvalid\n")
		if result := runCLI(t, dir, configPath, "hooks", "uninstall", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("uninstall post-commit with invalid YAML exit = %d (%s)", result.code, result.err)
		}
	})

	t.Run("no-name uninstall never removes a foreign file", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		foreignPath := filepath.Join(dir, ".git", "hooks", "pre-push")
		foreign := []byte("#!/bin/sh\nforeign\n")
		if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
			t.Fatal(err)
		}
		if result := runCLI(t, dir, "", "hooks", "uninstall"); result.code != cli.ExitOK {
			t.Fatalf("no-name uninstall exit = %d (%s)", result.code, result.err)
		}
		assertUnchanged(t, foreignPath, foreign, true)
	})
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// snapshotTree records every path's mode and regular-file bytes so a preview
// can be proven not to create, remove, or rewrite repository metadata. Paths in
// sealed hold a live exclusive lease, whose byte-range lock denies reads on
// Windows, so only their mode and size are recorded; the caller checks their
// identity while sealed and their exact bytes once the lease is released.
func snapshotTree(t *testing.T, root string, sealed map[string]bool) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		record := info.Mode().String()
		if info.Mode().IsRegular() {
			if sealed[rel] {
				result[rel] = record + ":" + strconv.FormatInt(info.Size(), 10)
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			record += ":" + string(data)
		}
		result[rel] = record
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestUninstallDryRunDoesNotTouchRegistryMetadata(t *testing.T) {
	t.Run("fresh repository", func(t *testing.T) {
		dir := initRepository(t)
		before := snapshotTree(t, dir, nil)
		result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall")
		if result.code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
		}
		want := "{\"schema_version\":1,\"action\":\"uninstall\",\"hooks\":[],\"dry_run\":true}\n"
		if result.out != want {
			t.Fatalf("stdout = %q, want %q", result.out, want)
		}
		if _, err := os.Stat(filepath.Join(dir, ".git", "outgit")); !os.IsNotExist(err) {
			t.Fatalf("dry run created registry metadata: %v", err)
		}
		if after := snapshotTree(t, dir, nil); !reflect.DeepEqual(before, after) {
			t.Fatalf("dry run changed the repository:\nbefore %#v\nafter  %#v", before, after)
		}
	})

	t.Run("existing live lease", func(t *testing.T) {
		dir := initRepository(t)
		repo, err := gitx.Discover(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		lockDir := filepath.Join(repo.GitDir, "outgit")
		if err := os.MkdirAll(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(lockDir, "hooks.lock")
		lease, err := lockx.Acquire(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if lease != nil {
				_ = lease.Close()
			}
		}()
		var sealed map[string]bool
		if runtime.GOOS == "windows" {
			sealedRel, err := filepath.Rel(dir, lockPath)
			if err != nil {
				t.Fatal(err)
			}
			sealed = map[string]bool{sealedRel: true}
		}
		held, err := os.Lstat(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		before := snapshotTree(t, dir, sealed)
		result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall")
		if result.code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
		}
		if after := snapshotTree(t, dir, sealed); !reflect.DeepEqual(before, after) {
			t.Fatalf("dry run changed a leased repository:\nbefore %#v\nafter  %#v", before, after)
		}
		stillHeld, err := os.Lstat(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(held, stillHeld) {
			t.Fatal("dry run replaced the leased lock file")
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
		lease = nil
		unlockedBefore := snapshotTree(t, dir, nil)
		result = runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall")
		if result.code != cli.ExitOK {
			t.Fatalf("exit after release = %d, want 0 (%s)", result.code, result.err)
		}
		if unlockedAfter := snapshotTree(t, dir, nil); !reflect.DeepEqual(unlockedBefore, unlockedAfter) {
			t.Fatalf("dry run changed an unlocked repository:\nbefore %#v\nafter  %#v", unlockedBefore, unlockedAfter)
		}
	})

	t.Run("registered names without live ownership", func(t *testing.T) {
		dir, configPath := configuredRepository(t)
		if result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit"); result.code != cli.ExitOK {
			t.Fatalf("install exit = %d (%s)", result.code, result.err)
		}
		if err := os.Remove(filepath.Join(dir, ".git", "hooks", "pre-commit")); err != nil {
			t.Fatal(err)
		}
		result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall")
		if result.code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
		}
		want := "{\"schema_version\":1,\"action\":\"uninstall\",\"hooks\":[\"pre-commit\"],\"dry_run\":true}\n"
		if result.out != want {
			t.Fatalf("stdout = %q, want %q", result.out, want)
		}
	})

	t.Run("explicit names do not read the registry", func(t *testing.T) {
		dir := initRepository(t)
		result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall", "pre-commit")
		if result.code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
		}
		want := "{\"schema_version\":1,\"action\":\"uninstall\",\"hooks\":[\"pre-commit\"],\"dry_run\":true}\n"
		if result.out != want {
			t.Fatalf("stdout = %q, want %q", result.out, want)
		}
	})

	t.Run("malformed registry preview fails", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writeBrokenHookRegistry(t, repo)
		result := runCLI(t, dir, "", "--dry-run", "hooks", "uninstall")
		if result.code == cli.ExitOK || result.err == "" {
			t.Fatalf("exit = %d, stderr = %q", result.code, result.err)
		}
	})
}

func TestHookCommandsRejectInvalidNames(t *testing.T) {
	dir := initRepository(t)
	for _, action := range []string{"install", "uninstall"} {
		result := runCLI(t, dir, "", "hooks", action, "bogus")
		if result.code != cli.ExitUsage {
			t.Fatalf("%s exit = %d, want %d (%s)", action, result.code, cli.ExitUsage, result.err)
		}
	}
}

func TestUninstallWithoutNamesSurfacesStatusFailure(t *testing.T) {
	dir, repo := recoveryRepository(t)
	if err := os.MkdirAll(filepath.Join(repo.GitDir, "outgit"), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(filepath.Join(repo.GitDir, "outgit", "hooks.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()

	result := runCLI(t, dir, "", "hooks", "uninstall")
	if result.code != cli.ExitRecovery || result.err == "" {
		t.Fatalf("exit = %d, stderr = %q", result.code, result.err)
	}
}
