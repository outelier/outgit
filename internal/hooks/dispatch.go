package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/execx"
	"github.com/outelier/outgit/internal/config"
)

// OutgitExecutable is the literal hook-command executable that an installed
// wrapper resolves to the binary it already started.
const OutgitExecutable = "outgit"

// RunOnStagedCommand is the documented literal subcommand that enables the
// automatic path-limited cleanup role.
const RunOnStagedCommand = "run-on-staged"

// IsDirectRunOnStaged reports whether command is the documented direct literal
// Run on Staged task invocation, not recovery or an indirect invocation.
func IsDirectRunOnStaged(command []string) bool {
	if len(command) < 2 || command[0] != OutgitExecutable || command[1] != RunOnStagedCommand {
		return false
	}
	// Core strips global flags before dispatch; look past them for the subcommand.
	for i := 2; i < len(command); i++ {
		switch arg := command[i]; arg {
		case "recover":
			return false
		case "--":
			return i+1 == len(command) || command[i+1] != "recover"
		case "--cwd", "--config":
			i++
		case "--dry-run", "--verbose", "--quiet", "--json", "--no-color", "--help", "--version":
		default:
			if !strings.HasPrefix(arg, "--cwd=") && !strings.HasPrefix(arg, "--config=") {
				return true
			}
		}
	}
	return true
}

// Dispatch runs the commands configured for an ordinary Git hook. It loads no
// configuration of its own; the caller supplies the loaded configuration, the
// Git worktree root, the already buffered stdin, and the streams to use.
//
// Every command is validated before any of them runs. Only a whole-element
// "{args}" placeholder is substituted, once per forwarded argument; unknown or
// embedded placeholders are rejected as usage errors. Commands run in order
// with no shell, and the first failure stops dispatch.
//
// selfBinary is the absolute executable a hook wrapper already started. When it
// is set, a command whose executable is the literal "outgit" runs that binary
// instead of resolving the name through PATH again. Other executables, explicit
// paths, and PATH itself are left untouched.
func Dispatch(ctx context.Context, root string, cfg config.Config, name string, args []string, stdin []byte, env []string, selfBinary string, streams cli.Streams) error {
	commands, err := configuredCommands(cfg, name)
	if err != nil {
		return err
	}
	for _, command := range commands {
		argv := commandArgv(command, args, selfBinary)
		err := execx.Run(ctx, execx.Command{
			Argv: argv,
			Dir:  root,
			Env:  env,
		}, execx.Streams{
			In:  bytes.NewReader(stdin),
			Out: streams.Out,
			Err: streams.Err,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// DispatchNative runs an installed wrapper's commands in the invoking working
// directory. It inherits the current environment and connects the supplied
// streams directly, so the child sees Git's own stdin and stdout without any
// buffering, replay, or Outgit encoding. A nonzero child status is returned as
// the wrapper's status; only setup and launch failures return an error.
func DispatchNative(ctx context.Context, cfg config.Config, name string, args []string, selfBinary string, streams cli.Streams) (int, error) {
	commands, err := configuredCommands(cfg, name)
	if err != nil {
		return 0, err
	}
	for _, command := range commands {
		status, err := runNative(ctx, commandArgv(command, args, selfBinary), nativeEnv(name, command), streams)
		if err != nil {
			return 0, err
		}
		if status != 0 {
			return status, nil
		}
	}
	return 0, nil
}

// nativeEnv scopes the pre-commit transaction marker to the direct literal Run
// on Staged child. Every other command inherits the unchanged environment.
func nativeEnv(hook string, command []string) []string {
	if hook != "pre-commit" || !IsDirectRunOnStaged(command) {
		return nil
	}
	return append(os.Environ(), "OUTGIT_INTERNAL_PRE_COMMIT=1")
}

func runNative(ctx context.Context, argv, env []string, streams cli.Streams) (int, error) {
	child := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if env != nil {
		child.Env = env
	}
	child.Stdin, child.Stdout, child.Stderr = streams.In, streams.Out, streams.Err
	err := child.Run()
	if err == nil {
		return 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return processExitCode(exit.ProcessState), nil
	}
	return 0, err
}

func configuredCommands(cfg config.Config, name string) ([][]string, error) {
	if !config.IsHookName(name) {
		return nil, &cli.UsageError{Err: fmt.Errorf("hook %q is not an ordinary configured hook", name)}
	}
	commands, ok := cfg.Hooks[name]
	if !ok {
		return nil, &cli.UsageError{Err: fmt.Errorf("hook %q is not configured", name)}
	}
	for i, command := range commands {
		if err := config.ValidateHookCommand(command); err != nil {
			return nil, &cli.UsageError{Err: fmt.Errorf("hook %q command %d: %w", name, i, err)}
		}
	}
	return commands, nil
}

func commandArgv(command, args []string, selfBinary string) []string {
	argv := spliceArgs(command, args)
	if selfBinary != "" && command[0] == OutgitExecutable {
		argv[0] = selfBinary
	}
	return argv
}

// spliceArgs substitutes every whole "{args}" element with the forwarded
// arguments. All other elements are copied literally.
func spliceArgs(command, args []string) []string {
	argv := make([]string, 0, len(command)+len(args))
	for _, element := range command {
		if element == "{args}" {
			argv = append(argv, args...)
			continue
		}
		argv = append(argv, element)
	}
	return argv
}
