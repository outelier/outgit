package recover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

func Recover(ctx context.Context, repo gitx.Repository, dryRun bool, out io.Writer) error {
	result, err := txn.Recover(ctx, repo, dryRun)
	var message string
	switch result.State {
	case "none":
		message = "No transaction to recover."
	case "committed":
		message = "Transaction finalized."
	case "restored":
		message = "Transaction restored."
	default:
		message = "Recovery required; no unverified changes were applied."
	}
	if dryRun {
		message = fmt.Sprintf("Dry run: %s\nA dry run does not acquire the lease or write anything. A real run must acquire the lease and recheck the evidence.", message)
	}
	_, writeErr := fmt.Fprintln(out, message)
	return errors.Join(err, writeErr)
}

func JSON(ctx context.Context, repo gitx.Repository, dryRun bool, out io.Writer) error {
	result, err := txn.Recover(ctx, repo, dryRun)
	return errors.Join(err, json.NewEncoder(out).Encode(result))
}
