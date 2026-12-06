package hooks

import (
	"bytes"
	"context"
	"fmt"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/execx"
	"github.com/outelier/outgit/internal/config"
)

// OutgitExecutable is the literal hook-command executable that an installed
// wrapper resolves to the binary it already started.
const OutgitExecutable = "outgit"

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
	if !config.IsHookName(name) {
		return &cli.UsageError{Err: fmt.Errorf("hook %q is not an ordinary configured hook", name)}
	}
	commands, ok := cfg.Hooks[name]
	if !ok {
		return &cli.UsageError{Err: fmt.Errorf("hook %q is not configured", name)}
	}
	for i, command := range commands {
		if err := config.ValidateHookCommand(command); err != nil {
			return &cli.UsageError{Err: fmt.Errorf("hook %q command %d: %w", name, i, err)}
		}
	}
	for _, command := range commands {
		argv := spliceArgs(command, args)
		if selfBinary != "" && command[0] == OutgitExecutable {
			argv[0] = selfBinary
		}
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
