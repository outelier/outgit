package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/execx"
	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/config"
)

type hookCall struct {
	called     bool
	root       string
	cfg        config.Config
	name       string
	args       []string
	stdin      []byte
	env        []string
	selfBinary string
	streams    cli.Streams
}

func recordingApp(call *hookCall, dispatchErr error) *App {
	a := New("devel").(*App)
	a.dispatch = func(_ context.Context, root string, cfg config.Config, name string, args []string, stdin []byte, env []string, selfBinary string, streams cli.Streams) error {
		*call = hookCall{
			called:     true,
			root:       root,
			cfg:        cfg,
			name:       name,
			args:       args,
			stdin:      stdin,
			env:        env,
			selfBinary: selfBinary,
			streams:    streams,
		}
		return dispatchErr
	}
	return a
}

func runHookCLI(t *testing.T, a *App, dir, configPath string, stdin io.Reader, args ...string) (int, string, string) {
	t.Helper()
	argv := []string{"--cwd", dir}
	if configPath != "" {
		argv = append(argv, "--config", configPath)
	}
	argv = append(argv, args...)
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), argv, cli.Streams{In: stdin, Out: &out, Err: &errOut}, a)
	return code, out.String(), errOut.String()
}

func hookRepository(t *testing.T) (string, string) {
	t.Helper()
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [tool, \"{args}\"]\n")
	return dir, configPath
}

func TestHookRunForwardsConfiguredNameAndArguments(t *testing.T) {
	dir, configPath := hookRepository(t)
	var call hookCall
	a := recordingApp(&call, nil)
	a.stdinIsTerminal = func(io.Reader) bool { return false }

	code, out, errOut := runHookCLI(t, a, dir, configPath, strings.NewReader("stdin payload"),
		"hooks", "run", "pre-commit", "arg with spaces", "a;b", "--flag")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", code, errOut)
	}
	if out != "" || errOut != "" {
		t.Fatalf("stdout=%q stderr=%q", out, errOut)
	}
	if !call.called {
		t.Fatal("dispatch was not called")
	}
	repository, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if call.root != repository.Root {
		t.Fatalf("root = %q, want %q", call.root, repository.Root)
	}
	if call.name != "pre-commit" {
		t.Fatalf("name = %q", call.name)
	}
	wantArgs := []string{"arg with spaces", "a;b", "--flag"}
	if !reflect.DeepEqual(call.args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", call.args, wantArgs)
	}
	if string(call.stdin) != "stdin payload" {
		t.Fatalf("stdin = %q", call.stdin)
	}
	if call.env != nil {
		t.Fatalf("env = %#v, want nil", call.env)
	}
	if !reflect.DeepEqual(call.cfg.Hooks["pre-commit"], [][]string{{"tool", "{args}"}}) {
		t.Fatalf("config hooks = %#v", call.cfg.Hooks)
	}
	if call.streams.In == nil {
		t.Fatal("streams were not forwarded")
	}
}

func TestHookRunForwardsArgumentsAfterTerminator(t *testing.T) {
	dir, configPath := hookRepository(t)
	var call hookCall
	a := recordingApp(&call, nil)
	code, _, errOut := runHookCLI(t, a, dir, configPath, nil,
		"hooks", "run", "pre-commit", "--", "--json", "--dry-run")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", code, errOut)
	}
	if !reflect.DeepEqual(call.args, []string{"--json", "--dry-run"}) {
		t.Fatalf("args = %#v", call.args)
	}
}

func TestHookRunStdinExactUpperBound(t *testing.T) {
	dir, configPath := hookRepository(t)
	payload := bytes.Repeat([]byte("x"), maxHookStdin)
	var call hookCall
	a := recordingApp(&call, nil)
	code, _, errOut := runHookCLI(t, a, dir, configPath, bytes.NewReader(payload), "hooks", "run", "pre-commit")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", code, errOut)
	}
	if len(call.stdin) != maxHookStdin {
		t.Fatalf("stdin length = %d, want %d", len(call.stdin), maxHookStdin)
	}

	var rejected hookCall
	b := recordingApp(&rejected, nil)
	code, out, _ := runHookCLI(t, b, dir, configPath, bytes.NewReader(append(payload, 'x')), "hooks", "run", "pre-commit")
	if code != cli.ExitUsage {
		t.Fatalf("oversize exit = %d, want %d", code, cli.ExitUsage)
	}
	if out != "" {
		t.Fatalf("oversize stdout = %q", out)
	}
	if rejected.called {
		t.Fatal("oversize input reached dispatch")
	}
}

func TestHookRunNilAndTerminalStdinAreEmpty(t *testing.T) {
	dir, configPath := hookRepository(t)

	var nilCall hookCall
	a := recordingApp(&nilCall, nil)
	if code, _, errOut := runHookCLI(t, a, dir, configPath, nil, "hooks", "run", "pre-commit"); code != cli.ExitOK {
		t.Fatalf("nil stdin exit = %d, stderr=%q", code, errOut)
	}
	if len(nilCall.stdin) != 0 {
		t.Fatalf("nil stdin = %q, want empty", nilCall.stdin)
	}

	var terminalCall hookCall
	b := recordingApp(&terminalCall, nil)
	b.stdinIsTerminal = func(io.Reader) bool { return true }
	if code, _, errOut := runHookCLI(t, b, dir, configPath, errorReader{}, "hooks", "run", "pre-commit"); code != cli.ExitOK {
		t.Fatalf("terminal stdin exit = %d, stderr=%q", code, errOut)
	}
	if len(terminalCall.stdin) != 0 {
		t.Fatalf("terminal stdin = %q, want empty", terminalCall.stdin)
	}
	if !terminalCall.called {
		t.Fatal("terminal stdin prevented dispatch")
	}
}

func TestHookRunStdinReadErrorIsOperational(t *testing.T) {
	dir, configPath := hookRepository(t)
	var call hookCall
	a := recordingApp(&call, nil)
	failure := errors.New("read failed")
	reader := readerFunc(func([]byte) (int, error) { return 0, failure })
	err := a.Run(context.Background(), cli.Invocation{
		CWD:        dir,
		ConfigPath: configPath,
		Args:       []string{"hooks", "run", "pre-commit"},
		Streams:    cli.Streams{In: reader},
	})
	if !errors.Is(err, failure) {
		t.Fatalf("error = %v, want read failure", err)
	}
	var usage *cli.UsageError
	if errors.As(err, &usage) {
		t.Fatalf("read failure mapped to usage: %v", err)
	}
	if call.called {
		t.Fatal("read failure reached dispatch")
	}
}

func TestHookRunUsageErrors(t *testing.T) {
	dir, configPath := hookRepository(t)
	var call hookCall
	a := recordingApp(&call, nil)
	for _, args := range [][]string{
		{"hooks", "run"},
		{"hooks", "run", "bogus"},
		{"hooks", "run", "pre-push"},
		{"--dry-run", "hooks", "run", "pre-commit"},
	} {
		code, _, _ := runHookCLI(t, a, dir, configPath, nil, args...)
		if code != cli.ExitUsage {
			t.Fatalf("args %q exit = %d, want %d", args, code, cli.ExitUsage)
		}
	}
	if call.called {
		t.Fatal("usage errors reached dispatch")
	}
}

func TestHookRunMalformedConfigIsUsage(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [tool, \"{files}\"]\n")
	var call hookCall
	a := recordingApp(&call, nil)
	code, _, _ := runHookCLI(t, a, dir, configPath, nil, "hooks", "run", "pre-commit")
	if code != cli.ExitUsage {
		t.Fatalf("exit = %d, want %d", code, cli.ExitUsage)
	}
	if call.called {
		t.Fatal("invalid configuration reached dispatch")
	}
}

func TestHookRunNoRepositoryIsOperational(t *testing.T) {
	dir := t.TempDir()
	var call hookCall
	a := recordingApp(&call, nil)
	code, _, _ := runHookCLI(t, a, dir, "", nil, "hooks", "run", "pre-commit")
	if code != cli.ExitError {
		t.Fatalf("exit = %d, want %d", code, cli.ExitError)
	}
	if call.called {
		t.Fatal("missing repository reached dispatch")
	}
}

