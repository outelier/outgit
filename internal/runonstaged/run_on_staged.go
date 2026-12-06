package runonstaged

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"

	"runtime"
	"sort"
	"time"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/runonstaged/txn"
)

// cleanupTimeout bounds the cleanup work (observation and rollback) that must
// finish even after the caller's context has been canceled. The derived context
// is detached from caller cancellation but still bounded so a wedged Git child
// cannot hang Run forever.
const cleanupTimeout = 30 * time.Second

// RunOptions controls one transactional run-on-staged run. DryRun plans but
// never acquires the lease or mutates state. Serial forces one task at a time;
// Concurrency overrides the configured worker count only when positive.
type RunOptions struct {
	DryRun      bool
	Serial      bool
	Scopes      []string
	Concurrency int
	Stdout      io.Writer
	Stderr      io.Writer
}

// Summary is the deterministic result of a run. Files is the scoped staged set,
// Tasks follows plan declaration order, Restaged lists the verified matched
// paths whose effective-index entry actually changed, and RolledBack reports
// a verified restore after a task failure or reconciliation conflict.
type Summary struct {
	Files      []string      `json:"files"`
	Tasks      []TaskSummary `json:"tasks"`
	Restaged   []string      `json:"restaged"`
	RolledBack bool          `json:"rolled_back"`
}

// Run discovers the staged set, plans the configured tasks, and — for a real,
// non-empty run — executes them inside an effective-index transaction.
//
// An empty plan or a dry run is a success that acquires no lease and writes
// nothing. A real run acquires the lease first, revalidates the plan under the
// lease, records the write-ahead snapshot, isolates saved unstaged hunks,
// executes the tasks, observes their output, restages only matched paths,
// restores the isolated hunks, verifies protected state, and finalizes the run.
//
// A task failure (including caller cancellation) is observed after every
// started child has joined. A task failure or reconciliation conflict rolls
// back before restaging; an unproven result retains recovery data.
func Run(ctx context.Context, repo gitx.Repository, cfg config.Config, opts RunOptions) (Summary, error) {
	plan, err := planRun(ctx, repo, cfg, opts)
	if err != nil {
		return Summary{}, err
	}
	summary := Summary{
		Files:    append([]string{}, plan.Files...),
		Tasks:    []TaskSummary{},
		Restaged: []string{},
	}
	if opts.DryRun || len(plan.Tasks) == 0 {
		return summary, nil
	}

	transaction, err := txn.Begin(ctx, repo, newRunID())
	if err != nil {
		return Summary{}, err
	}
	// Close only releases the lease; it never removes recovery data.
	defer func() { _ = transaction.Close() }()

	// Revalidate the read-only plan now that the lease is held. Adopt the fresh
	// plan so Prepare records exactly what the tasks will mutate.
	plan, err = planRun(ctx, repo, cfg, opts)
	if err != nil {
		if rollbackErr := cleanupRollback(ctx, transaction, err); rollbackErr != nil {
			return Summary{}, rollbackErr
		}
		return Summary{}, err
	}
	summary.Files = append([]string{}, plan.Files...)
	if len(plan.Tasks) == 0 {
		if rollbackErr := cleanupRollback(ctx, transaction, nil); rollbackErr != nil {
			return Summary{}, rollbackErr
		}
		return summary, nil
	}

	matched := matchedPaths(plan)
	if err := transaction.Prepare(ctx, matched); err != nil {
		return summary, err
	}
	if err := transaction.IsolateUnstaged(ctx, matched); err != nil {
		return summary, err
	}
	if err := transaction.StartTasks(ctx); err != nil {
		return summary, err
	}

	tasks, taskErr := runTasks(ctx, plan.Tasks, concurrencyFor(cfg, opts), opts.Stdout, opts.Stderr)
	summary.Tasks = tasks

	if taskErr != nil {
		// Every started child has joined. Observe and roll back on a context
		// detached from caller cancellation so a canceled run still restores.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if err := transaction.ObserveTasks(cleanupCtx); err != nil {
			return summary, err
		}
		if err := transaction.Rollback(cleanupCtx, taskErr); err != nil {
			return summary, err
		}
		summary.RolledBack = true
		return summary, taskErr
	}

	if err := transaction.ObserveTasks(ctx); err != nil {
		return summary, err
	}
	if err := transaction.Restage(ctx, matched); err != nil {
		if errors.Is(err, txn.ErrRestoreConflict) || errors.Is(err, txn.ErrEmptyStagedResult) {
			if rollbackErr := cleanupRollback(ctx, transaction, err); rollbackErr != nil {
				return summary, rollbackErr
			}
			summary.RolledBack = true
		}
		return summary, err
	}
	if err := transaction.RestoreUnstaged(ctx); err != nil {
		return summary, err
	}
	if err := transaction.Verify(ctx, matched); err != nil {
		return summary, err
	}
	summary.Restaged = transaction.RestagedPaths()
	if err := transaction.Commit(ctx); err != nil {
		return summary, err
	}
	return summary, nil
}

// cleanupRollback uses a bounded context detached from caller cancellation
// so a canceled run can still restore and clean up when proven safe.
func cleanupRollback(ctx context.Context, transaction *txn.Transaction, cause error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return transaction.Rollback(cleanupCtx, cause)
}

// planRun discovers against the effective index and builds the deterministic
// plan. Discovery must use the same index the transaction will operate on, so a
// process GIT_INDEX_FILE (relative to the worktree root) replaces the repository
// default for the read-only query only.
func planRun(ctx context.Context, repo gitx.Repository, cfg config.Config, opts RunOptions) (Plan, error) {
	files, err := Discover(ctx, discoveryRepository(repo))
	if err != nil {
		return Plan{}, err
	}
	return BuildPlan(ctx, repo, cfg, files, opts.Scopes, opts.Serial, runtime.GOOS)
}

func discoveryRepository(repo gitx.Repository) gitx.Repository {
	repo.IndexPath = txn.EffectiveIndexPath(repo)
	return repo
}

// matchedPaths is the sorted, deduplicated union of every task's matched set.
func matchedPaths(plan Plan) []string {
	set := make(map[string]struct{})
	for _, task := range plan.Tasks {
		for path := range task.Matched {
			set[path] = struct{}{}
		}
	}
	result := make([]string, 0, len(set))
	for path := range set {
		result = append(result, path)
	}
	sort.Strings(result)
	return result
}

func concurrencyFor(cfg config.Config, opts RunOptions) int {
	if opts.Serial {
		return 1
	}
	if opts.Concurrency > 0 {
		return opts.Concurrency
	}
	if cfg.RunOnStaged.Concurrency > 0 {
		return cfg.RunOnStaged.Concurrency
	}
	return 1
}

// newRunID returns a stable-shaped identifier for one transaction. crypto/rand.Read
// never returns an error and always fills the buffer, so there is no error branch.
func newRunID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return "run-" + hex.EncodeToString(raw[:])
}
