package hooks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/execx"
	"github.com/outelier/outgit/internal/config"
)

func TestDispatchSplicesArgsAsWholeElementsAndReplaysStdin(t *testing.T) {
	root := t.TempDir()
	dir := t.TempDir()
	first := filepath.Join(dir, "first.args")
	second := filepath.Join(dir, "second.args")
	cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {
		helperCommand("record", first, "{args}"),
		helperCommand("record", second, "{args}"),
	}}}
	args := []string{"plain", "has space", "semi;colon", "$HOME", "*.go"}
	stdin := []byte("first line\nsecond line\n")

	var out, outErr bytes.Buffer
	err := Dispatch(context.Background(), root, cfg, "pre-commit", args, stdin, helperEnv(), "", cli.Streams{Out: &out, Err: &outErr})
	if err != nil {
		t.Fatalf("Dispatch() = %v", err)
	}
	for _, path := range []string{first, second} {
		got := readLines(t, path)
		if strings.Join(got, "\x00") != strings.Join(args, "\x00") {
			t.Fatalf("%s args = %q, want %q", path, got, args)
		}
		if data := readFile(t, path+".stdin"); !bytes.Equal(data, stdin) {
			t.Fatalf("%s stdin = %q, want %q", path, data, stdin)
		}
	}
	if out.Len() != 0 || outErr.Len() != 0 {
		t.Fatalf("unexpected output: stdout %q stderr %q", out.String(), outErr.String())
	}
}

func TestHookFilesPlaceholderIsUsageError(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		hook string
	}{
		{
			name: "files placeholder",
			cfg:  config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {helperCommand("record", filepath.Join(t.TempDir(), "x"), "{files}")}}},
			hook: "pre-commit",
		},
		{
			name: "embedded placeholder",
			cfg:  config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {helperCommand("record", "pre{args}post")}}},
			hook: "pre-commit",
		},
		{
			name: "missing configured key",
			cfg:  config.Config{Version: 1, Hooks: config.Hooks{"commit-msg": {helperCommand("record", filepath.Join(t.TempDir(), "x"))}}},
			hook: "pre-commit",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var usage *cli.UsageError
			err := Dispatch(context.Background(), t.TempDir(), tc.cfg, tc.hook, nil, nil, helperEnv(), "", cli.Streams{})
			if !errors.As(err, &usage) {
				t.Fatalf("Dispatch() = %v, want *cli.UsageError", err)
			}
		})
	}
}

func TestStagedArgsPlaceholderIsUsageError(t *testing.T) {
	cfg := config.Config{Version: 1, RunOnStaged: config.RunOnStaged{Concurrency: 1, Tasks: []config.RunOnStagedTask{{
		Name:     "task",
		Include:  []string{"**/*"},
		Commands: [][]string{{"tool", "{args}"}},
	}}}}
	if err := cfg.Validate(t.TempDir()); err == nil {
		t.Fatal("staged {args} placeholder was accepted")
	}
}

func TestHookCommandFailureStopsAtOne(t *testing.T) {
	dir := t.TempDir()
	failed := filepath.Join(dir, "failed.marker")
	notRun := filepath.Join(dir, "not-run.args")
	cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {
		helperCommand("fail", "5", failed),
		helperCommand("record", notRun, "{args}"),
	}}}
	err := Dispatch(context.Background(), t.TempDir(), cfg, "pre-commit", []string{"late"}, nil, helperEnv(), "", cli.Streams{})
	var exit *execx.ExitError
	if !errors.As(err, &exit) || exit.Code != 5 {
		t.Fatalf("Dispatch() = %v, want *execx.ExitError code 5", err)
	}
	if _, statErr := os.Stat(failed); statErr != nil {
		t.Fatalf("first command did not run: %v", statErr)
	}
	if _, statErr := os.Stat(notRun); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("second command ran after failure: %v", statErr)
	}
}