func TestDirectHookRunIgnoresSkipEnvironment(t *testing.T) {
	t.Setenv("OUTGIT_SKIP_HOOKS", "1")
	dir, configPath := hookRepository(t)
	var call hookCall
	a := recordingApp(&call, nil)
	code, _, errOut := runHookCLI(t, a, dir, configPath, nil, "hooks", "run", "pre-commit")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", code, errOut)
	}
	if !call.called {
		t.Fatal("OUTGIT_SKIP_HOOKS bypassed a direct run")
	}
}

func TestHookRunJSONAndQuietStreams(t *testing.T) {
	dir, configPath := hookRepository(t)
	write := func(_ context.Context, _ string, _ config.Config, _ string, _ []string, _ []byte, _ []string, _ string, streams cli.Streams) error {
		if _, err := io.WriteString(streams.Out, "child-out\n"); err != nil {
			return err
		}
		_, err := io.WriteString(streams.Err, "child-err\n")
		return err
	}

	for _, tc := range []struct {
		name string
		json bool
	}{
		{"plain", false},
		{"quiet", false},
		{"json", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New("devel").(*App)
			a.dispatch = write
			var out, errOut bytes.Buffer
			inv := cli.Invocation{
				CWD:        dir,
				ConfigPath: configPath,
				Quiet:      tc.name == "quiet",
				JSON:       tc.json,
				Args:       []string{"hooks", "run", "pre-commit"},
				Streams:    cli.Streams{Out: &out, Err: &errOut},
			}
			if err := a.Run(context.Background(), inv); err != nil {
				t.Fatal(err)
			}
			if tc.json {
				if out.Len() != 0 {
					t.Fatalf("JSON stdout = %q, want empty", out.String())
				}
				if errOut.String() != "child-out\nchild-err\n" {
					t.Fatalf("JSON stderr = %q", errOut.String())
				}
				return
			}
			if out.String() != "child-out\n" || errOut.String() != "child-err\n" {
				t.Fatalf("streams = out %q err %q", out.String(), errOut.String())
			}
		})
	}
}

func TestHookRunPropagatesTypedExit(t *testing.T) {
	dir, configPath := hookRepository(t)
	failure := &execx.ExitError{Code: 7, Stderr: "child failed"}
	var call hookCall
	a := recordingApp(&call, failure)
	code, _, errOut := runHookCLI(t, a, dir, configPath, nil, "hooks", "run", "pre-commit")
	if code != cli.ExitError {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitError, errOut)
	}
	if !call.called {
		t.Fatal("dispatch was not called")
	}
	if err := a.Run(context.Background(), cli.Invocation{
		CWD:        dir,
		ConfigPath: configPath,
		Args:       []string{"hooks", "run", "pre-commit"},
		Streams:    cli.Streams{},
	}); !errors.As(err, &failure) {
		t.Fatalf("error = %v, want typed exit", err)
	}
}

func TestHookRunRejectsTypedInternalShape(t *testing.T) {
	dir := initRepository(t)
	writeConfig(t, dir, "not: [valid\n")

	var call hookCall
	a := recordingApp(&call, nil)
	for _, args := range [][]string{
		{"hooks", "run", "--internal"},
		{"hooks", "run", "--internal", "post-commit"},
		{"hooks", "run", "--internal", "pre-commit", "extra"},
	} {
		code, _, _ := runHookCLI(t, a, dir, "", nil, args...)
		if code != cli.ExitUsage {
			t.Fatalf("args %q exit = %d, want %d", args, code, cli.ExitUsage)
		}
	}
	if call.called {
		t.Fatal("typed internal shape dispatched a hook")
	}
}

func TestHookRunManualPostCommitRequiresConfig(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")
	code, _, errOut := runHookCLI(t, recordingApp(&hookCall{}, nil), dir, configPath, nil, "hooks", "run", "post-commit")
	if code != cli.ExitUsage || !strings.Contains(errOut, "not configured") {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
}

func TestHookRunRejectsDryRun(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  post-commit: [[tool]]\n")
	code, _, _ := runHookCLI(t, recordingApp(&hookCall{}, nil), dir, configPath, nil, "--dry-run", "hooks", "run", "post-commit")
	if code != cli.ExitUsage {
		t.Fatalf("exit = %d, want %d", code, cli.ExitUsage)
	}
}

func TestHookRunRealDispatchReplaysStdinAndSplicesArgs(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [git, \"{args}\"]\n")
	code, out, errOut := runHookCLI(t, New("devel").(*App), dir, configPath, strings.NewReader("hello\n"),
		"hooks", "run", "pre-commit", "hash-object", "--stdin")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", code, errOut)
	}
	if out != "ce013625030ba8dba906f756967f9e9ca394464a\n" {
		t.Fatalf("stdout = %q", out)
	}
}

func TestHookRunJSONWithoutStderrDoesNotWriteToStdout(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [git, --version]\n")
	var stdout bytes.Buffer
	err := New("devel").Run(t.Context(), cli.Invocation{
		CWD: dir, ConfigPath: configPath, JSON: true,
		Args: []string{"hooks", "run", "pre-commit"}, Streams: cli.Streams{Out: &stdout},
	})
	if err != nil || stdout.Len() != 0 {
		t.Fatalf("hook JSON without stderr: %v; stdout = %q", err, &stdout)
	}
}

func TestHookRunRealDispatchFailureIsOperational(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [git, definitely-not-a-subcommand]\n")
	code, out, errOut := runHookCLI(t, New("devel").(*App), dir, configPath, nil, "hooks", "run", "pre-commit")
	if strings.Count(errOut, "definitely-not-a-subcommand") != 1 {
		t.Fatalf("child stderr duplicated or missing: %q", errOut)
	}
	if code != cli.ExitError {
		t.Fatalf("exit = %d, want %d", code, cli.ExitError)
	}
	if out != "" {
		t.Fatalf("stdout = %q", out)
	}
}

func TestHookRunRealTerminalDoesNotBlock(t *testing.T) {
	path := "/dev/tty"
	if runtime.GOOS == "windows" {
		path = "CONIN$"
	}
	terminal, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no controlling terminal available: %v", err)
	}
	defer func() { _ = terminal.Close() }()

	dir, configPath := hookRepository(t)
	var call hookCall
	a := recordingApp(&call, nil)
	finished := make(chan error, 1)
	go func() {
		finished <- a.Run(context.Background(), cli.Invocation{
			CWD:        dir,
			ConfigPath: configPath,
			Args:       []string{"hooks", "run", "pre-commit"},
			Streams:    cli.Streams{In: terminal},
		})
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hooks run blocked reading terminal stdin")
	}
	if !call.called {
		t.Fatal("terminal stdin prevented dispatch")
	}
	if len(call.stdin) != 0 {
		t.Fatalf("terminal stdin = %q, want empty", call.stdin)
	}
}

func TestWrapperArgv(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want bool
	}{
		{"wrapper command", []string{"/opt/outgit", "--", "hooks", "run", "pre-commit"}, true},
		{"wrapper post-commit command", []string{"/opt/outgit", "--", "hooks", "run", "post-commit"}, true},
		{"manual command", []string{"/opt/outgit", "hooks", "run", "pre-commit"}, false},
		{"other command with terminator", []string{"/opt/outgit", "--", "run-on-staged"}, false},
		{"missing arguments", []string{"/opt/outgit", "--", "hooks"}, false},
		{"empty", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := wrapperArgv(tc.argv); got != tc.want {
				t.Fatalf("wrapperArgv(%q) = %t, want %t", tc.argv, got, tc.want)
			}
		})
	}
}

func TestDefaultWrapperInvocationMatchesProcessArgv(t *testing.T) {
	if got, want := defaultWrapperInvocation(), wrapperArgv(os.Args); got != want {
		t.Fatalf("defaultWrapperInvocation() = %t, wrapperArgv(os.Args) = %t", got, want)
	}
}

