//go:build darwin || linux

package txn

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/outelier/core/gitx"
)

// Run serially, keeping the descriptor limit lowered only around pipe setup.
func TestComparedIndexUpdatePipeFailure(t *testing.T) {
	for _, mode := range []string{"stdin", "stderr"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			repo := gitx.Repository{Root: root, GitDir: root, IndexPath: filepath.Join(root, "index")}
			tx := &Transaction{Repo: &repo, Root: root, IndexPath: repo.IndexPath}
			// Initialize instrumentation before creating the descriptor fault.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := tx.compareAndUpdateIndex(ctx, nil); !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("canceled comparison = %v", err)
			}
			var original syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &original); err != nil {
				t.Fatal(err)
			}
			limited := original
			limited.Cur = min(limited.Cur, 128)
			if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limited); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &original); err != nil {
					t.Error(err)
				}
			}()
			var files []*os.File
			defer func() {
				for _, f := range files {
					_ = f.Close()
				}
			}()
			for {
				file, err := os.Open(os.DevNull)
				if errors.Is(err, syscall.EMFILE) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				files = append(files, file)
			}
			if mode == "stderr" {
				// Leave room for stdin's pipe, but not for a second pipe.
				for range 2 {
					if err := files[len(files)-1].Close(); err != nil {
						t.Fatal(err)
					}
					files = files[:len(files)-1]
				}
			}
			if err := tx.compareAndUpdateIndex(t.Context(), nil); !errors.Is(err, syscall.EMFILE) {
				t.Fatalf("%s pipe error = %v, want EMFILE", mode, err)
			}
		})
	}
}