func TestInstalledWrapperForwardsArgsAndSkipsOnlyWithEnv(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is unavailable")
	}
	repo, _ := testRepository(t)
	shim := writeHelperShim(t)
	if _, err := (Store{Repo: &repo}).Install(context.Background(), []string{"pre-commit"}, shim, false); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(repo.GitDir, "hooks", "pre-commit")

	run := func(t *testing.T, dir string, extra ...string) string {
		t.Helper()
		argsFile := filepath.Join(dir, "wrapper.args")
		env := append(os.Environ(), helperEnv(helperArgsFile+"="+argsFile)...)
		env = append(env, extra...)
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(shell, wrapper, "has space", "semi;colon")
		cmd.Dir = dir
		cmd.Env = env
		cmd.Stdin = strings.NewReader("wrapper stdin\n")
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if runErr := cmd.Run(); runErr != nil {
			t.Fatalf("wrapper run: %v (stderr %q)", runErr, stderr.String())
		}
		return argsFile
	}

	t.Run("forwards one element per argument", func(t *testing.T) {
		dir := t.TempDir()
		argsFile := run(t, dir)
		got := readLines(t, argsFile)
		want := []string{"hooks", "run", "pre-commit", "has space", "semi;colon"}
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("wrapper args = %q, want %q", got, want)
		}
		if data := readFile(t, argsFile+".stdin"); string(data) != "wrapper stdin\n" {
			t.Fatalf("wrapper stdin = %q", data)
		}
	})

	t.Run("skip only with OUTGIT_SKIP_HOOKS=1", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			env  []string
			runs bool
		}{
			{"unset", nil, true},
			{"zero", []string{"OUTGIT_SKIP_HOOKS=0"}, true},
			{"one", []string{"OUTGIT_SKIP_HOOKS=1"}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				argsFile := run(t, dir, tc.env...)
				_, statErr := os.Stat(argsFile)
				if tc.runs && statErr != nil {
					t.Fatalf("wrapper did not run: %v", statErr)
				}
				if !tc.runs && !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("wrapper ran despite skip: %v", statErr)
				}
			})
		}
	})
}

func TestDirectHooksRunIgnoresSkipEnv(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "direct.args")
	cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {helperCommand("record", argsFile, "{args}")}}}
	err := Dispatch(context.Background(), t.TempDir(), cfg, "pre-commit", []string{"direct"}, nil,
		helperEnv(helperArgsFile+"="+argsFile, "OUTGIT_SKIP_HOOKS=1"), "", cli.Streams{})
	if err != nil {
		t.Fatalf("Dispatch() = %v", err)
	}
	if got := readLines(t, argsFile); strings.Join(got, "\x00") != "direct" {
		t.Fatalf("direct args = %q", got)
	}
}

func TestManualHookRunDoesNotBlockOnTerminalStdin(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "manual.args")
	cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {helperCommand("record", argsFile)}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Dispatch(ctx, t.TempDir(), cfg, "pre-commit", nil, nil, helperEnv(), "", cli.Streams{})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Dispatch() = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Dispatch blocked on stdin")
	}
	if data := readFile(t, argsFile+".stdin"); len(data) != 0 {
		t.Fatalf("manual stdin = %q, want empty", data)
	}
}

func TestHookRunPassthroughStreamsAndJSONStdoutIsEmpty(t *testing.T) {
	cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {
		helperCommand("emit", "child stdout\n", "child stderr\n", "1"),
	}}}
	t.Run("streams pass through and exit stays typed", func(t *testing.T) {
		var out, outErr bytes.Buffer
		err := Dispatch(context.Background(), t.TempDir(), cfg, "pre-commit", nil, nil, helperEnv(), "", cli.Streams{Out: &out, Err: &outErr})
		var exit *execx.ExitError
		if !errors.As(err, &exit) || exit.Code != 1 {
			t.Fatalf("Dispatch() = %v, want *execx.ExitError code 1", err)
		}
		if !strings.Contains(out.String(), "child stdout") || strings.Contains(out.String(), "child stderr") {
			t.Fatalf("stdout stream = %q", out.String())
		}
		if !strings.Contains(outErr.String(), "child stderr") || strings.Contains(outErr.String(), "child stdout") {
			t.Fatalf("stderr stream = %q", outErr.String())
		}
	})
	t.Run("json mode routes both child streams to stderr", func(t *testing.T) {
		combined, err := os.CreateTemp(t.TempDir(), "combined-stderr")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = combined.Close() }()
		dispatchErr := Dispatch(context.Background(), t.TempDir(), cfg, "pre-commit", nil, nil, helperEnv(), "", cli.Streams{Out: combined, Err: combined})
		var exit *execx.ExitError
		if !errors.As(dispatchErr, &exit) || exit.Code != 1 {
			t.Fatalf("Dispatch() = %v, want *execx.ExitError code 1", dispatchErr)
		}
		if _, seekErr := combined.Seek(0, 0); seekErr != nil {
			t.Fatal(seekErr)
		}
		data, readErr := io.ReadAll(combined)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if !bytes.Contains(data, []byte("child stdout")) || !bytes.Contains(data, []byte("child stderr")) {
			t.Fatalf("combined stderr = %q, want both child lines", data)
		}
	})
}

func TestPostCommitDispatchesAsAnOrdinaryConfiguredHook(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "post-commit.args")
	cfg := config.Config{Version: 1, Hooks: config.Hooks{
		"post-commit": {helperCommand("record", argsFile)},
	}}
	if !config.IsHookName("post-commit") {
		t.Fatal("post-commit must be a documented configured hook")
	}
	if err := Dispatch(context.Background(), t.TempDir(), cfg, "post-commit", nil, nil, helperEnv(), "", cli.Streams{}); err != nil {
		t.Fatalf("Dispatch(post-commit) = %v", err)
	}
	if _, statErr := os.Stat(argsFile); statErr != nil {
		t.Fatalf("ordinary post-commit command did not run: %v", statErr)
	}
}