func TestDispatchSelfBinaryResolvesOnlyWhenNeeded(t *testing.T) {
	literal := [][]string{{"outgit", "run-on-staged"}}
	unrelated := [][]string{{"tool", "{args}"}}
	emptyCommand := [][]string{{}}
	for _, tc := range []struct {
		name       string
		invoked    func() bool
		commands   [][]string
		execError  error
		want       string
		wantLookup bool
		wantError  bool
	}{
		{"wrapper with literal outgit", func() bool { return true }, literal, nil, "/opt/outgit", true, false},
		{"manual with literal outgit", func() bool { return false }, literal, nil, "", false, false},
		{"nil seam with literal outgit", nil, literal, nil, "", false, false},
		{"wrapper without literal outgit", func() bool { return true }, unrelated, errors.New("unavailable"), "", false, false},
		{"wrapper with empty command", func() bool { return true }, emptyCommand, errors.New("unavailable"), "", false, false},
		{"wrapper with unnamed executable fails closed", func() bool { return true }, literal, errors.New("unavailable"), "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New("devel").(*App)
			a.wrapperInvoked = tc.invoked
			lookedUp := false
			a.executable = func() (string, error) {
				lookedUp = true
				if tc.execError != nil {
					return "", tc.execError
				}
				return "/opt/outgit", nil
			}
			got, err := a.dispatchSelfBinary("pre-commit", tc.commands)
			if lookedUp != tc.wantLookup {
				t.Fatalf("executable looked up = %t, want %t", lookedUp, tc.wantLookup)
			}
			if (err != nil) != tc.wantError {
				t.Fatalf("error = %v, wantError %t", err, tc.wantError)
			}
			if tc.wantError && (!strings.Contains(err.Error(), "installed hook") || !strings.Contains(err.Error(), "requires the running binary")) {
				t.Fatalf("diagnostic = %q", err)
			}
			if got != tc.want {
				t.Fatalf("dispatchSelfBinary() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHookRunForwardsSelfBinaryOnlyFromWrapperInvocation(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [outgit, hooks, status]\n")
	for _, tc := range []struct {
		name    string
		invoked bool
		want    string
	}{
		{"wrapper", true, "/opt/outgit"},
		{"manual", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var call hookCall
			a := recordingApp(&call, nil)
			a.wrapperInvoked = func() bool { return tc.invoked }
			a.executable = func() (string, error) { return "/opt/outgit", nil }
			code, _, errOut := runHookCLI(t, a, dir, configPath, nil, "hooks", "run", "pre-commit")
			if code != cli.ExitOK {
				t.Fatalf("exit = %d, stderr=%q", code, errOut)
			}
			if call.selfBinary != tc.want {
				t.Fatalf("selfBinary = %q, want %q", call.selfBinary, tc.want)
			}
		})
	}
}

func TestHookRunSkipsSelfBinaryLookupWithoutLiteralOutgit(t *testing.T) {
	dir, configPath := hookRepository(t)
	var call hookCall
	a := recordingApp(&call, nil)
	a.wrapperInvoked = func() bool { return true }
	a.executable = func() (string, error) {
		t.Fatal("executable was looked up for a hook without a literal outgit command")
		return "", nil
	}
	code, _, errOut := runHookCLI(t, a, dir, configPath, nil, "hooks", "run", "pre-commit")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", code, errOut)
	}
	if !call.called || call.selfBinary != "" {
		t.Fatalf("dispatch called=%t selfBinary=%q", call.called, call.selfBinary)
	}
}

func TestInstalledHookFailsClosedWhenExecutableIsUnknown(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [outgit, run-on-staged]\n")
	failure := errors.New("process executable unavailable")

	var call hookCall
	a := recordingApp(&call, nil)
	a.wrapperInvoked = func() bool { return true }
	a.executable = func() (string, error) { return "", failure }
	err := a.Run(context.Background(), cli.Invocation{
		CWD:        dir,
		ConfigPath: configPath,
		Args:       []string{"hooks", "run", "pre-commit"},
		Streams:    cli.Streams{},
	})
	if !errors.Is(err, failure) {
		t.Fatalf("error = %v, want executable failure", err)
	}
	if !strings.Contains(err.Error(), "installed hook") || !strings.Contains(err.Error(), "requires the running binary") {
		t.Fatalf("diagnostic = %q", err)
	}
	if call.called {
		t.Fatal("dispatch ran after fail-closed resolution")
	}

	code, out, errOut := runHookCLI(t, a, dir, configPath, nil, "hooks", "run", "pre-commit")
	if code != cli.ExitError {
		t.Fatalf("exit = %d, want %d", code, cli.ExitError)
	}
	if out != "" || !strings.Contains(errOut, "requires the running binary") {
		t.Fatalf("stdout = %q stderr = %q", out, errOut)
	}
}

func TestHookRunDefaultSeams(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [git, hash-object, --stdin]\n")
	a := New("devel").(*App)
	a.dispatch = nil
	a.stdinIsTerminal = nil
	code, out, errOut := runHookCLI(t, a, dir, configPath, strings.NewReader("hello\n"), "hooks", "run", "pre-commit")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", code, errOut)
	}
	if out != "ce013625030ba8dba906f756967f9e9ca394464a\n" {
		t.Fatalf("stdout = %q", out)
	}
}

func TestInstalledHookMapsLifecycleAndSetup(t *testing.T) {
	newApp := func(call *hookCall, status int, dispatchErr error) *App {
		a := New("devel").(*App)
		a.nativeDispatch = func(_ context.Context, _ config.Config, name string, args []string, selfBinary string, _ cli.Streams) (int, error) {
			call.called, call.name, call.args, call.selfBinary = true, name, args, selfBinary
			return status, dispatchErr
		}
		return a
	}

	t.Run("skip environment suppresses the command", func(t *testing.T) {
		t.Setenv("OUTGIT_SKIP_HOOKS", "1")
		var call hookCall
		if code := newApp(&call, 47, nil).runInstalledHook(context.Background(), "pre-commit", nil, cli.Streams{}); code != cli.ExitOK || call.called {
			t.Fatalf("code = %d, called = %v", code, call.called)
		}
	})

	t.Run("invalid name is usage", func(t *testing.T) {
		var errOut bytes.Buffer
		if code := newApp(&hookCall{}, 0, nil).runInstalledHook(context.Background(), "bogus", nil, cli.Streams{Err: &errOut}); code != cli.ExitUsage || errOut.Len() == 0 {
			t.Fatalf("code = %d, stderr = %q", code, errOut.String())
		}
	})

	t.Run("missing repository is operational", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if code := newApp(&hookCall{}, 0, nil).runInstalledHook(context.Background(), "pre-commit", nil, cli.Streams{}); code != cli.ExitError {
			t.Fatalf("code = %d, want %d", code, cli.ExitError)
		}
	})

	t.Run("malformed configuration is usage", func(t *testing.T) {
		dir := initRepository(t)
		writeConfig(t, dir, "not: [valid\n")
		t.Chdir(dir)
		if code := newApp(&hookCall{}, 0, nil).runInstalledHook(context.Background(), "pre-commit", nil, cli.Streams{}); code != cli.ExitUsage {
			t.Fatalf("code = %d, want %d", code, cli.ExitUsage)
		}
	})

	t.Run("unconfigured hook is usage", func(t *testing.T) {
		dir, _ := hookRepository(t)
		t.Chdir(dir)
		var errOut bytes.Buffer
		if code := newApp(&hookCall{}, 0, nil).runInstalledHook(context.Background(), "pre-push", nil, cli.Streams{Err: &errOut}); code != cli.ExitUsage || !strings.Contains(errOut.String(), "not configured") {
			t.Fatalf("code = %d, stderr = %q", code, errOut.String())
		}
	})

	t.Run("self binary lookup failure is operational", func(t *testing.T) {
		dir := initRepository(t)
		writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [outgit, run-on-staged]\n")
		t.Chdir(dir)
		a := newApp(&hookCall{}, 0, nil)
		a.executable = func() (string, error) { return "", errors.New("executable unavailable") }
		var errOut bytes.Buffer
		if code := a.runInstalledHook(context.Background(), "pre-commit", nil, cli.Streams{Err: &errOut}); code != cli.ExitError || !strings.Contains(errOut.String(), "executable unavailable") {
			t.Fatalf("code = %d, stderr = %q", code, errOut.String())
		}
	})

	t.Run("dispatch usage error is usage", func(t *testing.T) {
		dir, _ := hookRepository(t)
		t.Chdir(dir)
		var errOut bytes.Buffer
		code := newApp(&hookCall{}, 0, &cli.UsageError{Err: errors.New("bad protocol")}).runInstalledHook(context.Background(), "pre-commit", nil, cli.Streams{Err: &errOut})
		if code != cli.ExitUsage || !strings.Contains(errOut.String(), "bad protocol") {
			t.Fatalf("code = %d, stderr = %q", code, errOut.String())
		}
	})

	t.Run("dispatch operational error is failure", func(t *testing.T) {
		dir, _ := hookRepository(t)
		t.Chdir(dir)
		var errOut bytes.Buffer
		code := newApp(&hookCall{}, 0, errors.New("launch failed")).runInstalledHook(context.Background(), "pre-commit", nil, cli.Streams{Err: &errOut})
		if code != cli.ExitError || !strings.Contains(errOut.String(), "launch failed") {
			t.Fatalf("code = %d, stderr = %q", code, errOut.String())
		}
	})

	t.Run("nil dispatch uses the shared native dispatcher", func(t *testing.T) {
		dir := initRepository(t)
		missing := filepath.Join(t.TempDir(), "missing-tool")
		writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - ["+missing+"]\n")
		t.Chdir(dir)
		a := New("devel").(*App)
		a.nativeDispatch = nil
		var errOut bytes.Buffer
		if code := a.runInstalledHook(context.Background(), "pre-commit", nil, cli.Streams{Err: &errOut}); code != cli.ExitError || errOut.Len() == 0 {
			t.Fatalf("code = %d, stderr = %q", code, errOut.String())
		}
	})

	t.Run("child status and argv pass through", func(t *testing.T) {
		dir, _ := hookRepository(t)
		t.Chdir(dir)
		var call hookCall
		args := []string{"", "--json", "é"}
		code := newApp(&call, 47, nil).runInstalledHook(context.Background(), "pre-commit", args, cli.Streams{})
		if code != 47 || !call.called || !reflect.DeepEqual(call.args, args) || call.selfBinary != "" {
			t.Fatalf("code = %d, call = %#v", code, call)
		}
	})

	t.Run("literal outgit resolves the running binary", func(t *testing.T) {
		dir := initRepository(t)
		writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [outgit, run-on-staged]\n")
		t.Chdir(dir)
		var call hookCall
		a := newApp(&call, 0, nil)
		a.executable = func() (string, error) { return "/abs/outgit", nil }
		if code := a.runInstalledHook(context.Background(), "pre-commit", nil, cli.Streams{}); code != 0 || call.selfBinary != "/abs/outgit" {
			t.Fatalf("code = %d, selfBinary = %q", code, call.selfBinary)
		}
	})
}

