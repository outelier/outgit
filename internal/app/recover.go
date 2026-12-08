package app

import (
	"context"
	"errors"
	"io"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/recover"
)

func runRecovery(ctx context.Context, inv cli.Invocation) error {
	if len(inv.Args) != 2 {
		return &cli.UsageError{Err: errors.New("run-on-staged recover does not accept arguments")}
	}
	repo, err := gitx.Discover(ctx, inv.CWD)
	if err != nil {
		return err
	}
	if inv.JSON {
		return runOnStagedRunError(recover.JSON(ctx, repo, inv.DryRun, inv.Streams.Out))
	}
	out := inv.Streams.Out
	if inv.Quiet {
		out = io.Discard
	}
	return runOnStagedRunError(recover.Recover(ctx, repo, inv.DryRun, out))
}
