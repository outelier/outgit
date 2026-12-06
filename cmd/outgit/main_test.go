package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "outgit")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(context.Background(), "go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	return binary
}

func TestBinaryPrintsBareVersion(t *testing.T) {
	cmd := exec.Command(buildTestBinary(t), "--version")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("outgit --version: %v", err)
	}
	if !bytes.Equal(output, []byte("devel\n")) {
		t.Fatalf("version output = %q, want %q", output, "devel\n")
	}
}

func TestBinaryHookRunJSONEmitsNoStdout(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeHookConfig(t, dir, "    - [git, --version]\n")
	binary := buildTestBinary(t)
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, "--cwd", dir, "--json", "hooks", "run", "pre-commit")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil || stdout.Len() != 0 || !strings.Contains(stderr.String(), "git version") {
		t.Fatalf("hooks run: %v, stdout = %q, stderr = %q", err, &stdout, &stderr)
	}
	cmd = exec.CommandContext(t.Context(), binary, "--cwd", dir, "hooks", "status", "--json")
	if output, err := cmd.Output(); err != nil || string(output) != "{\"schema_version\":1,\"hooks\":[]}\n" {
		t.Fatalf("hooks status: %v, stdout = %q", err, output)
	}
}

func TestBinaryWrapperForwardsCoreFlagSpellingsLiterally(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	gitCommand(t, dir, "config", "core.hooksPath", "fixture-hooks")
	writeHookConfig(t, dir, "    - [git, rev-parse, --sq, --, \"{args}\"]\n")
	binary := buildTestBinary(t)
	if output, err := exec.CommandContext(t.Context(), binary, "--cwd", dir, "hooks", "install", "pre-commit").CombinedOutput(); err != nil {
		t.Fatalf("install fixture hook: %v: %s", err, output)
	}
	t.Setenv("OUTGIT_SKIP_HOOKS", "0")
	cmd := exec.CommandContext(t.Context(), shell, filepath.Join(dir, "fixture-hooks", "pre-commit"), "--json", "--version", "has a ; semicolon")
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(output), "'--json' '--version' 'has a ; semicolon'") {
		t.Fatalf("wrapper: %v, output = %q", err, output)
	}
}