func TestRunInstalledHookEntryPoint(t *testing.T) {
	t.Setenv("OUTGIT_SKIP_HOOKS", "0")
	var errOut bytes.Buffer
	if code := RunInstalledHook(context.Background(), "bogus", nil, cli.Streams{Err: &errOut}); code != cli.ExitUsage || errOut.Len() == 0 {
		t.Fatalf("code = %d, stderr = %q", code, errOut.String())
	}
}

func TestStdinTerminalDetection(t *testing.T) {
	if defaultStdinIsTerminal(strings.NewReader("")) {
		t.Fatal("a non-file reader was treated as a terminal")
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	if defaultStdinIsTerminal(null) {
		t.Fatalf("%s was treated as a terminal", os.DevNull)
	}

	path := "/dev/tty"
	if runtime.GOOS == "windows" {
		path = "CONIN$"
	}
	terminal, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no controlling terminal available: %v", err)
	}
	defer func() { _ = terminal.Close() }()
	if !defaultStdinIsTerminal(terminal) {
		t.Fatalf("%s was not treated as a terminal", path)
	}
}

// contractProcessEnvironment isolates the disposable Git fixtures from an
// inherited hook environment.
type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("must not read") }

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
func TestGitMetadataHookIsNoop(t *testing.T) {
	for _, name := range []string{"reference-transaction", "post-index-change"} {
		for _, mode := range []string{"git-dir-dot", "not-exported"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				dir := initRepository(t)
				repo, err := gitx.Discover(context.Background(), dir)
				if err != nil {
					t.Fatal(err)
				}
				writeConfigAt(t, filepath.Join(repo.GitDir, "outgit.yaml"), fmt.Sprintf("version: 1\nhooks:\n  %s: [[definitely-missing-outgit-hook-command]]\n", name))
				t.Chdir(repo.GitDir)
				if mode == "git-dir-dot" {
					t.Setenv("GIT_DIR", ".")
				} else {
					t.Setenv("GIT_DIR", "temporary")
					if err := os.Unsetenv("GIT_DIR"); err != nil {
						t.Fatal(err)
					}
					t.Setenv("GIT_WORK_TREE", "temporary")
					if err := os.Unsetenv("GIT_WORK_TREE"); err != nil {
						t.Fatal(err)
					}
				}
				var out, errOut bytes.Buffer
				code := New("devel").(*App).runInstalledHook(t.Context(), name, []string{"preparing"}, cli.Streams{
					In:  strings.NewReader(""),
					Out: &out,
					Err: &errOut,
				})
				if code != cli.ExitOK {
					t.Fatalf("exit = %d, want 0 (stderr %q)", code, errOut.String())
				}
				if out.Len() != 0 || errOut.Len() != 0 {
					t.Fatalf("stdout = %q, stderr = %q, want no output", out.String(), errOut.String())
				}
			})
		}
	}
}

func TestHasDistinctWorktreeAcceptsNormalRepository(t *testing.T) {
	dir := initRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if !hasDistinctWorktree(t.Context(), repo) {
		t.Fatal("a normal worktree was treated as Git metadata")
	}
}

func TestHasDistinctWorktreeSurfacesCommonDirQueryFailure(t *testing.T) {
	dir := initRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(repo.GitDir); err != nil {
		t.Fatal(err)
	}
	if !hasDistinctWorktree(t.Context(), repo) {
		t.Fatal("a failed common-directory query was treated as the same physical path")
	}
}

func TestSamePhysicalPathHandlesUnresolvablePaths(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	other := filepath.Join(t.TempDir(), "missing")
	if samePhysicalPath(missing, other) {
		t.Fatal("different unresolvable paths were treated as the same physical path")
	}
	if !samePhysicalPath(missing, missing) {
		t.Fatal("an identical unresolvable path was not treated as the same physical path")
	}
}

func TestManualPostCommitDoesNotReconcile(t *testing.T) {
	dir := initRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "manual-post-commit")
	t.Setenv("OUTGIT_POST_MARKER", marker)
	configPath := writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", markerCommand(t)))
	writePostCommitJournal(t, repo)
	journalPath := filepath.Join(repo.GitDir, "outgit", "run-on-staged", "journal.json")
	journalBefore := mustRead(t, journalPath)
	indexBefore, indexPresent, indexInfo := readFileIfExists(t, repo.IndexPath)

	result := runCLI(t, dir, configPath, "hooks", "run", "post-commit")
	if result.code != cli.ExitOK {
		t.Fatalf("manual post-commit exit = %d (%s)", result.code, result.err)
	}
	assertUnchanged(t, journalPath, journalBefore, true)
	indexAfter, afterPresent, afterInfo := readFileIfExists(t, repo.IndexPath)
	if indexPresent != afterPresent || !bytes.Equal(indexBefore, indexAfter) {
		t.Fatal("manual post-commit changed the index")
	}
	if indexPresent && !os.SameFile(indexInfo, afterInfo) {
		t.Fatal("manual post-commit replaced the index")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("manual post-commit did not run its configured command: %v", err)
	}
}

