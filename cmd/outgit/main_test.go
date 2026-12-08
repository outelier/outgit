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
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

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

func TestInstalledHookInvocation(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantName string
		wantArgs []string
		ok       bool
	}{
		{"wrapper", []string{"--", "hooks", "run", "pre-commit", "", "--json", "é"}, "pre-commit", []string{"", "--json", "é"}, true},
		{"post-commit wrapper", []string{"--", "hooks", "run", "post-commit", ""}, "post-commit", []string{""}, true},
		{"typed internal shape is not a hook name", []string{"--", "hooks", "run", "--internal", "post-commit"}, "", nil, false},
		{"manual shape", []string{"hooks", "run", "pre-commit"}, "", nil, false},
		{"unknown name", []string{"--", "hooks", "run", "bogus"}, "", nil, false},
		{"short", []string{"--", "hooks", "run"}, "", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, args, ok := installedHookInvocation(tc.args)
			if ok != tc.ok || name != tc.wantName || strings.Join(args, "\x00") != strings.Join(tc.wantArgs, "\x00") {
				t.Fatalf("installedHookInvocation(%q) = %q, %q, %v", tc.args, name, args, ok)
			}
		})
	}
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
	writeHookConfig(t, dir, "    - [git, nonexistent-outgit-hook-test-command]\n")
	code, out, diagnostics := runBinary(t, binary, dir, "--json", "hooks", "run", "pre-commit")
	if code != cli.ExitError || out != "" || !strings.Contains(diagnostics, "command exited with status") {
		t.Fatalf("failed hooks run: exit=%d stdout=%q stderr=%q", code, out, diagnostics)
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
	code, stdout, stderr := runBinary(t, buildTestBinary(t), dir, "run-on-staged", "recover", "--dry-run", "--json")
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

func TestBinaryRunOnStagedPreflightReturnsJSONError(t *testing.T) {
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
	if stdout != `{"schema_version":1,"error":{"kind":"recovery_required","message":"recovery required"}}`+"\n" {
		t.Fatalf("preflight stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "active journal") || !strings.Contains(stderr, "run outgit run-on-staged recover") {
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

const (
	nativeHelperEnv     = "OUTGIT_NATIVE_HELPER"
	nativeSentinelEnv   = "OUTGIT_NATIVE_SENTINEL"
	nativeSentinelValue = "sentinel-value"
)

var (
	nativeStdout    = []byte{0x00, 'o', 'u', 't', 0xff, '\n'}
	nativeStderr    = []byte{0xfe, 'e', 'r', 'r', 0x00}
	nativeHandshake = []byte{0x00, 'h', 'a', 'n', 'd', 0xff}
)

type nativeRecord struct {
	Args     []string `json:"args"`
	CWD      string   `json:"cwd"`
	Sentinel string   `json:"sentinel"`
}

// TestNativeHookHelper is the re-executed test binary used as a configured
// hook command. It stays inert during ordinary test runs and exits through
// os.Exit so the parent observes the exact status and raw streams.
func TestNativeHookHelper(t *testing.T) {
	if os.Getenv(nativeHelperEnv) != "1" {
		return
	}
	args := nativeHelperArguments(os.Args[1:])
	if len(args) == 0 {
		helperFail(errors.New("missing helper mode"))
	}
	switch args[0] {
	case "record":
		helperFail(nativeRecordCommand(args[1:]))
		os.Exit(47)
	case "marker":
		helperFail(nativeMarkerCommand(args[1:]))
		os.Exit(0)
	case "handshake":
		helperFail(nativeHandshakeCommand(args[1:]))
		os.Exit(0)
	case "count":
		helperFail(nativeCountCommand(args[1:]))
		os.Exit(0)
	case "signal":
		process, err := os.FindProcess(os.Getpid())
		helperFail(err)
		helperFail(process.Kill())
		os.Exit(97)
	case "code":
		code, err := strconv.Atoi(args[1])
		helperFail(err)
		os.Exit(code)
	default:
		helperFail(errors.New("unknown helper mode"))
	}
}

func nativeHelperArguments(raw []string) []string {
	start := 0
	for i, arg := range raw {
		if arg == "-test.run=TestNativeHookHelper" || arg == "--test.run=TestNativeHookHelper" {
			start = i + 1
			break
		}
	}
	rest := raw[start:]
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	return rest
}

func nativeRecordCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("record requires an output path")
	}
	path := args[0]
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	record := nativeRecord{Args: args[1:], CWD: cwd, Sentinel: os.Getenv(nativeSentinelEnv)}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(path+".stdin", input, 0o600); err != nil {
		return err
	}
	if _, err := os.Stdout.Write(nativeStdout); err != nil {
		return err
	}
	_, err = os.Stderr.Write(nativeStderr)
	return err
}

func nativeMarkerCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("marker requires a path")
	}
	return os.WriteFile(args[0], []byte("ran\n"), 0o600)
}

