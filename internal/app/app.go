package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/hooks"
)

type App struct {
	version         string
	hooksPath       func(context.Context, gitx.Repository) ([]byte, error)
	executable      func() (string, error)
	stdinIsTerminal terminalChecker
	dispatch        hookDispatch
	nativeDispatch  nativeHookDispatch
	wrapperInvoked  func() bool
}

func New(version string) cli.App {
	return newApp(version)
}

func newApp(version string) *App {
	return &App{
		version:         version,
		hooksPath:       queryHooksPath,
		executable:      os.Executable,
		stdinIsTerminal: defaultStdinIsTerminal,
		dispatch:        hooks.Dispatch,
		nativeDispatch:  hooks.DispatchNative,
		wrapperInvoked:  defaultWrapperInvocation,
	}
}

func (a *App) Name() string { return "outgit" }

func (a *App) Version() string { return a.version }

func (a *App) ConfigStem() string { return "outgit" }

func (a *App) StarterConfig() []byte { return config.Starter() }

func (a *App) ValidateConfig(section []byte, workDir string) error {
	root := workDir
	if repository, err := gitx.Discover(context.Background(), workDir); err == nil {
		root = repository.Root
	}
	_, err := config.Decode(section, root)
	return err
}

func (a *App) Doctor(ctx context.Context, inv cli.Invocation) (cli.Report, error) {
	report := cli.Report{Checks: make([]cli.Check, 0, 3)}
	repository, err := gitx.Discover(ctx, inv.CWD)
	if err != nil {
		report.Checks = append(report.Checks, cli.Check{Name: "git", Status: "fail", Detail: "repository unavailable"})
		return report, nil
	}
	report.Checks = append(report.Checks, cli.Check{Name: "git", Status: "pass"})

	if _, err := config.LoadAt(inv.CWD, inv.ConfigPath, repository.Root); err != nil {
		report.Checks = append(report.Checks, cli.Check{Name: "config", Status: "fail", Detail: "configuration unavailable"})
	} else {
		report.Checks = append(report.Checks, cli.Check{Name: "config", Status: "pass"})
	}

	hooksOutput, err := a.hooksPath(ctx, repository)
	if err != nil {
		report.Checks = append(report.Checks, cli.Check{Name: "hooks", Status: "fail", Detail: "hooks path unavailable"})
	} else {
		path := hooks.TrimGitLine(string(hooksOutput), runtime.GOOS == "windows")
		info, statErr := os.Stat(path)
		switch {
		case statErr == nil && info.IsDir():
			report.Checks = append(report.Checks, cli.Check{Name: "hooks", Status: "pass"})
		case os.IsNotExist(statErr):
			// A missing hooks directory is valid before hook bootstrap.
			report.Checks = append(report.Checks, cli.Check{Name: "hooks", Status: "pass"})
		default:
			report.Checks = append(report.Checks, cli.Check{Name: "hooks", Status: "fail", Detail: "hooks path is not a directory"})
		}
	}
	return report, nil
}

