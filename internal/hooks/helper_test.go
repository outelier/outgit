package hooks

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
)

// The helper process is the test binary re-executed in a child. It lets the
// dispatcher and the generated wrapper run a real cross-platform subprocess
// without relying on Unix-only shell utilities for the direct-dispatch tests.
const (
	helperFlag       = "OUTGIT_HOOK_HELPER"
	helperArgsFile   = "OUTGIT_HELPER_ARGS"
	helperStdoutText = "OUTGIT_HELPER_STDOUT"
	helperStderrText = "OUTGIT_HELPER_STDERR"
	helperExit       = "OUTGIT_HELPER_EXIT"
)

// TestHelperProcess is not a normal test. It acts as the child process used by
// the dispatch tests when helperFlag is present; otherwise it returns so a
// normal `go test` run passes it trivially.
func TestHelperProcess(t *testing.T) {
	if os.Getenv(helperFlag) != "1" {
		return
	}
	args := helperArguments()
	if len(args) > 0 {
		switch args[0] {
		case "record":
			exitOnError(recordOutput(args[1], args[2:]))
			os.Exit(0)
		case "fail":
			exitOnError(failCommand(args[1:]))
		case "emit":
			exitOnError(emitCommand(args[1:]))
		case "executable":
			exitOnError(executableCommand(args[1:]))
			os.Exit(0)
		case "env":
			exitOnError(envCommand(args[1:]))
			os.Exit(0)
		case "signal":
			process, err := os.FindProcess(os.Getpid())
			exitOnError(err)
			exitOnError(process.Kill())
			os.Exit(97)
		}
	}
	exitOnError(recordFromEnvironment(args))
	os.Exit(helperExitCode())
}

// helperArguments returns everything the test binary received after its test
// flag and any optional "--" separator. It tolerates both the current wrapper
// and the wrapper that adds a leading parser terminator.
func helperArguments() []string {
	raw := os.Args[1:]
	start := 0
	for i, arg := range raw {
		if arg == "-test.run=TestHelperProcess" || arg == "--test.run=TestHelperProcess" {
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

func recordOutput(path string, args []string) error {
	return record(path, args, os.Stdin)
}

func recordFromEnvironment(args []string) error {
	path := os.Getenv(helperArgsFile)
	if path == "" {
		return fmt.Errorf("missing %s", helperArgsFile)
	}
	if text := os.Getenv(helperStdoutText); text != "" {
		if _, err := io.WriteString(os.Stdout, text); err != nil {
			return err
		}
	}
	if text := os.Getenv(helperStderrText); text != "" {
		if _, err := io.WriteString(os.Stderr, text); err != nil {
			return err
		}
	}
	return record(path, args, os.Stdin)
}

func record(path string, args []string, stdin io.Reader) error {
	var contents strings.Builder
	for _, arg := range args {
		contents.WriteString(arg)
		contents.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(contents.String()), 0o644); err != nil {
		return err
	}
	input, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	return os.WriteFile(path+".stdin", input, 0o644)
}

func envCommand(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("env requires an output path and variable name")
	}
	value, ok := os.LookupEnv(args[1])
	if !ok {
		value = "<unset>"
	}
	return os.WriteFile(args[0], []byte(value), 0o644)
}

func failCommand(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("fail requires exit code and marker path")
	}
	code, err := strconv.Atoi(args[0])
	if err != nil {
		return err
	}
	if err := os.WriteFile(args[1], []byte("ran\n"), 0o644); err != nil {
		return err
	}
	os.Exit(code)
	return nil
}

// executableCommand records which executable actually ran and the arguments
// that followed it, so dispatch tests can identify a PATH lookup or an
// absolute replacement without relying on Unix-only shell utilities.
func executableCommand(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("executable requires a marker path")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	return record(args[0], append([]string{executable}, args[1:]...), os.Stdin)
}

func emitCommand(args []string) error {
	if len(args) < 3 {
		return fmt.Errorf("emit requires stdout, stderr, and exit code")
	}
	if _, err := io.WriteString(os.Stdout, args[0]); err != nil {
		return err
	}
	if _, err := io.WriteString(os.Stderr, args[1]); err != nil {
		return err
	}
	code, err := strconv.Atoi(args[2])
	if err != nil {
		return err
	}
	os.Exit(code)
	return nil
}

func helperExitCode() int {
	value := os.Getenv(helperExit)
	if value == "" {
		return 0
	}
	code, err := strconv.Atoi(value)
	if err != nil {
		return 1
	}
	return code
}

func exitOnError(err error) {
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(97)
	}
}

// helperEnv is the overlay passed through Dispatch or the wrapper so the child
// test binary enters helper mode.
func helperEnv(extra ...string) []string {
	return append([]string{helperFlag + "=1"}, extra...)
}

// helperCommand builds an argv that re-executes the test binary in helper mode.
func helperCommand(modeAndArgs ...string) []string {
	return append([]string{os.Args[0], "-test.run=TestHelperProcess", "--"}, modeAndArgs...)
}