// nativeHandshakeCommand reads exactly one byte, then reports readiness while
// the parent's input writer is still open. A dispatcher that waits for EOF
// before starting the child cannot reach this handshake.
func nativeHandshakeCommand(args []string) error {
	var first [1]byte
	if _, err := io.ReadFull(os.Stdin, first[:]); err != nil {
		return err
	}
	_, err := os.Stdout.Write(nativeHandshake)
	return err
}

func nativeCountCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("count requires an output path")
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	return os.WriteFile(args[0], []byte(strconv.Itoa(len(input))), 0o600)
}

func helperFail(err error) {
	if err == nil {
		return
	}
	_, _ = io.WriteString(os.Stderr, "native helper: "+err.Error()+"\n")
	os.Exit(97)
}

func TestNativeHookPreservesArgvEnvironmentStreamsAndExit(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]

	t.Run("argv environment streams and status", func(t *testing.T) {
		dir := nativeRepository(t)
		argsFile := filepath.Join(t.TempDir(), "record.json")
		marker := filepath.Join(t.TempDir(), "second.marker")
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {
				nativeHelperCommand(helper, "record", argsFile, "{args}"),
				nativeHelperCommand(helper, "marker", marker),
			},
		})
		hookArgs := []string{"", "--json", "a b; c", "é"}
		stdin := []byte{0x00, 0x01, 0x02, '\n', 0xff}
		code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", stdin, hookArgs...)
		if code != 47 {
			t.Fatalf("exit = %d, want 47 (stderr %q)", code, stderr)
		}
		if !bytes.Equal(stdout, nativeStdout) {
			t.Fatalf("stdout = %q, want %q", stdout, nativeStdout)
		}
		if !bytes.Equal(stderr, nativeStderr) {
			t.Fatalf("stderr = %q, want %q", stderr, nativeStderr)
		}
		var record nativeRecord
		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(record.Args, hookArgs) {
			t.Fatalf("argv = %#v, want %#v", record.Args, hookArgs)
		}
		wantCWD, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		gotCWD, err := filepath.EvalSymlinks(record.CWD)
		if err != nil {
			t.Fatal(err)
		}
		if gotCWD != wantCWD {
			t.Fatalf("cwd = %q, want %q", gotCWD, wantCWD)
		}
		if record.Sentinel != nativeSentinelValue {
			t.Fatalf("inherited sentinel = %q, want %q", record.Sentinel, nativeSentinelValue)
		}
		if input, err := os.ReadFile(argsFile + ".stdin"); err != nil || !bytes.Equal(input, stdin) {
			t.Fatalf("stdin = %q, %v; want %q", input, err, stdin)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("command after exit 47 ran: %v", err)
		}
	})

	t.Run("launch failure writes stderr only", func(t *testing.T) {
		dir := nativeRepository(t)
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {{filepath.Join(t.TempDir(), "missing-tool")}},
		})
		code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr %q)", code, stderr)
		}
		if len(stdout) != 0 {
			t.Fatalf("stdout = %q, want empty", stdout)
		}
		if len(stderr) == 0 {
			t.Fatal("stderr is empty; want the launch error")
		}
	})

	t.Run("posix signal maps to the shell status", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX signal status does not exist on Windows")
		}
		dir := nativeRepository(t)
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {nativeHelperCommand(helper, "signal")},
		})
		code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil)
		if code != 128+9 {
			t.Fatalf("exit = %d, want %d (stderr %q)", code, 128+9, stderr)
		}
		if len(stdout) != 0 || len(stderr) != 0 {
			t.Fatalf("stdout = %q, stderr = %q, want empty", stdout, stderr)
		}
	})

	t.Run("windows native exit status is not translated", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("native termination codes only exist on Windows")
		}
		dir := nativeRepository(t)
		const nativeCode = 0xC000013A
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {nativeHelperCommand(helper, "code", strconv.Itoa(nativeCode))},
		})
		code, _, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil)
		if code != nativeCode {
			t.Fatalf("exit = %d, want %d (stderr %q)", code, nativeCode, stderr)
		}
	})
}

