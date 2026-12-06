package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/runonstaged"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

const runOnStagedConfig = `version: 1
run-on-staged:
  concurrency: 4
  tasks:
    - name: format
      include:
        - "**/*.go"
      cwd: src
      env:
        SECRET_TOKEN: s3cr3t
      commands:
        - [tool, --write, "{files}"]
    - name: docs
      include:
        - "**/*.md"
      commands:
        - [tool]
`

func TestRunOnStagedDryRunExactJSONAndNoEnv(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "src/a.go", "package a\n")
	writeRepoFile(t, dir, "notes.txt", "notes\n")
	runGit(t, dir, "add", "--", "src/a.go", "notes.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), runOnStagedConfig)
	before := snapshotRepository(t, dir)

	result := runCLI(t, dir, configPath, "--json", "--dry-run", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	cwd, err := json.Marshal(filepath.ToSlash(filepath.Join(repositoryRoot(t, dir), "src")))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"schema_version\":1,\"files\":[\"notes.txt\",\"src/a.go\"],\"tasks\":[{\"name\":\"format\",\"cwd\":" + string(cwd) + ",\"commands\":[[\"tool\",\"--write\",\"a.go\"]]}],\"skipped\":[{\"name\":\"docs\",\"reason\":\"no-files\"}]}\n"
	if result.out != want {
		t.Fatalf("stdout = %q, want %q", result.out, want)
	}
	if strings.Contains(result.out, "s3cr3t") || strings.Contains(result.err, "s3cr3t") {
		t.Fatal("secret environment value was emitted")
	}
	if after := snapshotRepository(t, dir); !bytes.Equal(before, after) {
		t.Fatal("dry-run changed repository state")
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "outgit")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created transaction state: %v", err)
	}
	decoder := json.NewDecoder(strings.NewReader(result.out))
	var document any
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if err := decoder.Decode(&document); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	verbose := runCLI(t, dir, configPath, "--json", "--verbose", "--dry-run", "run-on-staged")
	if verbose.code != cli.ExitOK || verbose.out != want || !strings.Contains(verbose.err, "task format:") {
		t.Fatalf("verbose JSON = %d %q %q", verbose.code, verbose.out, verbose.err)
	}
}

