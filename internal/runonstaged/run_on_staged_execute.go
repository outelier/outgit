package runonstaged

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/outelier/core/execx"
)

// Task status values reported by runTasks. They are stable because they are
// serialized by the run-on-staged JSON summary.
const (
	StatusPassed   = "passed"
	StatusFailed   = "failed"
	StatusCanceled = "canceled"
)

// maxBufferedLine bounds the per-stream memory used while assembling a line.
// A line that fits is written atomically; a longer unterminated line is
// streamed in bounded chunks so a runaway child cannot grow memory without
// limit.
const maxBufferedLine = 64 << 10

// TaskSummary is the public execution result for one planned task. The order
// of the slice returned by runTasks always follows the task declaration order.
type TaskSummary struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
}

// TaskError reports the first orchestration failure without repeating child
// stderr (already streamed to the caller) and without exposing task
// environment values. Raw exec error text is deliberately not echoed; Unwrap
// keeps the underlying cause available for errors.Is/As checks.
type TaskError struct {
	Name    string
	Command string
	Code    int
	cause   error
}

func (e *TaskError) Error() string {
	switch {
	case e.Code != 0:
		return fmt.Sprintf("task %q failed: %s exited with status %d", e.Name, e.Command, e.Code)
	case e.cause != nil && e.Command != "":
		return fmt.Sprintf("task %q failed: %s could not run", e.Name, e.Command)
	default:
		return fmt.Sprintf("task %q failed", e.Name)
	}
}

func (e *TaskError) Unwrap() error { return e.cause }

const (
	taskPending = iota
	taskRunning
	taskDone
)

// runControl is the worker-boundary failure latch. A worker publishes the
// first non-cancellation failure and cancels the shared context before its
// completion reaches the scheduler queue, so a queued success cannot make the
// scheduler launch new work after a failure is already known. cancel is
// required: runTasks always derives it from the shared context.
type runControl struct {
	mu       sync.Mutex
	stopped  bool
	firstErr error
	cancel   context.CancelFunc
}

func (c *runControl) fail(taskErr *TaskError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	c.stopped = true
	c.firstErr = taskErr
	c.cancel()
}

func (c *runControl) isStopped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped
}

func (c *runControl) err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.firstErr
}

