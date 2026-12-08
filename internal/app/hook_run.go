package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/execx"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/hooks"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

const maxHookStdin = 16 << 20

type hookDispatch func(context.Context, string, config.Config, string, []string, []byte, []string, string, cli.Streams) error

type nativeHookDispatch func(context.Context, config.Config, string, []string, string, cli.Streams) (int, error)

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

// RunInstalledHook is the installed-wrapper entry point. It is separate from
// cli.Run so Git's arguments can never be parsed as Outgit flags or global
// output options, and so the child receives the real process streams.
func RunInstalledHook(ctx context.Context, name string, args []string, streams cli.Streams) int {
	return newApp("").runInstalledHook(ctx, name, args, streams)
}

func (a *App) runInstalledHook(ctx context.Context, name string, args []string, streams cli.Streams) int {
	if os.Getenv("OUTGIT_SKIP_HOOKS") == "1" {
		return cli.ExitOK
	}
	if !config.IsHookName(name) {
		return installedHookFailure(streams, cli.ExitUsage, errors.New("invalid hook name"))
	}
	repository, err := gitx.Discover(ctx, ".")
	if err != nil {
		if worktreeOnlyHook(name) {
			// Git reached the wrapper from metadata without a distinct worktree.
			return cli.ExitOK
		}
		return installedHookFailure(streams, cli.ExitError, err)
	}
	if worktreeOnlyHook(name) && !hasDistinctWorktree(ctx, repository) {
		return cli.ExitOK
	}
	if name == hooks.PostCommitHook {
		return a.runNativePostCommit(ctx, repository, args, streams)
	}
	loaded, err := config.LoadAt(".", "", repository.Root)
	if err != nil {
		return installedHookFailure(streams, cli.ExitUsage, errors.New("configuration error"))
	}
	commands, ok := loaded.Hooks[name]
	if !ok {
		return installedHookFailure(streams, cli.ExitUsage, errors.New("hook is not configured"))
	}
	selfBinary, err := a.installedSelfBinary(name, commands)
	if err != nil {
		return installedHookFailure(streams, cli.ExitError, err)
	}
	dispatch := a.nativeDispatch
	if dispatch == nil {
		dispatch = hooks.DispatchNative
	}
	status, err := dispatch(ctx, loaded, name, args, selfBinary, streams)
	if err != nil {
		var usage *cli.UsageError
		if errors.As(err, &usage) {
			return installedHookFailure(streams, cli.ExitUsage, err)
		}
		return installedHookFailure(streams, cli.ExitError, err)
	}
	return status
}

// worktreeOnlyHook reports whether Git may invoke this wrapper directly from
// its metadata directory. Those runs never load configuration or dispatch.
func worktreeOnlyHook(name string) bool {
	return name == "reference-transaction" || name == "post-index-change"
}

// hasDistinctWorktree rejects the GIT_DIR=. shape where Git reports its own
// metadata directory as the worktree top level.
func hasDistinctWorktree(ctx context.Context, repository gitx.Repository) bool {
	if samePhysicalPath(repository.Root, repository.GitDir) {
		return false
	}
	common, err := repository.Run(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return true
	}
	commonPath := filepath.FromSlash(hooks.TrimGitLine(string(common), runtime.GOOS == "windows"))
	return !samePhysicalPath(repository.Root, commonPath)
}

func samePhysicalPath(a, b string) bool {
	if physical, err := filepath.EvalSymlinks(a); err == nil {
		a = physical
	}
	if physical, err := filepath.EvalSymlinks(b); err == nil {
		b = physical
	}
	return a == b
}