func TestRunOnStagedJSONUsesEmptyArrays(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\n")
	result := runCLI(t, dir, configPath, "--json", "--dry-run", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if result.out != "{\"schema_version\":1,\"files\":[],\"tasks\":[],\"skipped\":[]}\n" {
		t.Fatalf("stdout = %q", result.out)
	}
}

func TestRunOnStagedResolvesCwdFromGitRootWithNestedCwd(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "web/a.ts", "export {}\n")
	runGit(t, dir, "add", "--", "web/a.ts")
	writeConfigAt(t, filepath.Join(dir, "sub", "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: web\n      include: [\"**/*.ts\"]\n      cwd: web\n      commands: [[tool]]\n")
	result := runCLI(t, filepath.Join(dir, "sub"), "", "--json", "--dry-run", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	cwd, err := json.Marshal(filepath.ToSlash(filepath.Join(repositoryRoot(t, dir), "web")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.out, "\"cwd\":"+string(cwd)) {
		t.Fatalf("stdout = %q, want cwd %s", result.out, cwd)
	}
}

func TestRunOnStagedArgumentValidation(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\n")
	for _, args := range [][]string{
		{"--dry-run", "run-on-staged", "--scope"},
		{"--dry-run", "run-on-staged", "--scope", ""},
		{"--dry-run", "run-on-staged", "--scope=src"},
		{"--dry-run", "run-on-staged", "--bogus"},
	} {
		result := runCLI(t, dir, configPath, args...)
		if result.code != cli.ExitUsage {
			t.Fatalf("args %q exit = %d, want %d (%s)", args, result.code, cli.ExitUsage, result.err)
		}
	}
	result := runCLI(t, dir, configPath, "--dry-run", "run-on-staged", "--serial", "--serial")
	if result.code != cli.ExitOK {
		t.Fatalf("repeated --serial exit = %d, stderr=%q", result.code, result.err)
	}
}

func TestRunOnStagedExitCodesForInvalidConfigDiscoveryAndPlan(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "src/a.go", "package a\n")
	runGit(t, dir, "add", "--", "src/a.go")
	invalid := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: bad\n      include: [\"**/*\"]\n      commands: [[tool, \"x{files}\"]]\n")
	if result := runCLI(t, dir, invalid, "--dry-run", "run-on-staged"); result.code != cli.ExitUsage {
		t.Fatalf("invalid config exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
	valid := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\n")
	for _, args := range [][]string{
		{"--dry-run", "run-on-staged", "--scope", "["},
		{"--dry-run", "run-on-staged", "--scope", "/absolute"},
	} {
		if result := runCLI(t, dir, valid, args...); result.code != cli.ExitUsage {
			t.Fatalf("args %q exit = %d, want %d (%s)", args, result.code, cli.ExitUsage, result.err)
		}
	}
	empty := initRepository(t)
	invalidInclude := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: bad\n      include: [\"[\"]\n      commands: [[tool]]\n")
	if result := runCLI(t, empty, invalidInclude, "--dry-run", "run-on-staged"); result.code != cli.ExitUsage {
		t.Fatalf("empty-index invalid include exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
	outside := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: out\n      include: [\"**/*.go\"]\n      cwd: src\n      commands: [[tool, \"{files}\"]]\n")
	writeRepoFile(t, dir, "top.go", "package top\n")
	runGit(t, dir, "add", "--", "top.go")
	if result := runCLI(t, dir, outside, "--dry-run", "run-on-staged"); result.code != cli.ExitUsage {
		t.Fatalf("outside cwd exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
	plain := t.TempDir()
	plainConfig := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\n")
	if result := runCLI(t, plain, plainConfig, "--dry-run", "run-on-staged"); result.code != cli.ExitError {
		t.Fatalf("discovery exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
	}
	corrupt := initRepository(t)
	if err := os.WriteFile(filepath.Join(corrupt, ".git", "index"), []byte("corrupt index"), 0o644); err != nil {
		t.Fatal(err)
	}
	if result := runCLI(t, corrupt, plainConfig, "--dry-run", "run-on-staged"); result.code != cli.ExitError {
		t.Fatalf("run-on-staged discovery exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
	}
}

func TestRunOnStagedEmptyPlanRunsWithoutState(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\n")
	result := runCLI(t, dir, configPath, "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if result.out != "files: 0\n" {
		t.Fatalf("stdout = %q", result.out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "outgit")); !os.IsNotExist(err) {
		t.Fatalf("empty real run created transaction state: %v", err)
	}
}

func TestRunOnStagedRealRunTextQuietAndVerbose(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")

	text := runCLI(t, dir, configPath, "run-on-staged")
	if text.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", text.code, text.err)
	}
	if !strings.Contains(text.out, "[probe] git version") || !strings.Contains(text.out, "files: 1\n") || !strings.Contains(text.out, "task probe: passed\n") {
		t.Fatalf("stdout = %q", text.out)
	}

	quiet := runCLI(t, dir, configPath, "--quiet", "run-on-staged")
	if quiet.code != cli.ExitOK {
		t.Fatalf("quiet exit = %d, stderr=%q", quiet.code, quiet.err)
	}
	if strings.Contains(quiet.out, "files:") || strings.Contains(quiet.out, "task probe:") {
		t.Fatalf("quiet stdout = %q", quiet.out)
	}

	verbose := runCLI(t, dir, configPath, "--verbose", "run-on-staged")
	if verbose.code != cli.ExitOK {
		t.Fatalf("verbose exit = %d, stderr=%q", verbose.code, verbose.err)
	}
	if !strings.Contains(verbose.err, "task probe: passed (") || !strings.Contains(verbose.out, "files: 1\n") {
		t.Fatalf("verbose stdout = %q stderr = %q", verbose.out, verbose.err)
	}
}

func TestRunOnStagedRealRunJSONSuccess(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	var document struct {
		SchemaVersion int      `json:"schema_version"`
		Files         []string `json:"files"`
		Tasks         []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			DurationMS *int64 `json:"duration_ms"`
		} `json:"tasks"`
		Restaged   []string `json:"restaged"`
		RolledBack bool     `json:"rolled_back"`
	}
	decoder := json.NewDecoder(strings.NewReader(result.out))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	if document.SchemaVersion != 1 || len(document.Files) != 1 || document.Files[0] != "a.txt" {
		t.Fatalf("document = %#v", document)
	}
	if len(document.Tasks) != 1 || document.Tasks[0].Name != "probe" || document.Tasks[0].Status != "passed" || document.Tasks[0].DurationMS == nil {
		t.Fatalf("tasks = %#v", document.Tasks)
	}

	if document.Restaged == nil || len(document.Restaged) != 0 || document.RolledBack {
		t.Fatalf("document = %#v", document)
	}
	if strings.Contains(result.out, "git version") || !strings.Contains(result.err, "[probe] git version") {
		t.Fatalf("stdout = %q stderr = %q", result.out, result.err)
	}
}

func TestRunOnStagedRealRunTaskFailureIsExitOne(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	before, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, rev-parse, --verify, refs/heads/missing]]\n")
	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitError {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if !strings.Contains(result.err, `task "probe" failed`) {
		t.Fatalf("stderr = %q", result.err)
	}
	if result.out != "" {
		t.Fatalf("in-process Core discarded the unavailable summary but stdout = %q", result.out)
	}
	after, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("rollback changed the index: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "outgit", "run-on-staged", "journal.json")); !os.IsNotExist(err) {
		t.Fatalf("rollback left a journal: %v", err)
	}
}

func TestRunOnStagedRealRunRecoveryIsExitThree(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	journal := filepath.Join(dir, ".git", "outgit", "run-on-staged", "journal.json")
	writeConfigAt(t, journal, "{\"schema_version\":1}\n")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitRecovery {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if result.out != "" {
		t.Fatalf("preflight emitted a summary: %q", result.out)
	}
	if !strings.Contains(result.err, "active journal") {
		t.Fatalf("stderr = %q", result.err)
	}
	if data, err := os.ReadFile(journal); err != nil || string(data) != "{\"schema_version\":1}\n" {
		t.Fatalf("journal changed: %q %v", data, err)
	}
}

func TestRunOnStagedRealRunInvalidPlanIsExitTwo(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: bad\n      include: [\"[\"]\n      commands: [[tool]]\n")
	if result := runCLI(t, dir, configPath, "run-on-staged"); result.code != cli.ExitUsage {
		t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
}

func TestRunOnStagedRealRunUsesEffectiveAlternateIndex(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "default.txt", "default\n")
	runGit(t, dir, "add", "--", "default.txt")
	defaultIndex := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(defaultIndex)
	if err != nil {
		t.Fatal(err)
	}
	alternate := filepath.Join(t.TempDir(), "alternate-index")
	t.Setenv("GIT_INDEX_FILE", alternate)
	runGit(t, dir, "read-tree", "--empty")
	writeRepoFile(t, dir, "alt.txt", "alt\n")
	runGit(t, dir, "add", "--", "alt.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"**/*.txt\"]\n      commands: [[git, --version]]\n")
	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if !strings.Contains(result.out, `"files":["alt.txt"]`) {
		t.Fatalf("stdout = %q", result.out)
	}
	after, err := os.ReadFile(defaultIndex)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("default index changed: %v", err)
	}
}

func TestRunOnStagedRelativeAlternateIndexMatchesDryRunFromNestedCwd(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "default.txt", "default\n")
	runGit(t, dir, "add", "--", "default.txt")
	defaultIndex := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(defaultIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", "alt-index")
	runGit(t, dir, "read-tree", "--empty")
	writeRepoFile(t, dir, "alt.txt", "alt\n")
	runGit(t, dir, "add", "--", "alt.txt")
	alternate := filepath.Join(dir, "alt-index")
	alternateBefore, err := os.ReadFile(alternate)
	if err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(dir, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"**/*.txt\"]\n      commands: [[git, --version]]\n")
	dry := runCLI(t, nested, configPath, "--json", "--dry-run", "run-on-staged")
	if dry.code != cli.ExitOK {
		t.Fatalf("dry exit = %d, stderr=%q", dry.code, dry.err)
	}
	if alternateAfter, err := os.ReadFile(alternate); err != nil || !bytes.Equal(alternateBefore, alternateAfter) {
		t.Fatalf("dry-run changed the effective index: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "outgit")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created transaction state: %v", err)
	}
	real := runCLI(t, nested, configPath, "--json", "run-on-staged")
	if real.code != cli.ExitOK {
		t.Fatalf("real exit = %d, stderr=%q", real.code, real.err)
	}
	if !strings.Contains(dry.out, `"files":["alt.txt"]`) {
		t.Fatalf("dry plan = %q", dry.out)
	}
	if !strings.Contains(real.out, `"files":["alt.txt"]`) {
		t.Fatalf("real summary = %q", real.out)
	}
	after, err := os.ReadFile(defaultIndex)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("default index changed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "outgit", "run-on-staged", "journal.json")); !os.IsNotExist(err) {
		t.Fatalf("transaction state remains: %v", err)
	}
}

func TestRunOnStagedPlanOperationalFailureIsExitOne(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "loop/a.go", "package a\n")
	runGit(t, dir, "add", "--", "loop/a.go")
	if err := os.RemoveAll(filepath.Join(dir, "loop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop", filepath.Join(dir, "loop")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: loop\n      include: [\"loop/**\"]\n      commands: [[tool, \"{files}\"]]\n")
	result := runCLI(t, dir, configPath, "--dry-run", "run-on-staged")
	if result.code != cli.ExitError {
		t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
	}
}

func TestRunOnStagedTextQuietAndVerboseOutput(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "src/a.go", "package a\n")
	runGit(t, dir, "add", "--", "src/a.go")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), runOnStagedConfig)

	text := runCLI(t, dir, configPath, "--dry-run", "run-on-staged")
	if text.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", text.code, text.err)
	}
	if !strings.Contains(text.out, "files: 1\n") || !strings.Contains(text.out, "task format (") || !strings.Contains(text.out, "skipped docs: no-files\n") {
		t.Fatalf("stdout = %q", text.out)
	}
	quiet := runCLI(t, dir, configPath, "--quiet", "--dry-run", "run-on-staged")
	if quiet.code != cli.ExitOK || quiet.out != "" {
		t.Fatalf("quiet = %d %q", quiet.code, quiet.out)
	}
	verbose := runCLI(t, dir, configPath, "--verbose", "--dry-run", "run-on-staged")
	if verbose.code != cli.ExitOK {
		t.Fatalf("verbose exit = %d, stderr=%q", verbose.code, verbose.err)
	}
	if !strings.Contains(verbose.err, "task format:") || !strings.Contains(verbose.err, "skipped docs: no-files") {
		t.Fatalf("stderr = %q", verbose.err)
	}
	if strings.Contains(verbose.err, "s3cr3t") || strings.Contains(verbose.out, "s3cr3t") {
		t.Fatal("verbose output leaked the secret environment value")
	}
}

func TestRunOnStagedSummaryWriter(t *testing.T) {
	summary := runonstaged.Summary{
		Files:      []string{"a.txt"},
		Tasks:      []runonstaged.TaskSummary{{Name: "task", Status: runonstaged.StatusPassed}},
		Restaged:   []string{"a.txt"},
		RolledBack: true,
	}
	var out, errOut bytes.Buffer
	if err := writeRunOnStagedSummary(cli.Invocation{JSON: true, Streams: cli.Streams{Out: &out}}, summary); err != nil {
		t.Fatal(err)
	}
	want := `{"schema_version":1,"files":["a.txt"],"tasks":[{"name":"task","status":"passed","duration_ms":0}],"restaged":["a.txt"],"rolled_back":true}` + "\n"
	if out.String() != want {
		t.Fatalf("json = %q, want %q", out.String(), want)
	}
	out.Reset()
	if err := writeRunOnStagedSummary(cli.Invocation{Streams: cli.Streams{Out: &out}}, summary); err != nil {
		t.Fatal(err)
	}
	if out.String() != "files: 1\ntask task: passed\nrestaged: a.txt\nrolled back\n" {
		t.Fatalf("text = %q", out.String())
	}
	out.Reset()
	if err := writeRunOnStagedSummary(cli.Invocation{Quiet: true, Streams: cli.Streams{Out: &out}}, summary); err != nil || out.Len() != 0 {
		t.Fatalf("quiet = %q %v", out.String(), err)
	}
	if err := writeRunOnStagedSummary(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: &errOut}}, summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "task task: passed (0ms)") {
		t.Fatalf("verbose = %q", errOut.String())
	}
	var empty bytes.Buffer
	if err := writeRunOnStagedSummary(cli.Invocation{JSON: true, Streams: cli.Streams{Out: &empty}}, runonstaged.Summary{}); err != nil {
		t.Fatal(err)
	}
	if empty.String() != "{\"schema_version\":1,\"files\":[],\"tasks\":[],\"restaged\":[],\"rolled_back\":false}\n" {
		t.Fatalf("empty json = %q", empty.String())
	}
	sentinel := errors.New("write failed")
	if err := writeRunOnStagedSummary(cli.Invocation{JSON: true, Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, summary); !errors.Is(err, sentinel) {
		t.Fatalf("json error = %v", err)
	}
	if err := writeRunOnStagedSummary(cli.Invocation{Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, summary); !errors.Is(err, sentinel) {
		t.Fatalf("text error = %v", err)
	}
	if err := writeRunOnStagedSummary(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: failingWriter{err: sentinel}}}, summary); !errors.Is(err, sentinel) {
		t.Fatalf("verbose error = %v", err)
	}
}

func TestRunOnStagedExecuteSurfacesSummaryWriteFailure(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outgit.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
	repository, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadAt(dir, configPath, repository.Root)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("summary write failed")
	err = runOnStagedExecute(context.Background(), cli.Invocation{
		JSON:    true,
		Streams: cli.Streams{Out: failingWriter{err: sentinel}, Err: io.Discard},
	}, repository, loaded, runOnStagedOptions{})
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want summary write failure", err)
	}
}

func TestRunOnStagedRunErrorMapping(t *testing.T) {
	invalid := runOnStagedRunError(runonstaged.ErrInvalidPlan)
	var usage *cli.UsageError
	if !errors.As(invalid, &usage) {
		t.Fatalf("invalid plan error = %v", invalid)
	}
	recovery := runOnStagedRunError(fmt.Errorf("%w: %w", txn.ErrRecoveryRequired, lockx.ErrHeld))
	var recovered *cli.RecoveryError
	if !errors.As(recovery, &recovered) {
		t.Fatalf("recovery error = %v", recovery)
	}
	held := runOnStagedRunError(lockx.ErrHeld)
	if !errors.As(held, &recovered) {
		t.Fatalf("held error = %v", held)
	}
	operational := errors.New("operational")
	if got := runOnStagedRunError(operational); got != operational {
		t.Fatalf("operational = %v", got)
	}
}

func TestRunOnStagedPlanWriterSurfacesStreamFailures(t *testing.T) {
	sentinel := errors.New("write failed")
	plan := runOnStagedTestPlan()
	if err := writeRunOnStagedPlan(cli.Invocation{JSON: true, Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("json error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("text error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: failingWriter{err: sentinel}, Err: failingWriter{err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("verbose error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Quiet: true, Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, plan); err != nil {
		t.Fatalf("quiet error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: io.Discard}}, plan); err != nil {
		t.Fatalf("verbose plan error = %v", err)
	}
	skippedOnly := runonstaged.Plan{Skipped: []runonstaged.Skipped{{Name: "docs", Reason: "no-files"}}}
	if err := writeRunOnStagedPlan(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: &sequenceWriter{err: sentinel}}}, skippedOnly); !errors.Is(err, sentinel) {
		t.Fatalf("verbose skipped error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Streams: cli.Streams{Out: &sequenceWriter{remaining: 1, err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("text task error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Streams: cli.Streams{Out: &sequenceWriter{remaining: 2, err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("text skipped error = %v", err)
	}
}

type sequenceWriter struct {
	remaining int
	err       error
}

func (w *sequenceWriter) Write(data []byte) (int, error) {
	if w.remaining <= 0 {
		return 0, w.err
	}
	w.remaining--
	return len(data), nil
}

func runOnStagedTestPlan() runonstaged.Plan {
	return runonstaged.Plan{
		Files:   []string{"a.go"},
		Tasks:   []runonstaged.PlannedTask{{Name: "task", Cwd: "/root", Matched: map[string]struct{}{"a.go": {}}, Commands: [][]string{{"tool"}}}},
		Skipped: []runonstaged.Skipped{{Name: "docs", Reason: "no-files"}},
	}
}
