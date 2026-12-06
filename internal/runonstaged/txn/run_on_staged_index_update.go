package txn

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// update-index attempts Git's own lock before reading the index and will never
// publish after a failed lock attempt. Trace2 signals the read, not ownership.
// Keep stdin blocked until after the comparison, so the only successful writer
// is the process whose lock protects both the index read and the update.
func (t *Transaction) compareAndUpdateIndex(ctx context.Context, compare func(context.Context) ([]IndexEntry, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return recoveryf("Git index update canceled before start: %v", ctx.Err())
	}
	// Give Git time to reject input and release its own lock on cancellation
	// before the hard subprocess deadline.
	gitCtx, stopGit := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stopGit()
	cmd := exec.CommandContext(gitCtx, "git", "--no-optional-locks", "-C", t.Root, "update-index", "-z", "--index-info")
	cmd.Dir = t.Root
	cmd.Env = append(cmd.Environ(), "GIT_DIR="+t.Repo.GitDir, "GIT_WORK_TREE="+t.Root, "GIT_INDEX_FILE="+t.IndexPath,
		"GIT_TERMINAL_PROMPT=0", "GIT_TRACE2_EVENT=1", "GIT_TRACE2_EVENT_NESTING=10")
	return t.runComparedIndexUpdate(ctx, cmd, compare)
}

func (t *Transaction) runComparedIndexUpdate(ctx context.Context, cmd *exec.Cmd, compare func(context.Context) ([]IndexEntry, error)) error {
	input, trace, err := indexUpdatePipes(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	defer func() { _ = trace.Close() }()
	if err := cmd.Start(); err != nil {
		return recoveryf("start Git index update: %v", err)
	}

	ready := make(chan bool, 1)
	go func() {
		ready <- gitReadIndex(trace, t.IndexPath)
		_, _ = io.Copy(io.Discard, trace)
	}()
	var changes []IndexEntry
	select {
	case seen := <-ready:
		if seen {
			changes, err = compare(ctx)
		} else {
			err = recoveryf("Git did not signal a protected index read; left the index unchanged")
		}
	case <-ctx.Done():
		err = recoveryf("Git index update canceled before comparison: %v", ctx.Err())
	}
	// Empty input can allow Git to publish index-extension changes. A malformed
	// record makes Git abort and clean up its own lock without publishing.
	payload := "!\x00"
	if err == nil && len(changes) != 0 && ctx.Err() == nil {
		var data strings.Builder
		for _, entry := range changes {
			_, _ = fmt.Fprintf(&data, "%s %s\t%s\x00", entry.Mode, entry.OID, entry.Path)
		}
		payload = data.String()
	}
	_, writeErr := io.WriteString(input, payload)
	closeErr := input.Close()
	waitErr := cmd.Wait()
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return recoveryf("Git index comparison or update interrupted: %v", ctx.Err())
	}
	if len(changes) == 0 {
		return nil
	}
	if err := errors.Join(writeErr, closeErr, waitErr); err != nil {
		return recoveryf("Git could not publish the compared index update; inspect the destination and retry after any Git writer finishes: %v", err)
	}
	return nil
}

// indexUpdatePipes opens Git's stdin and trace stderr before it starts, so a
// failure leaves no open pipe behind.
func indexUpdatePipes(cmd *exec.Cmd) (io.WriteCloser, io.ReadCloser, error) {
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	trace, err := cmd.StderrPipe()
	if err != nil {
		_ = input.Close()
		return nil, nil, err
	}
	return input, trace, nil
}

func gitReadIndex(trace io.Reader, index string) bool {
	scanner := bufio.NewScanner(trace)
	for scanner.Scan() {
		var event struct {
			Event    string `json:"event"`
			Category string `json:"category"`
			Label    string `json:"label"`
			Thread   string `json:"thread"`
			Path     string `json:"msg"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) == nil && event.Event == "region_leave" && event.Category == "index" &&
			event.Label == "do_read_index" && event.Thread == "main" && filepath.Clean(event.Path) == index {
			return true
		}
	}
	return false
}