func TestNativeHookDoesNotWaitForEOF(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]
	dir := nativeRepository(t)
	countFile := filepath.Join(t.TempDir(), "count")
	writeNativeConfig(t, dir, map[string][][]string{
		"pre-commit": {
			nativeHelperCommand(helper, "handshake"),
			nativeHelperCommand(helper, "count", countFile),
		},
	})

	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdinRead.Close() }()
	defer func() { _ = stdinWrite.Close() }()
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdoutRead.Close() }()

	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, "--", "hooks", "run", "pre-commit")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), nativeHelperEnv+"=1", "OUTGIT_SKIP_HOOKS=0")
	cmd.Stdin = stdinRead
	cmd.Stdout = stdoutWrite
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = stdinRead.Close()
	_ = stdoutWrite.Close()

	if _, err := stdinWrite.Write([]byte{0x42}); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	handshake := make(chan []byte, 1)
	readFailure := make(chan error, 1)
	go func() {
		buffer := make([]byte, len(nativeHandshake))
		if _, err := io.ReadFull(stdoutRead, buffer); err != nil {
			readFailure <- err
			return
		}
		handshake <- buffer
	}()
	select {
	case got := <-handshake:
		if !bytes.Equal(got, nativeHandshake) {
			_ = cmd.Process.Kill()
			t.Fatalf("handshake = %q, want %q", got, nativeHandshake)
		}
	case err := <-readFailure:
		_ = cmd.Process.Kill()
		t.Fatalf("read handshake: %v (stderr %q)", err, stderr.String())
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.FailNow()
	}

	payload := bytes.Repeat([]byte("0123456789abcdef"), (17<<20)/16)
	written := make(chan error, 1)
	go func() {
		_, err := stdinWrite.Write(payload)
		written <- errors.Join(err, stdinWrite.Close())
	}()
	select {
	case err := <-written:
		if err != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("write payload: %v", err)
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.FailNow()
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("wrapper exit: %v (stderr %q)", err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
	data, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if count != len(payload) {
		t.Fatalf("second command consumed %d bytes, want %d", count, len(payload))
	}
	if len(payload) <= 16<<20 {
		t.Fatalf("payload %d does not exceed 16 MiB", len(payload))
	}
}

func TestNativeHookSkipEnvironment(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]
	dir := nativeRepository(t)
	marker := filepath.Join(t.TempDir(), "skip.marker")
	writeNativeConfig(t, dir, map[string][][]string{
		"pre-commit": {nativeHelperCommand(helper, "marker", marker)},
	})
	cmd := exec.CommandContext(t.Context(), binary, "--", "hooks", "run", "pre-commit")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), nativeHelperEnv+"=1", "OUTGIT_SKIP_HOOKS=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("skip exit: %v (stderr %q)", err, stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("stdout = %q, stderr = %q, want empty", stdout.String(), stderr.String())
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("skipped hook ran: %v", err)
	}
}