// TestDispatchUsesSelfBinaryOnlyForLiteralOutgit pins the scope of the
// replacement: exactly the literal "outgit" executable switches to the binary
// a wrapper started; PATH lookups for every other name and explicit paths are
// untouched, and an empty selfBinary keeps the old PATH behavior.
func TestDispatchUsesSelfBinaryOnlyForLiteralOutgit(t *testing.T) {
	decoyDir := t.TempDir()
	decoy := copyTestExecutable(t, decoyDir, "outgit")
	self := copyTestExecutable(t, t.TempDir(), "self-outgit")
	tool := copyTestExecutable(t, decoyDir, "path-tool")
	t.Setenv("PATH", decoyDir)
	env := helperEnv("PATH=" + decoyDir)

	run := func(t *testing.T, executable, selfBinary string) []string {
		t.Helper()
		marker := filepath.Join(t.TempDir(), "executable.record")
		cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {{
			executable, "-test.run=TestHelperProcess", "--", "executable", marker, "forwarded",
		}}}}
		if err := Dispatch(context.Background(), t.TempDir(), cfg, "pre-commit", nil, nil, env, selfBinary, cli.Streams{}); err != nil {
			t.Fatalf("Dispatch() = %v", err)
		}
		return readLines(t, marker)
	}

	t.Run("literal outgit uses self binary", func(t *testing.T) {
		got := run(t, "outgit", self)
		want := []string{self, "forwarded"}
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("executable record = %q, want %q", got, want)
		}
	})

	t.Run("empty self binary keeps PATH lookup", func(t *testing.T) {
		got := run(t, "outgit", "")
		want := []string{decoy, "forwarded"}
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("executable record = %q, want %q", got, want)
		}
	})

	t.Run("explicit path is not replaced", func(t *testing.T) {
		got := run(t, decoy, self)
		want := []string{decoy, "forwarded"}
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("executable record = %q, want %q", got, want)
		}
	})

	t.Run("other names still resolve through PATH", func(t *testing.T) {
		got := run(t, "path-tool", self)
		want := []string{tool, "forwarded"}
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("executable record = %q, want %q", got, want)
		}
	})
}

// copyTestExecutable places another copy of the test binary on disk. The copy
// keeps helper mode available while giving each lookup a distinct executable
// path to report.
func copyTestExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNativeHookDispatchSplicesStreamsAndStopsAtStatus(t *testing.T) {
	t.Setenv(helperFlag, "1")

	t.Run("splices arguments and forwards streams", func(t *testing.T) {
		dir := t.TempDir()
		first := filepath.Join(dir, "first.args")
		second := filepath.Join(dir, "second.args")
		cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {
			helperCommand("record", first, "{args}"),
			helperCommand("record", second, "{args}"),
		}}}
		args := []string{"", "--json", "a b; c", "é"}
		stdin := []byte{0x00, 0x01, '\n', 0xff}
		var out, errOut bytes.Buffer
		status, err := DispatchNative(context.Background(), cfg, "pre-commit", args, "", cli.Streams{In: bytes.NewReader(stdin), Out: &out, Err: &errOut})
		if err != nil || status != 0 {
			t.Fatalf("DispatchNative() = %d, %v", status, err)
		}
		for i, path := range []string{first, second} {
			if got := readLines(t, path); strings.Join(got, "\x00") != strings.Join(args, "\x00") {
				t.Fatalf("%s args = %q, want %q", path, got, args)
			}
			want := stdin
			if i == 1 {
				// Native dispatch shares one stdin stream; the first child consumed it.
				want = nil
			}
			if data := readFile(t, path+".stdin"); !bytes.Equal(data, want) {
				t.Fatalf("%s stdin = %q, want %q", path, data, want)
			}
		}
		if out.Len() != 0 || errOut.Len() != 0 {
			t.Fatalf("unexpected output: stdout %q stderr %q", out.String(), errOut.String())
		}
	})

	t.Run("stops at the first nonzero status", func(t *testing.T) {
		dir := t.TempDir()
		failed := filepath.Join(dir, "failed.marker")
		notRun := filepath.Join(dir, "not-run.args")
		cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {
			helperCommand("fail", "47", failed),
			helperCommand("record", notRun, "{args}"),
		}}}
		status, err := DispatchNative(context.Background(), cfg, "pre-commit", []string{"late"}, "", cli.Streams{})
		if err != nil || status != 47 {
			t.Fatalf("DispatchNative() = %d, %v, want 47", status, err)
		}
		if _, statErr := os.Stat(failed); statErr != nil {
			t.Fatalf("first command did not run: %v", statErr)
		}
		if _, statErr := os.Stat(notRun); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("second command ran after failure: %v", statErr)
		}
	})

	t.Run("launch failure is an error", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing-tool")
		cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {{missing}}}}
		status, err := DispatchNative(context.Background(), cfg, "pre-commit", nil, "", cli.Streams{})
		if err == nil || status != 0 {
			t.Fatalf("DispatchNative() = %d, %v, want a launch error", status, err)
		}
	})

	t.Run("non-local hook names are usage errors", func(t *testing.T) {
		for _, name := range []string{"../pre-commit", "pre-receive", "proc-receive", "fsmonitor-watchman", "p4-pre-submit"} {
			status, err := DispatchNative(context.Background(), config.Config{Version: 1, Hooks: config.Hooks{}}, name, nil, "", cli.Streams{})
			var usage *cli.UsageError
			if !errors.As(err, &usage) || status != 0 {
				t.Fatalf("DispatchNative(%q) = %d, %v, want a usage error", name, status, err)
			}
		}
	})

	t.Run("literal outgit uses the self binary", func(t *testing.T) {
		decoyDir := t.TempDir()
		dir := t.TempDir()
		decoy := copyTestExecutable(t, decoyDir, "outgit")
		self := copyTestExecutable(t, t.TempDir(), "self-outgit")
		t.Setenv("PATH", decoyDir)
		marker := filepath.Join(dir, "executable.record")
		cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {{
			"outgit", "-test.run=TestHelperProcess", "--", "executable", marker, "{args}",
		}}}}
		status, err := DispatchNative(context.Background(), cfg, "pre-commit", []string{"forwarded"}, self, cli.Streams{})
		if err != nil || status != 0 {
			t.Fatalf("DispatchNative() = %d, %v", status, err)
		}
		got := readLines(t, marker)
		want := []string{self, "forwarded"}
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("executable record = %q, want %q", got, want)
		}
		if _, statErr := os.Stat(decoy); statErr != nil {
			t.Fatalf("decoy binary disappeared: %v", statErr)
		}
	})
}