func TestBinaryRecoverJSONPreservesRefusal(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	const evidence = `{"schema_version":1,"phase":"unrecognized"}`
	journal := filepath.Join(dir, ".git", "outgit", "run-on-staged", "journal.json")
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte(evidence), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runBinary(t, buildTestBinary(t), dir, "recover", "--dry-run", "--json")
	if code != cli.ExitRecovery || !strings.Contains(stderr, "unsupported journal phase") {
		t.Fatalf("recover exit = %d, stderr = %q", code, stderr)
	}
	var wire struct {
		SchemaVersion int    `json:"schema_version"`
		State         string `json:"state"`
		Journal       string `json:"journal"`
	}
	if err := json.Unmarshal([]byte(stdout), &wire); err != nil || wire.State != "required" || wire.SchemaVersion != 1 || filepath.Base(wire.Journal) != "journal.json" {
		t.Fatalf("recover JSON = %q, error: %v", stdout, err)
	}
	if data, err := os.ReadFile(journal); err != nil || string(data) != evidence {
		t.Fatalf("dry run changed journal: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(journal), "lock")); !os.IsNotExist(err) {
		t.Fatalf("dry run created the lease: %v", err)
	}
}

func TestBinaryRunOnStagedAcceptsInheritedWindowsDriveEntry(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows drive working-directory environment entry")
	}
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	cmd := exec.CommandContext(t.Context(), buildTestBinary(t), "--cwd", dir, "run-on-staged")
	cmd.Env = append(os.Environ(), `=C:=C:\`)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "[probe] git version") {
		t.Fatalf("run-on-staged with drive entry: %v\n%s", err, out)
	}
}

func TestBinaryRunOnStagedJSONKeepsChildStreamsOnStderr(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "[probe] git version") || strings.Contains(stdout, "git version") {
		t.Fatalf("stdout = %q stderr = %q", stdout, stderr)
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
	decoder := json.NewDecoder(strings.NewReader(stdout))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v: %q", err, stdout)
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
	assertNoRunOnStagedState(t, dir)
}

func TestBinaryRunOnStagedJSONPreservesSummaryOnTaskFailure(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeRunOnStagedConfig(t, dir, "[[git, rev-parse, --verify, refs/heads/missing]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
	if code != 1 {
		t.Fatalf("exit = %d, want 1, stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "[probe]") || strings.Contains(stdout, "fatal") {
		t.Fatalf("stdout = %q stderr = %q", stdout, stderr)
	}
	var document struct {
		Files []string `json:"files"`
		Tasks []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			DurationMS *int64 `json:"duration_ms"`
		} `json:"tasks"`
		Restaged   []string `json:"restaged"`
		RolledBack bool     `json:"rolled_back"`
	}
	decoder := json.NewDecoder(strings.NewReader(stdout))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v: %q", err, stdout)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	if len(document.Tasks) != 1 || document.Tasks[0].Status != "failed" || document.Tasks[0].DurationMS == nil {
		t.Fatalf("tasks = %#v", document.Tasks)
	}
	if !document.RolledBack || len(document.Restaged) != 0 {
		t.Fatalf("document = %#v", document)
	}
	assertNoRunOnStagedState(t, dir)
}

func TestBinaryRunOnStagedJSONKeepsSummaryWhenPrepareRefuses(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
	if code != 3 {
		t.Fatalf("exit = %d, want 3, stderr = %q", code, stderr)
	}
	if strings.Contains(stderr, "[probe]") || strings.Contains(stdout, "git version") {
		t.Fatalf("task child ran before refusal: stdout = %q stderr = %q", stdout, stderr)
	}
	var document struct {
		SchemaVersion int      `json:"schema_version"`
		Files         []string `json:"files"`
		Tasks         []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"tasks"`
		Restaged   []string `json:"restaged"`
		RolledBack bool     `json:"rolled_back"`
	}
	decoder := json.NewDecoder(strings.NewReader(stdout))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v: %q", err, stdout)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	if document.SchemaVersion != 1 || len(document.Files) != 1 || document.Files[0] != "a.txt" {
		t.Fatalf("document = %#v", document)
	}
	if document.Tasks == nil || len(document.Tasks) != 0 || document.Restaged == nil || len(document.Restaged) != 0 || document.RolledBack {
		t.Fatalf("document = %#v", document)
	}
	assertNoRunOnStagedState(t, dir)
}