// TestGitNativeHookContracts triggers every supported hook through a real Git
// operation and the actual installed Outgit wrapper. Each case also runs a
// direct hook script on an equivalent disposable repository, then requires the
// observed cwd, argv, stdin, Git-provided environment, and editable files to
// match after normalizing fixture paths, object IDs, and timestamps.
func TestGitNativeHookContracts(t *testing.T) {
	binary := buildSelfBinary(t)
	for _, test := range []struct {
		name string
		run  func(*testing.T, string)
	}{
		{"applypatch-msg", testApplyPatchMsgContract},
		{"pre-applypatch", testPreApplyPatchContract},
		{"post-applypatch", testPostApplyPatchContract},
		{"pre-commit", testPreCommitContract},
		{"pre-merge-commit", testPreMergeCommitContract},
		{"prepare-commit-msg", testPrepareCommitMsgContract},
		{"commit-msg", testCommitMsgContract},
		{"post-commit", testPostCommitContract},
		{"pre-rebase", testPreRebaseContract},
		{"post-checkout", testPostCheckoutContract},
		{"post-merge", testPostMergeContract},
		{"post-rewrite", testPostRewriteContract},
		{"pre-push", testPrePushContract},
		{"reference-transaction", testReferenceTransactionContract},
		{"pre-auto-gc", testPreAutoGCContract},
		{"post-index-change", testPostIndexChangeContract},
	} {
		t.Run(test.name, func(t *testing.T) { test.run(t, binary) })
	}
}

type contractRun struct {
	code int
	out  string
	err  string
}

type contractRepo struct {
	root   string
	record string
	binary string
}

func newContractRepo(t *testing.T, binary string) *contractRepo {
	t.Helper()
	root := initRepository(t)
	contractGitOK(t, root, "config", "core.hooksPath", ".git/hooks")
	return &contractRepo{root: root, record: filepath.Join(t.TempDir(), "hook-contract.jsonl"), binary: binary}
}

// contractEnv removes inherited Git hook state so each fixture observes only
// what the Git operation under test supplies.
func contractEnv() []string {
	var result []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "GIT_") || name == "OUTGIT_SKIP_HOOKS" || name == "OUTGIT_INTERNAL_PRE_COMMIT" {
			continue
		}
		result = append(result, entry)
	}
	return result
}

func contractExec(t *testing.T, dir, program string, args ...string) contractRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	cmd.Env = contractEnv()
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	run := contractRun{out: out.String(), err: errOut.String()}
	if exit, ok := err.(*exec.ExitError); ok {
		run.code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("run %s %v: %v\n%s", program, args, err, run.err)
	}
	return run
}

func contractGit(t *testing.T, root string, args ...string) contractRun {
	t.Helper()
	return contractExec(t, "", "git", append([]string{"-C", root}, args...)...)
}

func contractGitOK(t *testing.T, root string, args ...string) contractRun {
	t.Helper()
	run := contractGit(t, root, args...)
	if run.code != 0 {
		t.Fatalf("git %v: exit %d\n%s%s", args, run.code, run.out, run.err)
	}
	return run
}

func (r *contractRepo) git(t *testing.T, args ...string) contractRun {
	t.Helper()
	return contractGit(t, r.root, args...)
}

func (r *contractRepo) writeHookConfig(t *testing.T, name, command string) {
	t.Helper()
	writeConfig(t, r.root, fmt.Sprintf("version: 1\nhooks:\n  %s:\n    - %s\n", name, command))
}

func (r *contractRepo) install(t *testing.T, names ...string) {
	t.Helper()
	run := contractExec(t, r.root, r.binary, append([]string{"hooks", "install"}, names...)...)
	if run.code != 0 {
		t.Fatalf("hooks install %v: exit %d\n%s%s", names, run.code, run.out, run.err)
	}
}

func (r *contractRepo) records(t *testing.T) []contractInvocation {
	t.Helper()
	data, err := os.ReadFile(r.record)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var result []contractInvocation
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var item contractInvocation
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			t.Fatalf("decode hook record: %v", err)
		}
		result = append(result, item)
	}
	return result
}

// runWrapper starts the installed wrapper directly with sh. Git itself uses a
// shell for hook wrappers, and this exposes the raw exit status Git may ignore.
func (r *contractRepo) runWrapper(t *testing.T, name string, args ...string) contractRun {
	t.Helper()
	path := filepath.Join(r.root, ".git", "hooks", name)
	return contractExec(t, r.root, "sh", append([]string{path}, args...)...)
}

func contractCommand(t *testing.T, record, mode string, extra ...string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{executable, pathLimitedHelperArg, mode, record}, extra...)
	argv = append(argv, "{args}")
	encoded, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func writeDirectContractHook(t *testing.T, r *contractRepo, name, mode string, extra ...string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{executable, pathLimitedHelperArg, mode, r.record}, extra...)
	var script strings.Builder
	script.WriteString("#!/bin/sh\nexec")
	for _, arg := range argv {
		value := strings.ReplaceAll(filepath.ToSlash(arg), "'", "'\\''")
		script.WriteString(" '")
		script.WriteString(value)
		script.WriteString("'")
	}
	script.WriteString(" \"$@\"\n")
	path := filepath.Join(r.root, ".git", "hooks", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(script.String()), 0o755); err != nil {
		t.Fatal(err)
	}
}

func runContractCase(t *testing.T, binary, name, mode string, extra []string, prepare func(*testing.T, string), trigger func(*testing.T, *contractRepo) []contractRun, check func(*testing.T, *contractRepo, []contractInvocation, []contractRun)) {
	t.Helper()
	installed := newContractRepo(t, binary)
	prepare(t, installed.root)
	installed.writeHookConfig(t, name, contractCommand(t, installed.record, mode, extra...))
	installed.install(t, name)
	runs := trigger(t, installed)
	records := installed.records(t)
	if len(records) == 0 {
		t.Fatal("the installed wrapper did not record a Git hook invocation")
	}
	check(t, installed, records, runs)

	control := newContractRepo(t, binary)
	prepare(t, control.root)
	writeDirectContractHook(t, control, name, mode, extra...)
	controlRuns := trigger(t, control)
	controlRecords := control.records(t)
	if len(controlRecords) == 0 {
		t.Fatal("the direct control hook did not record a Git hook invocation")
	}
	assertContractParity(t, installed, records, control, controlRecords, runs, controlRuns)
}

var (
	contractOID  = regexp.MustCompile(`\b[0-9a-f]{40}\b`)
	contractTime = regexp.MustCompile(`@[0-9]+ [+-][0-9]{4}`)
)

func normalizeContractInvocation(in contractInvocation, root string) contractInvocation {
	physical := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		physical = resolved
	}
	replace := func(value string) string {
		for _, prefix := range []string{root, physical, filepath.ToSlash(root), filepath.ToSlash(physical)} {
			if prefix != "" {
				value = strings.ReplaceAll(value, prefix, "<repo>")
			}
		}
		value = contractOID.ReplaceAllString(value, "<oid>")
		return contractTime.ReplaceAllString(value, "<date>")
	}
	result := contractInvocation{Cwd: replace(in.Cwd), Stdin: replace(in.Stdin), Env: map[string]string{}}
	for _, arg := range in.Args {
		result.Args = append(result.Args, replace(arg))
	}
	for name, value := range in.Env {
		result.Env[name] = replace(value)
	}
	for name, value := range in.Files {
		if result.Files == nil {
			result.Files = map[string]string{}
		}
		result.Files[replace(name)] = replace(value)
	}
	for _, staged := range in.Staged {
		result.Staged = append(result.Staged, replace(staged))
	}
	return result
}

func assertContractParity(t *testing.T, installed *contractRepo, got []contractInvocation, control *contractRepo, want []contractInvocation, gotRuns, wantRuns []contractRun) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("installed wrapper invoked the hook %d times, direct control %d", len(got), len(want))
	}
	for index := range got {
		left := normalizeContractInvocation(got[index], installed.root)
		right := normalizeContractInvocation(want[index], control.root)
		if !reflect.DeepEqual(left, right) {
			t.Fatalf("invocation %d differs\ninstalled: %#v\ndirect:    %#v", index, left, right)
		}
	}
	if len(gotRuns) != len(wantRuns) {
		t.Fatalf("installed wrapper ran %d Git commands, direct control %d", len(gotRuns), len(wantRuns))
	}
	stderrTotal := 0
	for index := range gotRuns {
		if gotRuns[index].code != wantRuns[index].code {
			t.Fatalf("git command %d exit = %d, direct control = %d", index, gotRuns[index].code, wantRuns[index].code)
		}
		gotOut := strings.Count(gotRuns[index].out, contractStdoutMarker)
		wantOut := strings.Count(wantRuns[index].out, contractStdoutMarker)
		gotErr := strings.Count(gotRuns[index].err, contractStderrMarker)
		wantErr := strings.Count(wantRuns[index].err, contractStderrMarker)
		if gotOut != wantOut || gotErr != wantErr {
			t.Fatalf("git command %d marker counts = stdout %d/stderr %d, direct control = stdout %d/stderr %d",
				index, gotOut, gotErr, wantOut, wantErr)
		}
		stderrTotal += gotErr
	}
	// Both channels must match the direct control wrapper exactly. Real Git
	// forwards hook stderr once per invocation for every hook here; stdout
	// routing varies by command, so its exact count is checked per command
	// against the direct wrapper and at the raw wrapper boundary.
	if stderrTotal != len(got) {
		t.Fatalf("forwarded stderr markers = %d, want one per hook invocation (%d)", stderrTotal, len(got))
	}
}

