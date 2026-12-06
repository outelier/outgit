package runonstaged

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outelier/core/execx"
)

// TestHelperProcess is the real child process used by the scheduler tests. It
// is inert unless RUN_ON_STAGED_EXECUTE_HELPER is set, which only the test fixtures
// set through PlannedTask.Env.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("RUN_ON_STAGED_EXECUTE_HELPER") != "1" {
		return
	}
	args := schedulerHelperArgs(os.Args)
	if len(args) == 0 {
		os.Exit(2)
	}
	switch args[0] {
	case "emit":
		if len(args) < 3 {
			os.Exit(2)
		}
		switch args[1] {
		case "out":
			helperFprintln(os.Stdout, args[2])
		case "err":
			helperFprintln(os.Stderr, args[2])
		case "both":
			helperFprintln(os.Stdout, args[2])
			helperFprintln(os.Stderr, args[2])
		default:
			os.Exit(2)
		}
	case "emit-lines":
		count, err := strconv.Atoi(args[1])
		if err != nil {
			os.Exit(2)
		}
		label := args[2]
		for i := 0; i < count; i++ {
			helperFprintf(os.Stdout, "%s-out-%03d\n", label, i)
			helperFprintf(os.Stderr, "%s-err-%03d\n", label, i)
		}
	case "no-final-newline":
		helperFprint(os.Stdout, args[1])
		helperFprint(os.Stderr, args[1])
	case "mark":
		if err := os.WriteFile(args[1], []byte("started"), 0o600); err != nil {
			os.Exit(1)
		}
		helperFprintln(os.Stdout, args[2])
	case "ready-wait":
		if err := os.WriteFile(args[1], []byte("ready"), 0o600); err != nil {
			os.Exit(1)
		}
		if !schedulerHelperWait(args[2]) {
			helperFprintln(os.Stderr, "barrier timeout")
			os.Exit(1)
		}
	case "ready-wait-end":
		if err := os.WriteFile(args[1], []byte("ready"), 0o600); err != nil {
			os.Exit(1)
		}
		if !schedulerHelperWait(args[2]) {
			helperFprintln(os.Stderr, "barrier timeout")
			os.Exit(1)
		}
		if err := os.WriteFile(args[3], []byte("end"), 0o600); err != nil {
			os.Exit(1)
		}
	case "require-end":
		if err := os.WriteFile(args[3], []byte("started"), 0o600); err != nil {
			os.Exit(1)
		}
		if _, err := os.Stat(args[1]); err != nil {
			_ = os.WriteFile(args[2], []byte("overlap"), 0o600)
		}
		helperFprintln(os.Stdout, "started")
	case "wait-file-fail":
		if !schedulerHelperWait(args[1]) {
			helperFprintln(os.Stderr, "barrier timeout")
			os.Exit(1)
		}
		helperFprintln(os.Stderr, args[2])
		os.Exit(7)
	case "env":
		helperFprintln(os.Stdout, os.Getenv(args[1]))
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func helperFprint(w io.Writer, args ...any) {
	if _, err := fmt.Fprint(w, args...); err != nil {
		os.Exit(1)
	}
}

func helperFprintln(w io.Writer, args ...any) {
	if _, err := fmt.Fprintln(w, args...); err != nil {
		os.Exit(1)
	}
}

func helperFprintf(w io.Writer, format string, args ...any) {
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		os.Exit(1)
	}
}

func schedulerHelperArgs(args []string) []string {
	for i, arg := range args {
		if arg == "--" && i+1 < len(args) {
			return args[i+1:]
		}
	}
	return nil
}

func schedulerHelperWait(path string) bool {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

func schedulerSet(paths ...string) map[string]struct{} {
	if len(paths) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		set[path] = struct{}{}
	}
	return set
}

func schedulerHelperTask(t *testing.T, name string, matched, env []string, mode string, args ...string) PlannedTask {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{exe, "-test.run=^TestHelperProcess$", "--", mode}
	argv = append(argv, args...)
	return PlannedTask{
		Name:     name,
		Env:      append([]string{"RUN_ON_STAGED_EXECUTE_HELPER=1"}, env...),
		Commands: [][]string{argv},
		Matched:  schedulerSet(matched...),
	}
}

type schedulerResult struct {
	summaries []TaskSummary
	err       error
}