func (a *App) Run(ctx context.Context, inv cli.Invocation) error {
	if len(inv.Args) > 0 {
		switch inv.Args[0] {
		case "run-on-staged":
			return a.runOnStaged(ctx, inv)
		case "recover":
			return runRecovery(ctx, inv)
		}
	}
	if len(inv.Args) < 2 || inv.Args[0] != "hooks" {
		return &cli.UsageError{Err: errors.New("unknown outgit command")}
	}
	if inv.Args[1] == "run" {
		return a.runHook(ctx, inv)
	}
	if inv.Args[1] == "status" {
		if len(inv.Args) != 2 {
			return &cli.UsageError{Err: errors.New("invalid hooks status arguments")}
		}
		if inv.DryRun {
			return &cli.UsageError{Err: errors.New("hooks status does not support --dry-run")}
		}
		repository, err := gitx.Discover(ctx, inv.CWD)
		if err != nil {
			return err
		}
		statuses, err := (hooks.Store{Repo: &repository}).Status(ctx)
		if err != nil {
			return hookError(err)
		}
		return writeStatuses(inv, statuses)
	}
	if inv.Args[1] != "install" && inv.Args[1] != "uninstall" {
		return &cli.UsageError{Err: errors.New("unknown hooks command")}
	}

	install := inv.Args[1] == "install"
	names, err := parseHookNames(inv.Args[2:])
	if err != nil {
		return err
	}
	repository, err := gitx.Discover(ctx, inv.CWD)
	if err != nil {
		return err
	}
	store := hooks.Store{Repo: &repository}
	if !install {
		if inv.DryRun {
			selected := names
			if len(selected) == 0 {
				selected, err = store.PreviewRegistered(ctx)
				if err != nil {
					return hookError(err)
				}
			}
			return writeDryRun(inv, inv.Args[1], selected)
		}
		if len(names) == 0 {
			statuses, statusErr := store.Status(ctx)
			if statusErr != nil {
				return hookError(statusErr)
			}
			names = ownedHookNames(statuses)
		}
		statuses, err := store.Uninstall(ctx, names)
		if err != nil {
			return hookError(err)
		}
		return writeStatuses(inv, statuses)
	}

	loaded, err := config.LoadAt(inv.CWD, inv.ConfigPath, repository.Root)
	if err != nil {
		return &cli.UsageError{Err: errors.New("configuration error")}
	}
	if len(names) == 0 {
		names = loaded.HookNames()
	} else {
		for _, name := range names {
			if _, ok := loaded.Hooks[name]; !ok {
				return &cli.UsageError{Err: errors.New("hook is not configured")}
			}
		}
	}
	cleanup := cleanupFromConfig(loaded, names)
	if inv.DryRun {
		planned := slices.Clone(names)
		if cleanup && !slices.Contains(planned, hooks.PostCommitHook) {
			planned = append(planned, hooks.PostCommitHook)
		}
		return writeDryRun(inv, inv.Args[1], planned)
	}
	binary, err := a.executable()
	if err != nil {
		return err
	}
	statuses, err := store.Install(ctx, names, binary, cleanup)
	if err != nil {
		return hookError(err)
	}
	return writeStatuses(inv, statuses)
}

func ownedHookNames(statuses []hooks.Status) []string {
	var names []string
	for _, status := range statuses {
		if status.Owned {
			names = append(names, status.Name)
		}
	}
	return names
}

// cleanupFromConfig recognizes only the documented direct literal command.
func cleanupFromConfig(cfg config.Config, names []string) bool {
	if len(names) == 0 || !slices.Contains(names, "pre-commit") {
		return false
	}
	for _, command := range cfg.Hooks["pre-commit"] {
		if hooks.IsDirectRunOnStaged(command) {
			return true
		}
	}
	return false
}

type statusEnvelope struct {
	SchemaVersion int            `json:"schema_version"`
	Hooks         []hooks.Status `json:"hooks"`
}

func writeStatuses(inv cli.Invocation, statuses []hooks.Status) error {
	if statuses == nil {
		statuses = []hooks.Status{}
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name })
	if inv.JSON {
		return json.NewEncoder(inv.Streams.Out).Encode(statusEnvelope{SchemaVersion: 1, Hooks: statuses})
	}
	if !inv.Quiet {
		for _, status := range statuses {
			if _, err := fmt.Fprintf(inv.Streams.Err, "%s: %s\n", status.Name, status.State); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeDryRun(inv cli.Invocation, action string, names []string) error {
	if names == nil {
		names = []string{}
	}
	sort.Strings(names)
	if inv.JSON {
		return json.NewEncoder(inv.Streams.Out).Encode(struct {
			SchemaVersion int      `json:"schema_version"`
			Action        string   `json:"action"`
			Hooks         []string `json:"hooks"`
			DryRun        bool     `json:"dry_run"`
		}{1, action, names, true})
	}
	if !inv.Quiet {
		_, err := fmt.Fprintf(inv.Streams.Out, "dry-run: %s hooks: %s (does not inspect or claim file ownership)\n", action, strings.Join(names, ", "))
		return err
	}
	return nil
}

func parseHookNames(args []string) ([]string, error) {
	seen := make(map[string]struct{}, len(args))
	result := make([]string, 0, len(args))
	for _, name := range args {
		if !config.IsHookName(name) {
			return nil, &cli.UsageError{Err: errors.New("invalid hook name")}
		}
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			result = append(result, name)
		}
	}
	sort.Strings(result)
	return result, nil
}

func hookError(err error) error {
	if errors.Is(err, lockx.ErrHeld) {
		return &cli.RecoveryError{Err: err}
	}
	return err
}

func queryHooksPath(ctx context.Context, repository gitx.Repository) ([]byte, error) {
	return repository.Run(ctx, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
}