func prepareContractBase(t *testing.T, root string) {
	t.Helper()
	writeRepoFile(t, root, "a.txt", "base\n")
	writeRepoFile(t, root, "b.txt", "base b\n")
	contractGitOK(t, root, "add", "--", "a.txt", "b.txt")
	contractGitOK(t, root, "commit", "-m", "base")
}

func contractCurrentBranch(t *testing.T, r *contractRepo) string {
	t.Helper()
	return strings.TrimSpace(r.git(t, "symbolic-ref", "--short", "HEAD").out)
}

func prepareContractSideBranch(t *testing.T, root string) {
	t.Helper()
	prepareContractBase(t, root)
	base := strings.TrimSpace(contractGitOK(t, root, "symbolic-ref", "--short", "HEAD").out)
	contractGitOK(t, root, "checkout", "-b", "side")
	writeRepoFile(t, root, "side.txt", "side\n")
	contractGitOK(t, root, "add", "--", "side.txt")
	contractGitOK(t, root, "commit", "-m", "side")
	contractGitOK(t, root, "checkout", base)
}

func prepareContractAM(t *testing.T, root string) {
	t.Helper()
	prepareContractBase(t, root)
	writeRepoFile(t, root, "a.txt", "patched\n")
	contractGitOK(t, root, "add", "--", "a.txt")
	contractGitOK(t, root, "commit", "-m", "am patch subject")
	patch := contractGitOK(t, root, "format-patch", "-1", "--stdout")
	if err := os.WriteFile(filepath.Join(root, "patch.diff"), []byte(patch.out), 0o644); err != nil {
		t.Fatal(err)
	}
	contractGitOK(t, root, "reset", "--hard", "HEAD^")
}

func testApplyPatchMsgContract(t *testing.T, binary string) {
	t.Helper()
	t.Run("records the message file", func(t *testing.T) {
		runContractCase(t, binary, "applypatch-msg", "record", nil, prepareContractAM,
			func(t *testing.T, r *contractRepo) []contractRun { return []contractRun{r.git(t, "am", "patch.diff")} },
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code != 0 {
					t.Fatalf("git am exit = %d\n%s", runs[0].code, runs[0].err)
				}
				record := records[0]
				if len(record.Args) != 1 || filepath.Base(filepath.ToSlash(record.Args[0])) != "final-commit" {
					t.Fatalf("applypatch-msg argv = %q", record.Args)
				}
				if !strings.Contains(record.Files[record.Args[0]], "am patch subject") {
					t.Fatalf("editable message = %q", record.Files[record.Args[0]])
				}
				if got := r.git(t, "show", "HEAD:a.txt").out; got != "patched\n" {
					t.Fatalf("committed a.txt = %q", got)
				}
			})
	})
	t.Run("veto stops am before applying", func(t *testing.T) {
		runContractCase(t, binary, "applypatch-msg", "record-exit", []string{"9"}, prepareContractAM,
			func(t *testing.T, r *contractRepo) []contractRun { return []contractRun{r.git(t, "am", "patch.diff")} },
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code == 0 {
					t.Fatal("git am succeeded despite the veto")
				}
				if got := r.git(t, "show", "HEAD:a.txt").out; got != "base\n" {
					t.Fatalf("veto applied the patch: %q", got)
				}
			})
	})
}

func testPreApplyPatchContract(t *testing.T, binary string) {
	t.Helper()
	t.Run("runs without argv", func(t *testing.T) {
		runContractCase(t, binary, "pre-applypatch", "record", nil, prepareContractAM,
			func(t *testing.T, r *contractRepo) []contractRun { return []contractRun{r.git(t, "am", "patch.diff")} },
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code != 0 || len(records[0].Args) != 0 {
					t.Fatalf("exit = %d, argv = %q", runs[0].code, records[0].Args)
				}
			})
	})
	t.Run("veto prevents the commit", func(t *testing.T) {
		runContractCase(t, binary, "pre-applypatch", "record-exit", []string{"9"}, prepareContractAM,
			func(t *testing.T, r *contractRepo) []contractRun { return []contractRun{r.git(t, "am", "patch.diff")} },
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code == 0 {
					t.Fatal("git am succeeded despite the veto")
				}
				if got := r.git(t, "show", "HEAD:a.txt").out; got != "base\n" {
					t.Fatalf("veto committed the patch: %q", got)
				}
			})
	})
}

func testPostApplyPatchContract(t *testing.T, binary string) {
	t.Helper()
	runContractCase(t, binary, "post-applypatch", "record-exit", []string{"9"}, prepareContractAM,
		func(t *testing.T, r *contractRepo) []contractRun { return []contractRun{r.git(t, "am", "patch.diff")} },
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 {
				t.Fatalf("post hook failure undid git am: exit %d\n%s", runs[0].code, runs[0].err)
			}
			if len(records[0].Args) != 0 {
				t.Fatalf("post-applypatch argv = %q", records[0].Args)
			}
			if got := r.git(t, "show", "HEAD:a.txt").out; got != "patched\n" {
				t.Fatalf("committed a.txt = %q", got)
			}
			if raw := r.runWrapper(t, "post-applypatch"); raw.code != 9 {
				t.Fatalf("raw wrapper exit = %d, want 9", raw.code)
			}
		})
}

func testPreCommitContract(t *testing.T, binary string) {
	t.Helper()
	runContractCase(t, binary, "pre-commit", "record", nil, prepareContractBase,
		func(t *testing.T, r *contractRepo) []contractRun {
			writeRepoFile(t, r.root, "a.txt", "changed\n")
			contractGitOK(t, r.root, "add", "--", "a.txt")
			first := r.git(t, "commit", "-m", "hooked")
			writeRepoFile(t, r.root, "a.txt", "again\n")
			contractGitOK(t, r.root, "add", "--", "a.txt")
			second := r.git(t, "commit", "--no-verify", "-m", "bypassed")
			return []contractRun{first, second}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 || runs[1].code != 0 {
				t.Fatalf("commits = %d, %d", runs[0].code, runs[1].code)
			}
			if len(records) != 1 {
				t.Fatalf("pre-commit ran %d times; --no-verify must skip it", len(records))
			}
			if len(records[0].Args) != 0 {
				t.Fatalf("pre-commit argv = %q", records[0].Args)
			}
			if records[0].Env["GIT_EDITOR"] != ":" {
				t.Fatalf("GIT_EDITOR = %q, want the no-editor marker: %q", records[0].Env["GIT_EDITOR"], records[0].Env)
			}
			if records[0].Env["GIT_INDEX_FILE"] == "" {
				t.Fatal("pre-commit observed no index export")
			}
		})
}

func testPreMergeCommitContract(t *testing.T, binary string) {
	t.Helper()
	runContractCase(t, binary, "pre-merge-commit", "record", nil, prepareContractSideBranch,
		func(t *testing.T, r *contractRepo) []contractRun {
			return []contractRun{r.git(t, "merge", "--no-ff", "-m", "merge", "side")}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 {
				t.Fatalf("merge exit = %d\n%s", runs[0].code, runs[0].err)
			}
			if len(records[0].Args) != 0 {
				t.Fatalf("pre-merge-commit argv = %q", records[0].Args)
			}
			if records[0].Env["GIT_REFLOG_ACTION"] != "merge side" {
				t.Fatalf("GIT_REFLOG_ACTION = %q", records[0].Env["GIT_REFLOG_ACTION"])
			}
			if got := r.git(t, "show", "HEAD:side.txt").out; got != "side\n" {
				t.Fatalf("merge did not commit side.txt: %q", got)
			}
		})
}