func schedulerStart(ctx context.Context, tasks []PlannedTask, concurrency int, stdout, stderr *bytes.Buffer) <-chan schedulerResult {
	done := make(chan schedulerResult, 1)
	go func() {
		var out, errOut = stdout, stderr
		if out == nil {
			out = &bytes.Buffer{}
		}
		if errOut == nil {
			errOut = &bytes.Buffer{}
		}
		summaries, err := runTasks(ctx, tasks, concurrency, out, errOut)
		done <- schedulerResult{summaries: summaries, err: err}
	}()
	return done
}

func schedulerAwait(t *testing.T, done <-chan schedulerResult) schedulerResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(15 * time.Second):
		t.Fatal("runTasks did not return")
		return schedulerResult{}
	}
}

func schedulerWaitFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	if !schedulerWaitFileOrTimeout(path, timeout) {
		t.Fatalf("timed out waiting for %s", path)
	}
}

func schedulerWaitFileOrTimeout(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func schedulerWriteFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("release"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func schedulerFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestRunTasksDeclarationOrderStatusesAndPrefixes(t *testing.T) {
	tasks := []PlannedTask{
		schedulerHelperTask(t, "one", nil, nil, "emit", "out", "alpha"),
		schedulerHelperTask(t, "two", nil, nil, "emit", "err", "beta"),
		schedulerHelperTask(t, "three", nil, nil, "emit", "both", "gamma"),
	}
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), tasks, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"one", "two", "three"}
	if len(summaries) != len(wantNames) {
		t.Fatalf("summaries = %d, want %d", len(summaries), len(wantNames))
	}
	for i, want := range wantNames {
		if summaries[i].Name != want {
			t.Fatalf("summary %d name = %q, want %q", i, summaries[i].Name, want)
		}
		if summaries[i].Status != StatusPassed {
			t.Fatalf("summary %d status = %q, want %q", i, summaries[i].Status, StatusPassed)
		}
		if summaries[i].DurationMS < 0 {
			t.Fatalf("summary %d duration = %d", i, summaries[i].DurationMS)
		}
	}
	if got, want := stdout.String(), "[one] alpha\n[three] gamma\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got, want := stderr.String(), "[two] beta\n[three] gamma\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

func TestTaskSummaryJSONFieldNames(t *testing.T) {
	encoded, err := json.Marshal(TaskSummary{Name: "build", Status: StatusPassed, DurationMS: 12})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(encoded), `{"name":"build","status":"passed","duration_ms":12}`; got != want {
		t.Fatalf("json = %s, want %s", got, want)
	}
}

func TestRunTasksPreservesUnterminatedLinesOnBothStreams(t *testing.T) {
	task := schedulerHelperTask(t, "tail", nil, nil, "no-final-newline", "unterminated")
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if summaries[0].Status != StatusPassed {
		t.Fatalf("status = %q", summaries[0].Status)
	}
	if got, want := stdout.String(), "[tail] unterminated"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got, want := stderr.String(), "[tail] unterminated"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

func TestRunTasksConcurrentDisjointTasksOverlap(t *testing.T) {
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	readyA := filepath.Join(dir, "ready-a")
	readyB := filepath.Join(dir, "ready-b")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "ready-wait", readyA, release),
		schedulerHelperTask(t, "b", []string{"b.go"}, nil, "ready-wait", readyB, release),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 2, nil, nil)
	schedulerWaitFile(t, readyA, 10*time.Second)
	schedulerWaitFile(t, readyB, 10*time.Second)
	schedulerWriteFile(t, release)
	result := schedulerAwait(t, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
		}
	}
}

func TestRunTasksSerializesIntersectingTasks(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	release := filepath.Join(dir, "release")
	end := filepath.Join(dir, "end")
	started := filepath.Join(dir, "started")
	violation := filepath.Join(dir, "violation")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"shared.go"}, nil, "ready-wait-end", ready, release, end),
		schedulerHelperTask(t, "b", []string{"shared.go"}, nil, "require-end", end, violation, started),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 2, nil, nil)
	schedulerWaitFile(t, ready, 10*time.Second)
	early := schedulerWaitFileOrTimeout(started, 250*time.Millisecond)
	schedulerWriteFile(t, release)
	result := schedulerAwait(t, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if early {
		t.Fatal("intersecting task started while its earlier blocker was still running")
	}
	if schedulerFileExists(violation) {
		t.Fatal("intersecting task observed no completion marker from its blocker")
	}
	if !schedulerFileExists(started) {
		t.Fatal("second intersecting task never started")
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
		}
	}
}