// runNativePostCommit authorizes cleanup from the owned wrapper, reconciles a
// verified handoff from the journal, and only then runs configured commands.
// It never loads YAML before cleanup, so a handoff is not stranded by a broken
// or removed configuration file.
func (a *App) runNativePostCommit(ctx context.Context, repository gitx.Repository, args []string, streams cli.Streams) int {
	store := hooks.Store{Repo: &repository}
	status, err := store.Inspect(ctx, hooks.PostCommitHook)
	if err != nil {
		return installedPostCommitFailure(streams, err)
	}
	if !status.Owned {
		return installedHookFailure(streams, cli.ExitError, errors.New("post-commit hook is not owned by outgit"))
	}
	if status.Internal {
		if err := txn.PostCommit(ctx, repository, os.Getenv("GIT_INDEX_FILE"), func() error {
			return a.verifyPostCommitCleanup(ctx, store)
		}); err != nil {
			if streams.Err != nil {
				_, _ = fmt.Fprintf(streams.Err, "outgit: post-commit cleanup failed: %v\npreserved transaction data is intact; run \"outgit run-on-staged recover\" before retrying\n", err)
			}
			return installedPostCommitFailure(streams, err)
		}
	}
	if !status.Configured {
		return cli.ExitOK
	}
	loaded, err := config.LoadAt(".", "", repository.Root)
	if err != nil {
		return installedHookFailure(streams, cli.ExitUsage, errors.New("configuration error"))
	}
	commands, ok := loaded.Hooks[hooks.PostCommitHook]
	if !ok {
		return installedHookFailure(streams, cli.ExitUsage, errors.New("hook is not configured"))
	}
	selfBinary, err := a.installedSelfBinary(hooks.PostCommitHook, commands)
	if err != nil {
		return installedHookFailure(streams, cli.ExitError, err)
	}
	dispatch := a.nativeDispatch
	if dispatch == nil {
		dispatch = hooks.DispatchNative
	}
	statusCode, err := dispatch(ctx, loaded, hooks.PostCommitHook, args, selfBinary, streams)
	if err != nil {
		var usage *cli.UsageError
		if errors.As(err, &usage) {
			return installedHookFailure(streams, cli.ExitUsage, err)
		}
		return installedHookFailure(streams, cli.ExitError, err)
	}
	return statusCode
}

// verifyPostCommitCleanup rechecks ownership after the handoff has been
// admitted but before any cleanup writes. Keeping it separate makes the
// ownership-change refusal testable with the same store seam used by the
// initial inspection.
func (a *App) verifyPostCommitCleanup(ctx context.Context, store hooks.Store) error {
	rechecked, err := store.Inspect(ctx, hooks.PostCommitHook)
	if err != nil {
		return err
	}
	if !rechecked.Owned || !rechecked.Internal {
		return errors.New("post-commit cleanup ownership changed during the handoff")
	}
	return nil
}

func installedPostCommitFailure(streams cli.Streams, err error) int {
	if errors.Is(err, txn.ErrRecoveryRequired) || errors.Is(err, lockx.ErrHeld) {
		return cli.ExitRecovery
	}
	return installedHookFailure(streams, cli.ExitError, err)
}

func installedHookFailure(streams cli.Streams, code int, err error) int {
	if streams.Err != nil {
		_, _ = fmt.Fprintln(streams.Err, err)
	}
	return code
}

// installedSelfBinary resolves the absolute binary the wrapper started. The
// native entry always runs from a wrapper, so no argv-shape check is needed.
func (a *App) installedSelfBinary(name string, commands [][]string) (string, error) {
	if !hasOutgitExecutable(commands) {
		return "", nil
	}
	binary, err := a.executable()
	if err != nil {
		return "", fmt.Errorf("installed hook %q: literal %q command requires the running binary: %w", name, hooks.OutgitExecutable, err)
	}
	return binary, nil
}

// runHook handles the manual `hooks run` CLI path. It loads the same
// configuration as every other Outgit command, never runs post-commit cleanup,
// and never consults OUTGIT_SKIP_HOOKS; only installed wrappers honor the bypass.
func (a *App) runHook(ctx context.Context, inv cli.Invocation) error {
	name, args, err := parseHookRun(inv.Args[2:])
	if err != nil {
		return err
	}
	if inv.DryRun {
		return &cli.UsageError{Err: errors.New("hooks run does not support --dry-run")}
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

func parseHookRun(args []string) (string, []string, error) {
	if len(args) == 0 {
		return "", nil, &cli.UsageError{Err: errors.New("hooks run requires a hook name")}
	}
	name := args[0]
	if !config.IsHookName(name) {
		return "", nil, &cli.UsageError{Err: errors.New("invalid hook name")}
	}
	return name, args[1:], nil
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
