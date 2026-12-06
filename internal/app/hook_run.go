package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/execx"
	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/hooks"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

const maxHookStdin = 16 << 20

type hookDispatch func(context.Context, string, config.Config, string, []string, []byte, []string, string, cli.Streams) error

type terminalChecker func(io.Reader) bool

func defaultStdinIsTerminal(reader io.Reader) bool {
	file, ok := reader.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	return stdinIsTerminal(file.Fd())
}

var defaultDispatch hookDispatch = hooks.Dispatch

// defaultWrapperInvocation reports whether the current process was started in
// the wrapper invocation form. A generated wrapper execs the absolute binary
// with "--" immediately after it, while a manual `outgit hooks run` has no
// terminator in that position, so manual runs keep resolving commands through
// PATH. This is a wrapper-shape discriminator, not an ownership or security
// check.
func defaultWrapperInvocation() bool {
	return wrapperArgv(os.Args)
}

func wrapperArgv(argv []string) bool {
	return len(argv) >= 4 && argv[1] == "--" && argv[2] == "hooks" && argv[3] == "run"
}

// dispatchSelfBinary resolves the binary already started by a wrapper, but only
// when this hook can actually use it. Commands without a literal "outgit"
// executable never incur the lookup. When the hook does contain one and the
// process cannot name its own executable, resolution fails closed instead of
// returning an empty value that would silently fall back to PATH.
func (a *App) dispatchSelfBinary(name string, commands [][]string) (string, error) {
	if !hasOutgitExecutable(commands) {
		return "", nil
	}
	if a.wrapperInvoked == nil || !a.wrapperInvoked() {
		return "", nil
	}
	binary, err := a.executable()
	if err != nil {
		return "", fmt.Errorf("installed hook %q: literal %q command requires the running binary: %w", name, hooks.OutgitExecutable, err)
	}
	return binary, nil
}

func hasOutgitExecutable(commands [][]string) bool {
	for _, command := range commands {
		if len(command) > 0 && command[0] == hooks.OutgitExecutable {
			return true
		}
	}
	return false
}

// runHook handles `hooks run` and the typed internal companion path. The
// direct path loads the same configuration as every other Outgit command and
// never consults OUTGIT_SKIP_HOOKS; only installed wrappers honor that bypass.
func (a *App) runHook(ctx context.Context, inv cli.Invocation) error {
	internal, name, args, err := parseHookRun(inv.Args[2:])
	if err != nil {
		return err
	}
	if inv.DryRun {
		return &cli.UsageError{Err: errors.New("hooks run does not support --dry-run")}
	}
	if internal {
		repo, err := gitx.Discover(ctx, inv.CWD)
		if err != nil {
			return err
		}
		return runOnStagedRunError(txn.PostCommit(ctx, repo, os.Getenv("GIT_INDEX_FILE"), func() error {
			if os.Getenv("OUTGIT_INTERNAL_POST_COMMIT") != "1" {
				return errors.New("post-commit reconciliation requires the owned post-commit wrapper")
			}
			store := hooks.Store{Repo: &repo}
			status, err := store.CompanionStatus(ctx, hooks.CompanionPostCommit)
			if err != nil {
				return err
			}
			if !status.Owned {
				return errors.New("post-commit companion is not owned by outgit")
			}
			return nil
		}))
	}
	repository, err := gitx.Discover(ctx, inv.CWD)
	if err != nil {
		return err
	}
	loaded, err := config.LoadAt(inv.CWD, inv.ConfigPath, repository.Root)
	if err != nil {
		return &cli.UsageError{Err: errors.New("configuration error")}
	}
	if _, ok := loaded.Hooks[name]; !ok {
		return &cli.UsageError{Err: errors.New("hook is not configured")}
	}
	selfBinary, err := a.dispatchSelfBinary(name, loaded.Hooks[name])
	if err != nil {
		return err
	}
	input, err := a.readHookStdin(inv.Streams.In)
	if err != nil {
		return err
	}
	streams := inv.Streams
	if inv.JSON {
		streams.Out = nil
		if streams.Err != nil {
			// execx may copy both child streams concurrently.
			combined := &serializedWriter{writer: streams.Err}
			streams.Out, streams.Err = combined, combined
		}
	}
	err = a.dispatchHook(ctx, repository.Root, loaded, name, args, input, nil, selfBinary, streams)
	var exit *execx.ExitError
	if streams.Err != nil && errors.As(err, &exit) {
		// The child's stderr has already been forwarded. Keep the typed exit without repeating it.
		return &execx.ExitError{Code: exit.Code}
	}
	return err
}

type serializedWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (w *serializedWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(data)
}

func (a *App) dispatchHook(ctx context.Context, root string, cfg config.Config, name string, args []string, stdin []byte, env []string, selfBinary string, streams cli.Streams) error {
	dispatch := a.dispatch
	if dispatch == nil {
		dispatch = defaultDispatch
	}
	return dispatch(ctx, root, cfg, name, args, stdin, env, selfBinary, streams)
}

func parseHookRun(args []string) (bool, string, []string, error) {
	internal := false
	if len(args) > 0 && args[0] == "--internal" {
		internal = true
		args = args[1:]
	}
	if len(args) == 0 {
		return false, "", nil, &cli.UsageError{Err: errors.New("hooks run requires a hook name")}
	}
	name := args[0]
	if internal {
		if name != string(hooks.CompanionPostCommit) {
			return false, "", nil, &cli.UsageError{Err: errors.New("invalid internal hook")}
		}
	} else if !config.IsHookName(name) {
		return false, "", nil, &cli.UsageError{Err: errors.New("invalid hook name")}
	}
	return internal, name, args[1:], nil
}

func (a *App) readHookStdin(reader io.Reader) ([]byte, error) {
	if reader == nil {
		return nil, nil
	}
	checker := a.stdinIsTerminal
	if checker == nil {
		checker = defaultStdinIsTerminal
	}
	if checker(reader) {
		// Never block reading a terminal; hooks get empty input instead.
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxHookStdin+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxHookStdin {
		return nil, &cli.UsageError{Err: errors.New("hook input exceeds 16 MiB")}
	}
	return data, nil
}
