package txn

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestComparedIndexUpdateAbortsWithoutPublishing(t *testing.T) {
	for _, kind := range []string{"comparison_refused", "already_reconciled", "no_read_barrier", "git_unavailable", "canceled", "canceled_after_read"} {
		t.Run(kind, func(t *testing.T) {
			f := newPostCommitFixture(t)
			tx := &Transaction{Repo: &f.Repo, Root: f.Root, IndexPath: f.Destination}
			before := fileBytes(t, f.Destination)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			refusal := errors.New("foreign entry")
			if kind == "no_read_barrier" {
				installFakeGit(t, "fail", fakeGitCommand("update-index", "-z", "--index-info"), nil)
			}
			if kind == "git_unavailable" {
				t.Setenv("PATH", t.TempDir())
			}
			if kind == "canceled" {
				cancel()
			}
			err := tx.compareAndUpdateIndex(ctx, func(context.Context) ([]IndexEntry, error) {
				switch kind {
				case "comparison_refused":
					return nil, refusal
				case "already_reconciled":
					return nil, nil
				case "canceled_after_read":
					cancel()
					return []IndexEntry{{Path: postCommitPath, Mode: "100644", OID: f.Formatted}}, nil
				default:
					t.Error("Git did not establish a read barrier")
					return nil, refusal
				}
			})
			switch kind {
			case "comparison_refused":
				if !errors.Is(err, refusal) {
					t.Fatalf("error = %v, want comparison refusal", err)
				}
			case "already_reconciled":
				if err != nil {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, ErrRecoveryRequired) {
					t.Fatalf("error = %v, want recovery required", err)
				}
			}
			if got := fileBytes(t, f.Destination); !bytes.Equal(got, before) {
				t.Fatal("aborted Git writer changed the destination")
			}
			if _, err := os.Lstat(f.Destination + ".lock"); !os.IsNotExist(err) {
				t.Fatalf("Git did not clean up its index lock: %v", err)
			}
		})
	}
}

func TestComparedIndexUpdateCancelsBeforeRead(t *testing.T) {
	f := newPostCommitFixture(t)
	started := filepath.Join(t.TempDir(), "git-started")
	installFakeGit(t, "wait-for-index-abort", fakeGitCommand("update-index", "-z", "--index-info"), map[string]string{fakeGitDriftEnv: started})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-poll.C:
				if _, err := os.Stat(started); err == nil {
					cancel()
					return
				}
			}
		}
	}()
	before := fileBytes(t, f.Destination)
	tx := &Transaction{Repo: &f.Repo, Root: f.Root, IndexPath: f.Destination}
	err := tx.compareAndUpdateIndex(ctx, nil)
	<-watchDone
	if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "before comparison") || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("cancellation while waiting for Git read = %v (context: %v)", err, ctx.Err())
	}
	if !bytes.Equal(before, fileBytes(t, f.Destination)) {
		t.Fatal("invalidated comparison changed the destination")
	}
}

func TestMatchedIndexEntriesRejectsDuplicateStageZeroRecords(t *testing.T) {
	f := newPostCommitFixture(t)
	installFakeGit(t, "duplicate-index-entry", fakeGitCommand("ls-files", "-z", "-s"), nil)
	tx := &Transaction{Repo: &f.Repo, Root: f.Root, IndexPath: f.Destination}
	_, err := tx.matchedIndexEntries(t.Context(), []string{postCommitPath})
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("duplicate index record error = %v", err)
	}
}

func TestGitReadBarrierRequiresCompletedReadOfDestination(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "index")
	for _, trace := range []string{
		"non-JSON diagnostic\n",
		`{"event":"region_enter","category":"index","label":"do_read_index","thread":"main"}`,
		`{"event":"region_leave","category":"not-index","label":"do_read_index","thread":"main"}`,
		`{"event":"region_leave","category":"index","label":"refresh","thread":"main"}`,
		`{"event":"region_leave","category":"index","label":"do_read_index","thread":"worker"}`,
		`{"event":"region_leave","category":"index","label":"do_read_index","thread":"main","msg":"wrong-index"}`,
	} {
		if gitReadIndex(strings.NewReader(trace), path) {
			t.Fatalf("accepted non-barrier %s", trace)
		}
	}
}