func TestBinaryRunOnStagedRecoveryExitHasNoStdout(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	journal := filepath.Join(dir, ".git", "outgit", "run-on-staged", "journal.json")
	if err := os.MkdirAll(filepath.Dir(journal), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("{\"schema_version\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
	if code != 3 {
		t.Fatalf("exit = %d, want 3, stderr = %q", code, stderr)
	}
	if stdout != "" {
		t.Fatalf("preflight emitted stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "active journal") {
		t.Fatalf("stderr = %q", stderr)
	}
	if data, err := os.ReadFile(journal); err != nil || string(data) != "{\"schema_version\":1}\n" {
		t.Fatalf("journal changed: %q %v", data, err)
	}
}

func TestBinaryRunOnStagedTextSuccessAndQuiet(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "run-on-staged")
	if code != 0 || !strings.Contains(stdout, "files: 1\n") || !strings.Contains(stdout, "task probe: passed\n") || !strings.Contains(stdout, "[probe] git version") {
		t.Fatalf("text = %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runBinary(t, binary, dir, "--quiet", "run-on-staged")
	if code != 0 || strings.Contains(stdout, "files:") || strings.Contains(stdout, "task probe:") || !strings.Contains(stdout, "[probe] git version") {
		t.Fatalf("quiet = %d %q %q", code, stdout, stderr)
	}
}

func TestCommandOutputWritesBufferedRunOnStagedSummary(t *testing.T) {
	sentinel := errors.New("task failed")
	var stdout bytes.Buffer
	product := &commandOutput{App: summaryApp{output: "{\"schema_version\":1}\n", err: sentinel}, stdout: &stdout}
	err := product.Run(context.Background(), cli.Invocation{JSON: true, Args: []string{"run-on-staged"}, Streams: cli.Streams{Out: io.Discard}})
	if !errors.Is(err, sentinel) || stdout.String() != "{\"schema_version\":1}\n" || !product.streamed {
		t.Fatalf("run = %v, stdout = %q, streamed = %v", err, stdout.String(), product.streamed)
	}
}

func TestCommandOutputKeepsEmptyPreflightSummary(t *testing.T) {
	sentinel := errors.New("recovery required")
	var stdout bytes.Buffer
	product := &commandOutput{App: summaryApp{err: sentinel}, stdout: &stdout}
	err := product.Run(context.Background(), cli.Invocation{JSON: true, Args: []string{"run-on-staged"}, Streams: cli.Streams{Out: io.Discard}})
	if !errors.Is(err, sentinel) || stdout.Len() != 0 {
		t.Fatalf("run = %v, stdout = %q", err, stdout.String())
	}
}

func TestCommandOutputWriteHonorsStreamed(t *testing.T) {
	var stdout bytes.Buffer
	product := &commandOutput{App: summaryApp{}, stdout: &stdout, streamed: true}
	if n, err := product.Write([]byte("suppressed")); n != len("suppressed") || err != nil || stdout.Len() != 0 {
		t.Fatalf("streamed write = %d %v %q", n, err, stdout.String())
	}
	product.streamed = false
	if n, err := product.Write([]byte("written")); n != len("written") || err != nil || stdout.String() != "written" {
		t.Fatalf("ordinary write = %d %v %q", n, err, stdout.String())
	}
}

func TestCommandOutputRunRetainsHooksStreamBehavior(t *testing.T) {
	var stdout bytes.Buffer
	product := &commandOutput{App: summaryApp{}, stdout: &stdout}
	if err := product.Run(context.Background(), cli.Invocation{JSON: true, Args: []string{"hooks", "run"}, Streams: cli.Streams{Out: io.Discard}}); err != nil || !product.streamed {
		t.Fatalf("hooks run = %v, streamed = %v", err, product.streamed)
	}
	product = &commandOutput{App: summaryApp{}, stdout: &stdout}
	if err := product.Run(context.Background(), cli.Invocation{JSON: true, Args: []string{"hooks", "status"}, Streams: cli.Streams{Out: io.Discard}}); err != nil || product.streamed {
		t.Fatalf("hooks status = %v, streamed = %v", err, product.streamed)
	}
}

func TestCommandOutputSurfacesBufferedWriteFailure(t *testing.T) {
	writeErr := errors.New("write failed")
	product := &commandOutput{App: summaryApp{output: "{}\n"}, stdout: failingWriter{err: writeErr}}
	err := product.Run(context.Background(), cli.Invocation{JSON: true, Args: []string{"run-on-staged"}, Streams: cli.Streams{Out: io.Discard}})
	if !errors.Is(err, writeErr) {
		t.Fatalf("run = %v, want write failure", err)
	}
}

type summaryApp struct {
	output string
	err    error
}

func (summaryApp) Name() string          { return "summary" }
func (summaryApp) Version() string       { return "devel" }
func (summaryApp) ConfigStem() string    { return "summary" }
func (summaryApp) StarterConfig() []byte { return nil }
func (summaryApp) ValidateConfig([]byte, string) error {
	return nil
}
func (summaryApp) Doctor(context.Context, cli.Invocation) (cli.Report, error) {
	return cli.Report{}, nil
}
func (a summaryApp) Run(_ context.Context, inv cli.Invocation) error {
	if a.output != "" {
		_, _ = inv.Streams.Out.Write([]byte(a.output))
	}
	return a.err
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func writeRunOnStagedConfig(t *testing.T, dir, commands string) {
	t.Helper()
	contents := "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: " + commands + "\n"
	if err := os.WriteFile(filepath.Join(dir, "outgit.yaml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeBinaryFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertNoRunOnStagedState(t *testing.T, dir string) {
	t.Helper()
	base := filepath.Join(dir, ".git", "outgit", "run-on-staged")
	if _, err := os.Lstat(filepath.Join(base, "journal.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal remains: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(base, "txn"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("transaction entries remain: %v", entries)
	}
}

func runBinary(t *testing.T, binary, dir string, args ...string) (int, string, string) {
	t.Helper()
	argv := append([]string{"--cwd", dir}, args...)
	cmd := exec.CommandContext(t.Context(), binary, argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, stdout.String(), stderr.String()
}

func gitCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	if output, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

func writeHookConfig(t *testing.T, dir, commands string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "outgit.yaml"), []byte("version: 1\nhooks:\n  pre-commit:\n"+commands), 0o600); err != nil {
		t.Fatal(err)
	}
}