func TestRunTasksConcurrencyOneRunsSerially(t *testing.T) {
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	readyA := filepath.Join(dir, "ready-a")
	readyB := filepath.Join(dir, "ready-b")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "ready-wait", readyA, release),
		schedulerHelperTask(t, "b", []string{"b.go"}, nil, "ready-wait", readyB, release),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 1, nil, nil)
	schedulerWaitFile(t, readyA, 10*time.Second)
	if schedulerWaitFileOrTimeout(readyB, 200*time.Millisecond) {
		t.Fatal("second task started while concurrency was one")
	}
	schedulerWriteFile(t, release)
	result := schedulerAwait(t, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !schedulerFileExists(readyB) {
		t.Fatal("serialized second task never ran")
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
		}
	}
}

func TestRunTasksFailureCancelsRunningAndPending(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	never := filepath.Join(dir, "never")
	startedC := filepath.Join(dir, "started-c")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "ready-wait", ready, never),
		schedulerHelperTask(t, "b", []string{"b.go"}, []string{"SCHED_SECRET=topsecret"}, "wait-file-fail", ready, "boom"),
		schedulerHelperTask(t, "c", []string{"c.go"}, nil, "mark", startedC, "never"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var stdout, stderr bytes.Buffer
	done := schedulerStart(ctx, tasks, 2, &stdout, &stderr)
	result := schedulerAwait(t, done)

	var taskErr *TaskError
	if !errors.As(result.err, &taskErr) {
		t.Fatalf("error = %T %v, want *TaskError", result.err, result.err)
	}
	if taskErr.Name != "b" || taskErr.Code != 7 {
		t.Fatalf("task error = %#v", taskErr)
	}
	if strings.Contains(result.err.Error(), "boom") {
		t.Fatalf("orchestration error duplicated child stderr: %q", result.err)
	}
	if strings.Contains(result.err.Error(), "topsecret") {
		t.Fatalf("orchestration error exposed task environment: %q", result.err)
	}
	if got := strings.Count(stderr.String(), "boom"); got != 1 {
		t.Fatalf("child stderr occurrences = %d, want 1: %q", got, stderr.String())
	}
	if got, want := stderr.String(), "[b] boom\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
	if schedulerFileExists(startedC) {
		t.Fatal("scheduler launched a pending task after failure was known")
	}
	wantStatuses := []string{StatusCanceled, StatusFailed, StatusCanceled}
	for i, want := range wantStatuses {
		if result.summaries[i].Status != want {
			t.Fatalf("%s status = %q, want %q", result.summaries[i].Name, result.summaries[i].Status, want)
		}
	}
	if result.summaries[2].DurationMS != 0 {
		t.Fatalf("never-started duration = %d, want 0", result.summaries[2].DurationMS)
	}
}

func TestRunTasksParentCancellationCancelsAll(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	release := filepath.Join(dir, "release")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "ready-wait", ready, release),
		schedulerHelperTask(t, "b", []string{"b.go"}, nil, "emit", "out", "b"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 1, nil, nil)
	schedulerWaitFile(t, ready, 10*time.Second)
	cancel()
	result := schedulerAwait(t, done)
	if !errors.Is(result.err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", result.err)
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusCanceled {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusCanceled)
		}
	}
}

