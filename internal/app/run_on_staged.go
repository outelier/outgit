package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/hooks"
	"github.com/outelier/outgit/internal/runonstaged"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

type runOnStagedOptions struct {
	scopes []string
	serial bool
}

func (a *App) runOnStaged(ctx context.Context, inv cli.Invocation) error {
	options, err := parseRunOnStaged(inv.Args[1:])
	if err != nil {
		return err
	}
	repository, err := gitx.Discover(ctx, inv.CWD)
	if err != nil {
		return err
	}
	if txn.IsLockPath(txn.EffectiveIndexPath(repository)) {
		if err := txn.CheckTemporaryCommitIndex(repository); err != nil {
			return &cli.RecoveryError{Err: err}
		}
		if !inv.DryRun {
			if err := requirePathLimitedHooks(ctx, repository); err != nil {
				return &cli.RecoveryError{Err: err}
			}
		}
	}
	loaded, err := config.LoadAt(inv.CWD, inv.ConfigPath, repository.Root)
	if err != nil {
		return &cli.UsageError{Err: errors.New("configuration error")}
	}
	if inv.DryRun {
		return prepareRunOnStagedPlan(ctx, inv, repository, loaded, options)
	}
	return runOnStagedExecute(ctx, inv, repository, loaded, options)
}

func requirePathLimitedHooks(ctx context.Context, repo gitx.Repository) error {
	store := hooks.Store{Repo: &repo}
	statuses, err := store.Status(ctx)
	if err != nil {
		return err
	}
	var pre, post bool
	for _, status := range statuses {
		pre = pre || status.Name == "pre-commit" && status.Owned
		post = post || status.Name == "post-commit" && status.Owned && status.Internal
	}
	if !pre || !post {
		return errors.New("path-limited Run on Staged requires owned pre-commit and post-commit hooks")
	}
	return nil
}

func prepareRunOnStagedPlan(ctx context.Context, inv cli.Invocation, repository gitx.Repository, loaded config.Config, options runOnStagedOptions) error {
	files, err := runonstaged.Discover(ctx, repository)
	if err != nil {
		return err
	}
	plan, err := runonstaged.BuildPlan(ctx, repository, loaded, files, options.scopes, options.serial, runtime.GOOS)
	if err != nil {
		return runOnStagedRunError(err)
	}
	return writeRunOnStagedPlan(inv, plan)
}

func runOnStagedExecute(ctx context.Context, inv cli.Invocation, repository gitx.Repository, loaded config.Config, options runOnStagedOptions) error {
	summary, runErr := runonstaged.Run(ctx, repository, loaded, runonstaged.RunOptions{
		Serial: options.serial,
		Scopes: options.scopes,
		Stdout: runOnStagedStdout(inv),
		Stderr: inv.Streams.Err,
	})
	if summary.Files != nil {
		if err := writeRunOnStagedSummary(inv, summary); err != nil {
			return err
		}
	}
	if runErr != nil {
		return runOnStagedRunError(runErr)
	}
	return nil
}

// runOnStagedStdout keeps JSON mode's stdout exclusive to the summary by
// routing both child streams to stderr, matching hooks run's stream contract.
func runOnStagedStdout(inv cli.Invocation) io.Writer {
	if inv.JSON {
		return inv.Streams.Err
	}
	return inv.Streams.Out
}

type runOnStagedSummaryView struct {
	SchemaVersion int                       `json:"schema_version"`
	Files         []string                  `json:"files"`
	Tasks         []runonstaged.TaskSummary `json:"tasks"`
	Restaged      []string                  `json:"restaged"`
	RolledBack    bool                      `json:"rolled_back"`
}

func writeRunOnStagedSummary(inv cli.Invocation, summary runonstaged.Summary) error {
	view := runOnStagedSummaryView{
		SchemaVersion: runonstaged.SchemaVersion,
		Files:         append([]string{}, summary.Files...),
		Tasks:         append([]runonstaged.TaskSummary{}, summary.Tasks...),
		Restaged:      append([]string{}, summary.Restaged...),
		RolledBack:    summary.RolledBack,
	}
	if inv.JSON {
		return json.NewEncoder(inv.Streams.Out).Encode(view)
	}
	if inv.Quiet {
		return nil
	}
	if inv.Verbose {
		var diagnostics bytes.Buffer
		for _, task := range view.Tasks {
			_, _ = fmt.Fprintf(&diagnostics, "task %s: %s (%dms)\n", task.Name, task.Status, task.DurationMS)
		}
		if _, err := io.Copy(inv.Streams.Err, &diagnostics); err != nil {
			return err
		}
	}
	var output bytes.Buffer
	_, _ = fmt.Fprintf(&output, "files: %d\n", len(view.Files))
	for _, task := range view.Tasks {
		_, _ = fmt.Fprintf(&output, "task %s: %s\n", task.Name, task.Status)
	}
	for _, path := range view.Restaged {
		_, _ = fmt.Fprintf(&output, "restaged: %s\n", path)
	}
	if view.RolledBack {
		output.WriteString("rolled back\n")
	}
	_, err := io.Copy(inv.Streams.Out, &output)
	return err
}

func runOnStagedRunError(err error) error {
	if errors.Is(err, runonstaged.ErrInvalidPlan) {
		return &cli.UsageError{Err: errors.New("invalid run-on-staged plan")}
	}
	if errors.Is(err, txn.ErrRecoveryRequired) || errors.Is(err, lockx.ErrHeld) {
		return &cli.RecoveryError{Err: err}
	}
	return err
}

func parseRunOnStaged(args []string) (runOnStagedOptions, error) {
	options := runOnStagedOptions{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--serial":
			options.serial = true
		case "--scope":
			if i+1 >= len(args) || args[i+1] == "" {
				return runOnStagedOptions{}, &cli.UsageError{Err: errors.New("--scope requires a value")}
			}
			i++
			options.scopes = append(options.scopes, args[i])
		default:
			return runOnStagedOptions{}, &cli.UsageError{Err: errors.New("unknown run-on-staged argument")}
		}
	}
	return options, nil
}

func writeRunOnStagedPlan(inv cli.Invocation, plan runonstaged.Plan) error {
	if inv.Verbose {
		for _, task := range plan.Tasks {
			if _, err := fmt.Fprintf(inv.Streams.Err, "task %s: cwd=%s files=%d commands=%d\n", task.Name, task.Cwd, len(task.Matched), len(task.Commands)); err != nil {
				return err
			}
		}
		for _, skipped := range plan.Skipped {
			if _, err := fmt.Fprintf(inv.Streams.Err, "skipped %s: %s\n", skipped.Name, skipped.Reason); err != nil {
				return err
			}
		}
	}
	if inv.JSON {
		return json.NewEncoder(inv.Streams.Out).Encode(plan.View())
	}
	if inv.Quiet {
		return nil
	}
	if _, err := fmt.Fprintf(inv.Streams.Out, "files: %d\n", len(plan.Files)); err != nil {
		return err
	}
	for _, task := range plan.Tasks {
		if _, err := fmt.Fprintf(inv.Streams.Out, "task %s (%s): %d file(s)\n", task.Name, task.Cwd, len(task.Matched)); err != nil {
			return err
		}
	}
	for _, skipped := range plan.Skipped {
		if _, err := fmt.Fprintf(inv.Streams.Out, "skipped %s: %s\n", skipped.Name, skipped.Reason); err != nil {
			return err
		}
	}
	return nil
}