func testPrepareCommitMsgContract(t *testing.T, binary string) {
	t.Helper()
	runContractCase(t, binary, "prepare-commit-msg", "record", nil, prepareContractBase,
		func(t *testing.T, r *contractRepo) []contractRun {
			writeRepoFile(t, r.root, "a.txt", "changed\n")
			contractGitOK(t, r.root, "add", "--", "a.txt")
			return []contractRun{r.git(t, "commit", "-m", "msg")}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 {
				t.Fatalf("commit exit = %d\n%s", runs[0].code, runs[0].err)
			}
			record := records[0]
			if len(record.Args) != 2 || record.Args[1] != "message" {
				t.Fatalf("prepare-commit-msg argv = %q", record.Args)
			}
			if !strings.Contains(record.Files[record.Args[0]], "msg") {
				t.Fatalf("editable message = %q", record.Files[record.Args[0]])
			}
		})
}

func testCommitMsgContract(t *testing.T, binary string) {
	t.Helper()
	runContractCase(t, binary, "commit-msg", "record", nil, prepareContractBase,
		func(t *testing.T, r *contractRepo) []contractRun {
			writeRepoFile(t, r.root, "a.txt", "changed\n")
			contractGitOK(t, r.root, "add", "--", "a.txt")
			first := r.git(t, "commit", "-m", "msg")
			writeRepoFile(t, r.root, "a.txt", "again\n")
			contractGitOK(t, r.root, "add", "--", "a.txt")
			second := r.git(t, "commit", "--no-verify", "-m", "bypassed")
			return []contractRun{first, second}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 || runs[1].code != 0 {
				t.Fatalf("commits = %d, %d", runs[0].code, runs[1].code)
			}
			if len(records) != 1 {
				t.Fatalf("commit-msg ran %d times; --no-verify must skip it", len(records))
			}
			if len(records[0].Args) != 1 {
				t.Fatalf("commit-msg argv = %q", records[0].Args)
			}
			if !strings.Contains(records[0].Files[records[0].Args[0]], "msg") {
				t.Fatalf("editable message = %q", records[0].Files[records[0].Args[0]])
			}
		})
}

func testPostCommitContract(t *testing.T, binary string) {
	t.Helper()
	t.Run("runs without argv", func(t *testing.T) {
		runContractCase(t, binary, "post-commit", "record", nil, prepareContractBase,
			func(t *testing.T, r *contractRepo) []contractRun {
				writeRepoFile(t, r.root, "a.txt", "changed\n")
				contractGitOK(t, r.root, "add", "--", "a.txt")
				return []contractRun{r.git(t, "commit", "-m", "hooked")}
			},
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code != 0 || len(records[0].Args) != 0 {
					t.Fatalf("exit = %d, argv = %q", runs[0].code, records[0].Args)
				}
			})
	})
	t.Run("failure does not undo the commit", func(t *testing.T) {
		runContractCase(t, binary, "post-commit", "record-exit", []string{"47"}, prepareContractBase,
			func(t *testing.T, r *contractRepo) []contractRun {
				writeRepoFile(t, r.root, "a.txt", "changed\n")
				contractGitOK(t, r.root, "add", "--", "a.txt")
				return []contractRun{r.git(t, "commit", "-m", "hooked")}
			},
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code != 0 {
					t.Fatalf("post-commit failure undid the commit: exit %d\n%s", runs[0].code, runs[0].err)
				}
				if got := r.git(t, "show", "HEAD:a.txt").out; got != "changed\n" {
					t.Fatalf("commit missing after hook failure: %q", got)
				}
				raw := r.runWrapper(t, "post-commit")
				if raw.code != 47 {
					t.Fatalf("raw wrapper exit = %d, want 47", raw.code)
				}
				if !strings.Contains(raw.out, contractStdoutMarker) || !strings.Contains(raw.err, contractStderrMarker) {
					t.Fatalf("raw wrapper streams = stdout %q stderr %q", raw.out, raw.err)
				}
			})
	})
}

func testPreRebaseContract(t *testing.T, binary string) {
	t.Helper()
	prepare := func(t *testing.T, root string) {
		t.Helper()
		prepareContractBase(t, root)
		base := strings.TrimSpace(contractGitOK(t, root, "symbolic-ref", "--short", "HEAD").out)
		contractGitOK(t, root, "checkout", "-b", "topic")
		writeRepoFile(t, root, "topic.txt", "topic\n")
		contractGitOK(t, root, "add", "--", "topic.txt")
		contractGitOK(t, root, "commit", "-m", "topic")
		contractGitOK(t, root, "checkout", base)
		writeRepoFile(t, root, "main.txt", "main\n")
		contractGitOK(t, root, "add", "--", "main.txt")
		contractGitOK(t, root, "commit", "-m", "main")
	}
	runContractCase(t, binary, "pre-rebase", "record", nil, prepare,
		func(t *testing.T, r *contractRepo) []contractRun {
			base := contractCurrentBranch(t, r)
			return []contractRun{r.git(t, "rebase", base, "topic")}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 {
				t.Fatalf("rebase exit = %d\n%s", runs[0].code, runs[0].err)
			}
			if len(records[0].Args) != 2 || records[0].Args[1] != "topic" {
				t.Fatalf("pre-rebase argv = %q", records[0].Args)
			}
			if got := r.git(t, "show", "HEAD:topic.txt").out; got != "topic\n" {
				t.Fatalf("rebase did not move topic: %q", got)
			}
		})
}

func testPostCheckoutContract(t *testing.T, binary string) {
	t.Helper()
	prepare := func(t *testing.T, root string) {
		t.Helper()
		prepareContractBase(t, root)
		contractGitOK(t, root, "branch", "side")
	}
	runContractCase(t, binary, "post-checkout", "record-exit", []string{"47"}, prepare,
		func(t *testing.T, r *contractRepo) []contractRun {
			switchRun := r.git(t, "switch", "side")
			writeRepoFile(t, r.root, "a.txt", "dirty\n")
			fileRun := r.git(t, "checkout", "--", "a.txt")
			return []contractRun{switchRun, fileRun}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code == 0 || runs[1].code != 47 {
				t.Fatalf("checkout exits = %d, %d; file checkout must propagate the raw hook status", runs[0].code, runs[1].code)
			}
			if len(records) != 2 {
				t.Fatalf("post-checkout ran %d times", len(records))
			}
			for index, flag := range []string{"1", "0"} {
				if len(records[index].Args) != 3 || records[index].Args[2] != flag {
					t.Fatalf("post-checkout argv %d = %q, want branch flag %s", index, records[index].Args, flag)
				}
			}
			if got := contractCurrentBranch(t, r); got != "side" {
				t.Fatalf("checkout did not switch branches: %q", got)
			}
			raw := r.runWrapper(t, "post-checkout", "old", "new", "1")
			if raw.code != 47 {
				t.Fatalf("raw wrapper exit = %d, want 47", raw.code)
			}
			if !strings.Contains(raw.out, contractStdoutMarker) || !strings.Contains(raw.err, contractStderrMarker) {
				t.Fatalf("raw wrapper streams = stdout %q stderr %q", raw.out, raw.err)
			}
		})
}

func testPostMergeContract(t *testing.T, binary string) {
	t.Helper()
	runContractCase(t, binary, "post-merge", "record", nil, prepareContractSideBranch,
		func(t *testing.T, r *contractRepo) []contractRun {
			squash := r.git(t, "merge", "--squash", "side")
			contractGitOK(t, r.root, "reset", "--hard", "HEAD")
			merge := r.git(t, "merge", "--no-ff", "-m", "merge", "side")
			return []contractRun{squash, merge}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 || runs[1].code != 0 {
				t.Fatalf("merge exits = %d, %d", runs[0].code, runs[1].code)
			}
			if len(records) != 2 {
				t.Fatalf("post-merge ran %d times", len(records))
			}
			if len(records[0].Args) != 1 || records[0].Args[0] != "1" {
				t.Fatalf("squash argv = %q", records[0].Args)
			}
			if len(records[1].Args) != 1 || records[1].Args[0] != "0" {
				t.Fatalf("merge argv = %q", records[1].Args)
			}
		})
}