func TestRunTasksUsesTaskEnvironment(t *testing.T) {
	task := schedulerHelperTask(t, "env-task", nil, []string{"SCHED_ENV=value"}, "env", "SCHED_ENV")
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if summaries[0].Status != StatusPassed {
		t.Fatalf("status = %q", summaries[0].Status)
	}
	if got, want := stdout.String(), "[env-task] value\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunTasksSameWriterPrefixesEveryLineAtomically(t *testing.T) {
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "emit-lines", "100", "a"),
		schedulerHelperTask(t, "b", []string{"b.go"}, nil, "emit-lines", "100", "b"),
	}
	var shared bytes.Buffer
	result, err := runTasks(context.Background(), tasks, 2, &shared, &shared)
	if err != nil {
		t.Fatal(err)
	}
	for _, summary := range result {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q", summary.Name, summary.Status)
		}
	}
	lines := strings.Split(shared.String(), "\n")
	count := 0
	for _, line := range lines {
		if line == "" {
			continue
		}
		count++
		name := ""
		switch {
		case strings.HasPrefix(line, "[a] "):
			name = "a"
		case strings.HasPrefix(line, "[b] "):
			name = "b"
		default:
			t.Fatalf("line lacks a task prefix: %q", line)
		}
		rest := strings.TrimPrefix(line, "["+name+"] ")
		parts := strings.SplitN(rest, "-", 3)
		if len(parts) != 3 || parts[0] != name || (parts[1] != "out" && parts[1] != "err") {
			t.Fatalf("garbled line %q", line)
		}
		if len(parts[2]) != 3 {
			t.Fatalf("garbled index in line %q", line)
		}
		if _, err := strconv.Atoi(parts[2]); err != nil {
			t.Fatalf("garbled index in line %q", line)
		}
	}
	if count != 400 {
		t.Fatalf("line count = %d, want 400", count)
	}
}

func TestRunTasksNonPositiveConcurrencyRunsSerially(t *testing.T) {
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", nil, nil, "emit", "out", "a"),
		schedulerHelperTask(t, "b", nil, nil, "emit", "out", "b"),
	}
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), tasks, 0, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	for _, summary := range summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q", summary.Name, summary.Status)
		}
	}
	if got, want := stdout.String(), "[a] a\n[b] b\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunTasksEmptyPlanReturnsEmptySlice(t *testing.T) {
	summaries, err := runTasks(context.Background(), nil, 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if summaries == nil || len(summaries) != 0 {
		t.Fatalf("summaries = %#v, want non-nil empty slice", summaries)
	}
}

func TestTaskErrorFormattingIsSafe(t *testing.T) {
	cause := errors.New("command missing from PATH=/secret/bin")
	taskErr := &TaskError{Name: "t", Command: "tool", cause: cause}
	if got, want := taskErr.Error(), `task "t" failed: tool could not run`; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	if strings.Contains(taskErr.Error(), "PATH") || strings.Contains(taskErr.Error(), "command missing") {
		t.Fatalf("error exposed raw exec text: %q", taskErr.Error())
	}
	if !errors.Is(taskErr, cause) {
		t.Fatal("TaskError does not unwrap its cause")
	}
	if got, want := (&TaskError{Name: "t", Command: "tool"}).Error(), `task "t" failed`; got != want {
		t.Fatalf("empty error = %q, want %q", got, want)
	}
	if got, want := (&TaskError{Name: "t", Command: "tool", Code: 4}).Error(), `task "t" failed: tool exited with status 4`; got != want {
		t.Fatalf("exit error = %q, want %q", got, want)
	}
}

func TestTaskFailureFormattingOmitsChildStderr(t *testing.T) {
	exit := &taskFailure{command: "tool", cause: &execx.ExitError{Code: 7, Stderr: "secret"}}
	if got, want := exit.Error(), "tool exited with status 7"; got != want {
		t.Fatalf("exit formatting = %q, want %q", got, want)
	}
	if strings.Contains(exit.Error(), "secret") {
		t.Fatalf("exit formatting leaked stderr: %q", exit.Error())
	}
	if got, want := (&taskFailure{cause: errors.New("missing")}).Error(), "command could not run"; got != want {
		t.Fatalf("bare formatting = %q, want %q", got, want)
	}
	if got, want := (&taskFailure{command: "tool", cause: errors.New("missing")}).Error(), "tool could not run"; got != want {
		t.Fatalf("named formatting = %q, want %q", got, want)
	}
}

func TestCommandNameHandlesEmptyArgv(t *testing.T) {
	if got := commandName(nil); got != "" {
		t.Fatalf("commandName(nil) = %q", got)
	}
	if got := commandName([]string{"tool", "arg"}); got != "tool" {
		t.Fatalf("commandName = %q", got)
	}
}

func TestRunTaskHonorsPreCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mu := &sync.Mutex{}
	err := runTask(ctx, PlannedTask{Commands: [][]string{{"tool"}}}, newLineWriter(mu, io.Discard, "t"), newLineWriter(mu, io.Discard, "t"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if got := taskStatus(err); got != StatusCanceled {
		t.Fatalf("status = %q, want %q", got, StatusCanceled)
	}
}

type schedulerErrorWriter struct{ err error }

func (w schedulerErrorWriter) Write([]byte) (int, error) { return 0, w.err }

type schedulerShortWriter struct{}

func (schedulerShortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

type schedulerFailSecondWriter struct {
	err    error
	writes int
}

func (w *schedulerFailSecondWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, w.err
	}
	return len(p), nil
}

func TestRunTasksReportsFlushFailure(t *testing.T) {
	boom := errors.New("flush failed")
	for _, tt := range []struct {
		name string
		out  io.Writer
		err  io.Writer
	}{
		{"stdout", schedulerErrorWriter{err: boom}, io.Discard},
		{"stderr", io.Discard, schedulerErrorWriter{err: boom}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			task := schedulerHelperTask(t, "tail", nil, nil, "no-final-newline", "tail")
			summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, tt.out, tt.err)
			var taskErr *TaskError
			if !errors.As(err, &taskErr) {
				t.Fatalf("error = %T %v, want *TaskError", err, err)
			}
			if summaries[0].Status != StatusFailed {
				t.Fatalf("status = %q, want %q", summaries[0].Status, StatusFailed)
			}
		})
	}
}

func TestLineWriterPropagatesWriteFailures(t *testing.T) {
	mu := &sync.Mutex{}
	boom := errors.New("write failed")
	failing := newLineWriter(mu, schedulerErrorWriter{err: boom}, "t")
	if _, err := failing.Write([]byte("line\n")); !errors.Is(err, boom) {
		t.Fatalf("line write error = %v, want boom", err)
	}
	tail := newLineWriter(mu, schedulerErrorWriter{err: boom}, "t")
	if _, err := tail.Write([]byte("tail")); err != nil {
		t.Fatalf("buffered write error = %v", err)
	}
	if err := tail.Flush(); !errors.Is(err, boom) {
		t.Fatalf("flush error = %v, want boom", err)
	}
	short := newLineWriter(mu, schedulerShortWriter{}, "t")
	if _, err := short.Write([]byte("line\n")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write error = %v, want io.ErrShortWrite", err)
	}
	partial := newLineWriter(mu, schedulerErrorWriter{err: boom}, "t")
	if _, err := partial.Write(bytes.Repeat([]byte("x"), maxBufferedLine)); !errors.Is(err, boom) {
		t.Fatalf("partial flush error = %v, want boom", err)
	}
	chunk := newLineWriter(mu, &schedulerFailSecondWriter{err: boom}, "t")
	if _, err := chunk.Write([]byte("line\n")); !errors.Is(err, boom) {
		t.Fatalf("chunk write error = %v, want boom", err)
	}
}

func TestRunTasksTaskWithoutCommandsIsNoOp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	tasks := []PlannedTask{{Name: "empty", Matched: schedulerSet("a.txt")}}
	summaries, err := runTasks(context.Background(), tasks, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Status != StatusPassed || summaries[0].DurationMS < 0 {
		t.Fatalf("summaries = %#v, want one passed task", summaries)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("output = %q / %q, want empty", stdout.String(), stderr.String())
	}
}

func TestRunControlFirstFailureWins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	control := &runControl{cancel: cancel}
	first := &TaskError{Name: "a"}
	control.fail(first)
	control.fail(&TaskError{Name: "b"})
	if !control.isStopped() {
		t.Fatal("control did not latch stopped")
	}
	if control.err() != first {
		t.Fatalf("first error = %v, want the first failure", control.err())
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("failure did not cancel the shared context")
	}
}

func TestLineWriterBoundsUnterminatedOutput(t *testing.T) {
	var out bytes.Buffer
	writer := newLineWriter(&sync.Mutex{}, &out, "t")
	payload := bytes.Repeat([]byte("x"), maxBufferedLine*3+7)
	n, err := writer.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(payload))
	}
	if out.Len() == 0 {
		t.Fatal("expected oversized unterminated output to stream before Flush")
	}
	if len(writer.buf) > maxBufferedLine {
		t.Fatalf("buffered %d bytes, want at most %d", len(writer.buf), maxBufferedLine)
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	want := append([]byte("[t] "), payload...)
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("content length = %d, want %d", out.Len(), len(want))
	}
}