// runTasks executes every planned task using execx.Run, never a shell. Tasks
// whose matched sets intersect are serialized in declaration order; disjoint
// tasks may run concurrently up to concurrency. After the first failure no new
// task is launched, the shared cancellation context stops running children,
// and every started task is joined before returning. Both output streams are
// line-prefixed with the task name and written through one shared mutex at
// line granularity so a single writer stays race-free and line-atomic.
func runTasks(ctx context.Context, tasks []PlannedTask, concurrency int, stdout, stderr io.Writer) ([]TaskSummary, error) {
	if concurrency < 1 {
		concurrency = 1
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	summaries := make([]TaskSummary, len(tasks))
	for i, task := range tasks {
		// Never-started tasks keep the canceled status, matching the plan.
		summaries[i] = TaskSummary{Name: task.Name, Status: StatusCanceled}
	}
	if len(tasks) == 0 {
		return summaries, nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	control := &runControl{cancel: cancel}

	var writeMu sync.Mutex
	state := make([]int, len(tasks))
	done := make(chan taskResult, len(tasks))
	running := 0

	launch := func(index int) {
		state[index] = taskRunning
		running++
		task := tasks[index]
		out := newLineWriter(&writeMu, stdout, task.Name)
		errOut := newLineWriter(&writeMu, stderr, task.Name)
		command := ""
		if len(task.Commands) > 0 {
			command = commandName(task.Commands[0])
		}
		go func() {
			started := time.Now()
			failure := runTask(runCtx, task, out, errOut)
			if flushErr := out.Flush(); failure == nil && flushErr != nil {
				failure = &taskFailure{command: command, cause: flushErr}
			}
			if flushErr := errOut.Flush(); failure == nil && flushErr != nil {
				failure = &taskFailure{command: command, cause: flushErr}
			}
			if taskStatus(failure) == StatusFailed {
				// Latch at the worker boundary before queueing the result.
				control.fail(newTaskError(task, failure))
			}
			done <- taskResult{index: index, err: failure, duration: time.Since(started)}
		}()
	}

	for {
		for running < concurrency && ctx.Err() == nil && !control.isStopped() {
			next := -1
			for i := range tasks {
				if state[i] == taskPending && readyToLaunch(state, tasks, i) {
					next = i
					break
				}
			}
			if next < 0 {
				break
			}
			launch(next)
		}
		// Readiness depends only on earlier declarations, so when nothing is
		// running and the run has not stopped, no pending task can remain.
		if running == 0 {
			break
		}

		result := <-done
		running--
		state[result.index] = taskDone
		status := taskStatus(result.err)
		summaries[result.index].Status = status
		summaries[result.index].DurationMS = result.duration.Milliseconds()
		if status == StatusFailed {
			// Idempotent fallback; normally the worker already latched.
			control.fail(newTaskError(tasks[result.index], result.err))
		}
	}

	if err := control.err(); err != nil {
		return summaries, err
	}
	if err := ctx.Err(); err != nil {
		return summaries, err
	}
	return summaries, nil
}

type taskResult struct {
	index    int
	err      *taskFailure
	duration time.Duration
}

// readyToLaunch reports whether every earlier task whose matched set intersects
// this task has completed. This preserves declaration order for overlapping
// tasks, including tasks without a {files} placeholder, while leaving disjoint
// tasks free to run concurrently.
func readyToLaunch(state []int, tasks []PlannedTask, index int) bool {
	for earlier := 0; earlier < index; earlier++ {
		if state[earlier] == taskDone {
			continue
		}
		if matchedOverlap(tasks[earlier].Matched, tasks[index].Matched) {
			return false
		}
	}
	return true
}

func matchedOverlap(left, right map[string]struct{}) bool {
	for path := range left {
		if _, exists := right[path]; exists {
			return true
		}
	}
	return false
}

func taskStatus(failure *taskFailure) string {
	switch {
	case failure == nil:
		return StatusPassed
	case errors.Is(failure, context.Canceled), errors.Is(failure, context.DeadlineExceeded):
		return StatusCanceled
	default:
		return StatusFailed
	}
}

func runTask(ctx context.Context, task PlannedTask, out, errOut *lineWriter) *taskFailure {
	for _, argv := range task.Commands {
		if err := ctx.Err(); err != nil {
			return &taskFailure{command: commandName(argv), cause: err}
		}
		// execx.Run merges Env over the inherited process environment. Plan.Env
		// is already the full effective environment, so the overlay is
		// idempotent while still allowing nil for direct callers/tests.
		err := execx.Run(ctx, execx.Command{
			Argv: argv,
			Dir:  task.Cwd,
			Env:  task.Env,
		}, execx.Streams{Out: out, Err: errOut})
		if err != nil {
			return &taskFailure{command: commandName(argv), cause: err}
		}
	}
	return nil
}

func commandName(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return argv[0]
}

// taskFailure keeps which executable failed private to the scheduler while
// exposing the underlying cause to errors.Is/As without echoing raw error text.
type taskFailure struct {
	command string
	cause   error
}

func (e *taskFailure) Error() string {
	var exitErr *execx.ExitError
	if errors.As(e.cause, &exitErr) {
		return fmt.Sprintf("%s exited with status %d", e.command, exitErr.Code)
	}
	if e.command == "" {
		return "command could not run"
	}
	return fmt.Sprintf("%s could not run", e.command)
}

func (e *taskFailure) Unwrap() error { return e.cause }

// newTaskError builds the public orchestration failure. Callers only pass the
// scheduler-private *taskFailure, so the command name is read directly instead
// of re-discovering the type through errors.As.
func newTaskError(task PlannedTask, failure *taskFailure) *TaskError {
	taskErr := &TaskError{Name: task.Name, Command: failure.command, cause: failure}
	var exitErr *execx.ExitError
	if errors.As(failure, &exitErr) {
		taskErr.Code = exitErr.Code
	}
	return taskErr
}

// lineWriter prefixes every line with the task name. A complete line is
// buffered only up to maxBufferedLine and then written under the shared mutex,
// so the underlying writer receives atomic lines without unbounded memory for
// a runaway unterminated line. Flush emits any remainder verbatim, preserving
// a final line that has no newline.
type lineWriter struct {
	mu        *sync.Mutex
	out       io.Writer
	prefix    []byte
	buf       []byte
	lineStart bool
}

func newLineWriter(mu *sync.Mutex, out io.Writer, name string) *lineWriter {
	return &lineWriter{mu: mu, out: out, prefix: []byte("[" + name + "] "), lineStart: true}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	consumed := 0
	for len(p) > 0 {
		space := maxBufferedLine - len(w.buf)
		take := len(p)
		if take > space {
			take = space
		}
		if index := bytes.IndexByte(p[:take], '\n'); index >= 0 {
			take = index + 1
			w.buf = append(w.buf, p[:take]...)
			if err := w.emit(w.buf, true); err != nil {
				return consumed, err
			}
			w.buf = nil
		} else {
			w.buf = append(w.buf, p[:take]...)
			if len(w.buf) >= maxBufferedLine {
				if err := w.emit(w.buf, false); err != nil {
					return consumed, err
				}
				w.buf = nil
			}
		}
		p = p[take:]
		consumed += take
	}
	return consumed, nil
}

func (w *lineWriter) Flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	line := w.buf
	w.buf = nil
	return w.emit(line, false)
}

func (w *lineWriter) emit(chunk []byte, complete bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lineStart {
		if err := writeAll(w.out, w.prefix); err != nil {
			return err
		}
	}
	if err := writeAll(w.out, chunk); err != nil {
		return err
	}
	w.lineStart = complete
	return nil
}

func writeAll(w io.Writer, p []byte) error {
	n, err := w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	return err
}
