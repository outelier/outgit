package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"reflect"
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

func TestInternalCompanionRequiresTypedName(t *testing.T) {
	dir := initRepository(t)
	// A malformed configuration must not matter for the internal path.
	writeConfig(t, dir, "not: [valid\n")

	var call hookCall
	a := recordingApp(&call, nil)
	a.stdinIsTerminal = func(io.Reader) bool { return true }
	code, out, errOut := runHookCLI(t, a, dir, "", errorReader{}, "hooks", "run", "--internal", "post-commit", "extra")
	if code != cli.ExitOK {
		t.Fatalf("internal exit = %d, stderr=%q", code, errOut)
	}
	if out != "" || errOut != "" {
		t.Fatalf("internal streams = out %q err %q", out, errOut)
	}
	if call.called {
		t.Fatal("internal companion dispatched ordinary hook commands")
	}

	for _, args := range [][]string{
		{"hooks", "run", "--internal"},
		{"hooks", "run", "--internal", "pre-commit"},
		{"hooks", "run", "post-commit"},
	} {
		code, _, _ := runHookCLI(t, a, dir, "", nil, args...)
		if code != cli.ExitUsage {
			t.Fatalf("args %q exit = %d, want %d", args, code, cli.ExitUsage)
		}
	}
}

func TestInternalCompanionRequiresRepository(t *testing.T) {
	dir := t.TempDir()
	code, _, _ := runHookCLI(t, recordingApp(&hookCall{}, nil), dir, "", nil, "hooks", "run", "--internal", "post-commit")
	if code != cli.ExitError {
		t.Fatalf("exit = %d, want %d", code, cli.ExitError)
	}
}

func TestInternalCompanionRejectsDryRun(t *testing.T) {
	dir := initRepository(t)
	code, _, _ := runHookCLI(t, recordingApp(&hookCall{}, nil), dir, "", nil, "--dry-run", "hooks", "run", "--internal", "post-commit")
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
		{"wrapper internal command", []string{"/opt/outgit", "--", "hooks", "run", "--internal", "post-commit"}, true},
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

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("must not read") }

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