var nonLocalHookNames = []string{
	"pre-receive",
	"update",
	"post-receive",
	"post-update",
	"push-to-checkout",
	"proc-receive",
	"fsmonitor-watchman",
	"p4-changelist",
	"p4-prepare-changelist",
	"p4-post-changelist",
	"p4-pre-submit",
}

func TestNativeHookRejectsNonLocalHookNames(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]
	for _, name := range nonLocalHookNames {
		t.Run(name+"/wrapper entry", func(t *testing.T) {
			dir := nativeRepository(t)
			writeNativeConfig(t, dir, map[string][][]string{"pre-commit": {}})
			code, stdout, stderr := runInstalledHook(t, binary, dir, name, nil)
			if code != 2 || len(stdout) != 0 || len(stderr) == 0 {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
		})

		t.Run(name+"/cli install", func(t *testing.T) {
			code, stdout, stderr := runBinary(t, binary, t.TempDir(), "hooks", "install", name)
			if code != 2 || len(stdout) != 0 || len(stderr) == 0 {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
		})

		t.Run(name+"/configuration", func(t *testing.T) {
			dir := nativeRepository(t)
			marker := filepath.Join(t.TempDir(), "rejected.marker")
			writeNativeConfig(t, dir, map[string][][]string{
				name:         {nativeHelperCommand(helper, "marker", marker)},
				"pre-commit": {},
			})
			code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil)
			if code != 2 || len(stdout) != 0 || len(stderr) == 0 {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rejected command ran: %v", err)
			}
		})
	}
}

func nativeHelperCommand(helper string, args ...string) []string {
	return append([]string{helper, "-test.run=TestNativeHookHelper", "--"}, args...)
}

func nativeRepository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	return dir
}

func writeNativeConfig(t *testing.T, dir string, hooks map[string][][]string) {
	t.Helper()
	data, err := json.Marshal(struct {
		Version int                   `json:"version"`
		Hooks   map[string][][]string `json:"hooks"`
	}{Version: 1, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "outgit.yaml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runInstalledHook(t *testing.T, binary, dir, name string, stdin []byte, args ...string) (int, []byte, []byte) {
	t.Helper()
	argv := append([]string{"--", "hooks", "run", name}, args...)
	cmd := exec.CommandContext(context.Background(), binary, argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), nativeHelperEnv+"=1", nativeSentinelEnv+"="+nativeSentinelValue, "OUTGIT_SKIP_HOOKS=0")
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if exitErr, ok := err.(*exec.ExitError); ok {
		return exitErr.ExitCode(), stdout.Bytes(), stderr.Bytes()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, stdout.Bytes(), stderr.Bytes()
}

func TestBinaryJSONErrorsBeforeResult(t *testing.T) {
	dir := t.TempDir()
	binary := buildTestBinary(t)
	for _, tc := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"malformed global flag", []string{"--cwd", "--json"}, cli.ExitUsage, `{"schema_version":1,"error":{"kind":"usage","message":"invalid command usage"}}` + "\n"},
		{"invalid working directory", []string{"--json", "--cwd", filepath.Join(dir, "missing"), "run-on-staged"}, cli.ExitUsage, `{"schema_version":1,"error":{"kind":"usage","message":"invalid command usage"}}` + "\n"},
		{"repository discovery", []string{"run-on-staged", "recover", "--json"}, cli.ExitError, `{"schema_version":1,"error":{"kind":"operational","message":"command failed"}}` + "\n"},
		{"end of global flags", []string{"--", "--json"}, cli.ExitUsage, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runBinary(t, binary, dir, tc.args...)
			if code != tc.code || stdout != tc.want || stderr == "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q; want exit=%d stdout=%q", code, stdout, stderr, tc.code, tc.want)
			}
		})
	}
}