func testPostRewriteContract(t *testing.T, binary string) {
	t.Helper()
	prepare := func(t *testing.T, root string) {
		t.Helper()
		prepareContractBase(t, root)
		writeRepoFile(t, root, "a.txt", "second\n")
		contractGitOK(t, root, "add", "--", "a.txt")
		contractGitOK(t, root, "commit", "-m", "second")
	}
	runContractCase(t, binary, "post-rewrite", "record", nil, prepare,
		func(t *testing.T, r *contractRepo) []contractRun {
			return []contractRun{r.git(t, "commit", "--amend", "--no-edit")}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 {
				t.Fatalf("amend exit = %d\n%s", runs[0].code, runs[0].err)
			}
			record := records[0]
			if len(record.Args) != 1 || record.Args[0] != "amend" {
				t.Fatalf("post-rewrite argv = %q", record.Args)
			}
			fields := strings.Fields(record.Stdin)
			if len(fields) != 2 || len(fields[0]) != 40 || len(fields[1]) != 40 {
				t.Fatalf("post-rewrite stdin = %q", record.Stdin)
			}
		})
}

func contractRemotePath(root string) string {
	return filepath.Join(filepath.Dir(root), filepath.Base(root)+"-remote.git")
}

func testPrePushContract(t *testing.T, binary string) {
	t.Helper()
	prepare := func(t *testing.T, root string) {
		t.Helper()
		prepareContractBase(t, root)
		remote := contractRemotePath(root)
		if run := contractExec(t, "", "git", "init", "--bare", "--quiet", remote); run.code != 0 {
			t.Fatalf("init remote: exit %d\n%s", run.code, run.err)
		}
		contractGitOK(t, root, "remote", "add", "origin", remote)
	}
	t.Run("records refs and vetoes the destination", func(t *testing.T) {
		runContractCase(t, binary, "pre-push", "record-exit", []string{"3"}, prepare,
			func(t *testing.T, r *contractRepo) []contractRun {
				return []contractRun{r.git(t, "push", "origin", "HEAD:refs/heads/pushed")}
			},
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code == 0 {
					t.Fatal("push succeeded despite the veto")
				}
				record := records[0]
				if len(record.Args) != 2 || record.Args[0] != "origin" || filepath.Clean(record.Args[1]) != contractRemotePath(r.root) {
					t.Fatalf("pre-push argv = %q", record.Args)
				}
				fields := strings.Fields(record.Stdin)
				if len(fields) != 4 || fields[2] != "refs/heads/pushed" {
					t.Fatalf("pre-push stdin = %q", record.Stdin)
				}
				if run := contractGit(t, contractRemotePath(r.root), "rev-parse", "--verify", "refs/heads/pushed"); run.code == 0 {
					t.Fatal("veto still created the remote ref")
				}
			})
	})
}

func testReferenceTransactionContract(t *testing.T, binary string) {
	t.Helper()
	t.Run("records local branch and tag phases", func(t *testing.T) {
		runContractCase(t, binary, "reference-transaction", "record", nil, prepareContractBase,
			func(t *testing.T, r *contractRepo) []contractRun {
				branch := r.git(t, "branch", "feature")
				tag := r.git(t, "tag", "-m", "v1", "v1")
				return []contractRun{branch, tag}
			},
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code != 0 || runs[1].code != 0 {
					t.Fatalf("branch/tag exits = %d, %d\n%s", runs[0].code, runs[1].code, runs[0].err+runs[1].err)
				}
				phases := map[string][]string{}
				for _, record := range records {
					if len(record.Args) != 1 {
						t.Fatalf("reference-transaction argv = %q", record.Args)
					}
					fields := strings.Fields(record.Stdin)
					if len(fields) != 3 {
						t.Fatalf("reference-transaction stdin = %q", record.Stdin)
					}
					phases[fields[2]] = append(phases[fields[2]], record.Args[0])
				}
				for _, ref := range []string{"refs/heads/feature", "refs/tags/v1"} {
					got := phases[ref]
					if len(got) < 3 || got[0] != "preparing" || got[1] != "prepared" || got[len(got)-1] != "committed" {
						t.Fatalf("phases for %s = %q", ref, got)
					}
				}
				if run := r.git(t, "rev-parse", "--verify", "refs/tags/v1"); run.code != 0 {
					t.Fatal("annotated tag was not created")
				}
			})
	})
	t.Run("veto in a vetoable phase refuses the tag", func(t *testing.T) {
		runContractCase(t, binary, "reference-transaction", "veto-phase", []string{"prepared"}, prepareContractBase,
			func(t *testing.T, r *contractRepo) []contractRun {
				return []contractRun{r.git(t, "tag", "-m", "v2", "v2")}
			},
			func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
				if runs[0].code == 0 {
					t.Fatal("tag succeeded despite the veto")
				}
				if run := r.git(t, "rev-parse", "--verify", "refs/tags/v2"); run.code == 0 {
					t.Fatal("veto still created the tag")
				}
				if len(records) < 2 || records[0].Args[0] != "preparing" || records[1].Args[0] != "prepared" {
					t.Fatalf("veto phases = %d records", len(records))
				}
			})
	})
}

func prepareContractAutoGC(t *testing.T, root string) {
	t.Helper()
	prepareContractBase(t, root)
	seed := root + "-seed"
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, 600)
	for index := 0; index < 600; index++ {
		path := filepath.Join(seed, fmt.Sprintf("o%d", index))
		if err := os.WriteFile(path, []byte(fmt.Sprintf("loose object %d\n", index)), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	for start := 0; start < len(paths); start += 150 {
		end := min(start+150, len(paths))
		contractGitOK(t, root, append([]string{"hash-object", "-w"}, paths[start:end]...)...)
	}
}

func testPreAutoGCContract(t *testing.T, binary string) {
	t.Helper()
	runContractCase(t, binary, "pre-auto-gc", "record-exit", []string{"1"}, prepareContractAutoGC,
		func(t *testing.T, r *contractRepo) []contractRun {
			return []contractRun{r.git(t, "-c", "gc.auto=1", "-c", "gc.autoDetach=false", "gc", "--auto")}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 {
				t.Fatalf("gc --auto exit = %d\n%s", runs[0].code, runs[0].err)
			}
			if len(records[0].Args) != 0 {
				t.Fatalf("pre-auto-gc argv = %q", records[0].Args)
			}
			counts := r.git(t, "count-objects", "-v").out
			if !strings.Contains(counts, "packs: 0") {
				t.Fatalf("veto still packed loose objects:\n%s", counts)
			}
		})
}

func testPostIndexChangeContract(t *testing.T, binary string) {
	t.Helper()
	runContractCase(t, binary, "post-index-change", "record-index", nil, prepareContractBase,
		func(t *testing.T, r *contractRepo) []contractRun {
			writeRepoFile(t, r.root, "a.txt", "staged\n")
			return []contractRun{r.git(t, "add", "--", "a.txt")}
		},
		func(t *testing.T, r *contractRepo, records []contractInvocation, runs []contractRun) {
			if runs[0].code != 0 {
				t.Fatalf("add exit = %d\n%s", runs[0].code, runs[0].err)
			}
			record := records[0]
			if len(record.Args) != 2 {
				t.Fatalf("post-index-change argv = %q", record.Args)
			}
			if !reflect.DeepEqual(record.Staged, []string{"a.txt"}) {
				t.Fatalf("staged paths seen by hook = %q", record.Staged)
			}
			if got := r.git(t, "show", "HEAD:a.txt").out; got != "base\n" {
				t.Fatalf("hook ran after a commit: HEAD a.txt = %q", got)
			}
			if got := r.git(t, "show", ":a.txt").out; got != "staged\n" {
				t.Fatalf("index does not hold the staged change: %q", got)
			}
		})
}

// TestPostCommitMarkerHelper is the re-executed test binary used as a marker
// command. It stays inert unless OUTGIT_POST_MARKER names an output path.
func TestPostCommitMarkerHelper(t *testing.T) {
	path := os.Getenv("OUTGIT_POST_MARKER")
	if path == "" {
		return
	}
	if err := os.WriteFile(path, []byte("ran\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func markerCommand(t *testing.T) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal([]string{executable, "-test.run=TestPostCommitMarkerHelper"})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