// TestDispatchNativeScopesThePreCommitContextMarker proves the marker reaches
// only the direct literal Run on Staged child, not unrelated sibling commands,
// and that the generated wrapper no longer exports it process-wide.
func TestDispatchNativeScopesThePreCommitContextMarker(t *testing.T) {
	t.Setenv("OUTGIT_INTERNAL_PRE_COMMIT", "stale")
	if err := os.Unsetenv("OUTGIT_INTERNAL_PRE_COMMIT"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(helperFlag, "1")
	direct := filepath.Join(t.TempDir(), "direct")
	sibling := filepath.Join(t.TempDir(), "sibling")
	t.Setenv(runOnStagedMarkerEnv, direct)
	shim := copyTestExecutable(t, t.TempDir(), "marker-shim")
	cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {
		{"outgit", "run-on-staged"},
		helperCommand("env", sibling, "OUTGIT_INTERNAL_PRE_COMMIT"),
	}}}

	status, err := DispatchNative(t.Context(), cfg, "pre-commit", nil, shim, cli.Streams{Out: io.Discard, Err: io.Discard})
	if err != nil || status != 0 {
		t.Fatalf("DispatchNative() = %d, %v", status, err)
	}
	if got := string(readFile(t, direct)); got != "1" {
		t.Fatalf("direct Run on Staged marker = %q, want 1", got)
	}
	if got := string(readFile(t, sibling)); got != "<unset>" {
		t.Fatalf("sibling marker = %q, want <unset>", got)
	}
	if wrapper := wrapperScript("/opt/outgit", "pre-commit"); bytes.Contains(wrapper, []byte("OUTGIT_INTERNAL_PRE_COMMIT")) {
		t.Fatalf("wrapper still exports the marker: %q", wrapper)
	}
}

func writeHelperShim(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "helper-shim")
	script := "#!/bin/sh\nexec " + shellQuote(filepath.ToSlash(os.Args[0])) + " -test.run=TestHelperProcess \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data := readFile(t, path)
	if len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRecoveryDoesNotEnableAutomaticCleanup(t *testing.T) {
	for _, args := range [][]string{
		{"recover"},
		{"--dry-run", "recover"},
		{"--config", "recover", "--cwd=somewhere", "recover"},
		{"--", "recover"},
	} {
		command := append([]string{"outgit", "run-on-staged"}, args...)
		if IsDirectRunOnStaged(command) {
			t.Errorf("recovery classified as a staged task run: %q", command)
		}
	}
	for _, args := range [][]string{{"--scope", "recover"}, {"--"}} {
		command := append([]string{"outgit", "run-on-staged"}, args...)
		if !IsDirectRunOnStaged(command) {
			t.Errorf("staged task run not recognized: %q", command)
		}
	}
}
