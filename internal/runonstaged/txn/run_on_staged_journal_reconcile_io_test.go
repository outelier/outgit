package txn

// These tests exercise the extracted temporary-file publication, directory
// sync, and platform-decision seams shared by journal.go and reconcile.go. Each
// failure is injected through a per-call interface, so a genuine Write, Sync,
// Close, Chmod, or Rename error reaches the production error path without a
// global override, environment hook, or real filesystem fault.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type stubTempFile struct {
	writeErr error
	syncErr  error
	closeErr error
	closed   bool
}

func (f *stubTempFile) Write(data []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return len(data), nil
}

func (f *stubTempFile) Sync() error { return f.syncErr }

func (f *stubTempFile) Close() error {
	f.closed = true
	return f.closeErr
}

type stubSyncCloser struct {
	syncErr  error
	closeErr error
	closed   bool
}

func (f *stubSyncCloser) Sync() error { return f.syncErr }
func (f *stubSyncCloser) Close() error {
	f.closed = true
	return f.closeErr
}

type stubRestoreFile struct {
	chmodErr  error
	syncErr   error
	closeErr  error
	closed    bool
	chmodPerm os.FileMode
}

func (f *stubRestoreFile) Chmod(mode os.FileMode) error {
	f.chmodPerm = mode
	return f.chmodErr
}

func (f *stubRestoreFile) Sync() error { return f.syncErr }

func (f *stubRestoreFile) Close() error {
	f.closed = true
	return f.closeErr
}

func TestCleanGitPathLinePlatformRules(t *testing.T) {
	t.Parallel()
	base := t.TempDir()

	t.Run("windows trims the carriage return", func(t *testing.T) {
		got, err := cleanGitPathLine(base+"\r\n", "path", "windows")
		if err != nil {
			t.Fatalf("cleanGitPathLine(windows) = %v", err)
		}
		if want := filepath.Clean(base); got != want {
			t.Fatalf("cleanGitPathLine(windows) = %q, want %q", got, want)
		}
	})

	t.Run("posix keeps the carriage return", func(t *testing.T) {
		got, err := cleanGitPathLine(base+"\r\n", "path", "linux")
		if err != nil {
			t.Fatalf("cleanGitPathLine(linux) = %v", err)
		}
		if want := base + "\r"; got != want {
			t.Fatalf("cleanGitPathLine(linux) = %q, want %q", got, want)
		}
	})
}

func TestPublishTempFileReportsEveryStageFailure(t *testing.T) {
	t.Parallel()
	data := []byte("payload\n")

	t.Run("write", func(t *testing.T) {
		dir := t.TempDir()
		tempPath := createTempForTest(t, dir)
		file := &stubTempFile{writeErr: errors.New("write failed")}
		err := publishTempFile(filepath.Join(dir, "out"), tempPath, file, data)
		if !errors.Is(err, file.writeErr) {
			t.Fatalf("publishTempFile(write) = %v, want %v", err, file.writeErr)
		}
		if !file.closed {
			t.Fatal("publishTempFile left the file open after a write failure")
		}
		requireMissing(t, tempPath)
	})

	t.Run("sync", func(t *testing.T) {
		dir := t.TempDir()
		tempPath := createTempForTest(t, dir)
		file := &stubTempFile{syncErr: errors.New("sync failed")}
		err := publishTempFile(filepath.Join(dir, "out"), tempPath, file, data)
		if !errors.Is(err, file.syncErr) {
			t.Fatalf("publishTempFile(sync) = %v, want %v", err, file.syncErr)
		}
		if !file.closed {
			t.Fatal("publishTempFile left the file open after a sync failure")
		}
		requireMissing(t, tempPath)
	})

	t.Run("close", func(t *testing.T) {
		dir := t.TempDir()
		tempPath := createTempForTest(t, dir)
		file := &stubTempFile{closeErr: errors.New("close failed")}
		err := publishTempFile(filepath.Join(dir, "out"), tempPath, file, data)
		if !errors.Is(err, file.closeErr) {
			t.Fatalf("publishTempFile(close) = %v, want %v", err, file.closeErr)
		}
		requireMissing(t, tempPath)
	})

	t.Run("rename", func(t *testing.T) {
		dir := t.TempDir()
		file := &stubTempFile{}
		err := publishTempFile(filepath.Join(dir, "out"), filepath.Join(dir, "missing"), file, data)
		if err == nil {
			t.Fatal("publishTempFile renamed a missing temporary file")
		}
		requireMissing(t, filepath.Join(dir, "out"))
	})

	t.Run("success", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "out")
		temp, err := os.CreateTemp(dir, "publish-*")
		if err != nil {
			t.Fatal(err)
		}
		tempPath := temp.Name()
		if err := publishTempFile(target, tempPath, temp, data); err != nil {
			t.Fatalf("publishTempFile(success) = %v", err)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(data) {
			t.Fatalf("published content = %q, want %q", got, data)
		}
		requireMissing(t, tempPath)
	})
}

func TestSyncAndCloseReportsFirstFailure(t *testing.T) {
	t.Parallel()
	syncErr := errors.New("sync failed")
	closeErr := errors.New("close failed")

	t.Run("sync before close", func(t *testing.T) {
		file := &stubSyncCloser{syncErr: syncErr, closeErr: closeErr}
		if err := syncAndClose(file); !errors.Is(err, syncErr) {
			t.Fatalf("syncAndClose = %v, want %v", err, syncErr)
		}
		if !file.closed {
			t.Fatal("syncAndClose did not close after a sync failure")
		}
	})

	t.Run("close", func(t *testing.T) {
		file := &stubSyncCloser{closeErr: closeErr}
		if err := syncAndClose(file); !errors.Is(err, closeErr) {
			t.Fatalf("syncAndClose = %v, want %v", err, closeErr)
		}
	})

	t.Run("success", func(t *testing.T) {
		file := &stubSyncCloser{}
		if err := syncAndClose(file); err != nil {
			t.Fatalf("syncAndClose = %v, want nil", err)
		}
		if !file.closed {
			t.Fatal("syncAndClose did not close a healthy file")
		}
	})
}

func TestSyncDirsReportsFirstFailure(t *testing.T) {
	t.Parallel()
	first := t.TempDir()
	second := t.TempDir()
	if err := syncDirs([]string{first, second}); err != nil {
		t.Fatalf("syncDirs(valid dirs) = %v, want nil", err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if err := syncDirs([]string{first, missing}); err == nil {
		t.Fatal("syncDirs accepted a missing directory")
	}
}

func TestDirSyncFailurePlatformRules(t *testing.T) {
	t.Parallel()
	boom := errors.New("sync failed")
	cases := []struct {
		name string
		goos string
		err  error
		want error
	}{
		{name: "posix failure", goos: "linux", err: boom, want: boom},
		{name: "posix success", goos: "linux", err: nil, want: nil},
		{name: "windows failure ignored", goos: "windows", err: boom, want: nil},
		{name: "windows success", goos: "windows", err: nil, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dirSyncFailure(tc.goos, tc.err); !errors.Is(got, tc.want) && got != tc.want {
				t.Fatalf("dirSyncFailure(%q, %v) = %v, want %v", tc.goos, tc.err, got, tc.want)
			}
		})
	}
}

func TestRecordPermPlatformRules(t *testing.T) {
	t.Parallel()
	if got := recordPermFor("windows", 0o755); got != 0o200 {
		t.Fatalf("recordPermFor(windows, 0755) = %o, want 0200", got)
	}
	if got := recordPermFor("windows", 0o444); got != 0 {
		t.Fatalf("recordPermFor(windows, 0444) = %o, want 0", got)
	}
	if got := recordPermFor("linux", 0o755); got != 0o755 {
		t.Fatalf("recordPermFor(linux, 0755) = %o, want 0755", got)
	}
	mode := os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if got := recordPermFor("linux", mode); got != mode {
		t.Fatalf("recordPermFor(linux, %o) = %o, want %o", mode, got, mode)
	}
}

func TestFileModeRespectedForWindowsSkipsGit(t *testing.T) {
	t.Parallel()
	txn := &Transaction{}
	on, err := txn.fileModeRespectedFor(context.Background(), "windows")
	if err != nil {
		t.Fatalf("fileModeRespectedFor(windows) = %v", err)
	}
	if on {
		t.Fatal("fileModeRespectedFor(windows) = true, want false")
	}
}

func TestRestoreDestinationStateGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	regular := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(regular, []byte("content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	regularInfo, err := os.Lstat(regular)
	if err != nil {
		t.Fatal(err)
	}
	directoryInfo, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	missing := &os.PathError{Op: "lstat", Path: regular, Err: os.ErrNotExist}
	statErr := errors.New("stat failed")

	cases := []struct {
		name           string
		expectedBefore string
		info           os.FileInfo
		statErr        error
		wantExists     bool
		wantRecovery   bool
		wantErr        error
	}{
		{name: "missing allowed", expectedBefore: "", statErr: missing, wantExists: false},
		{name: "missing refused", expectedBefore: "abc", statErr: missing, wantRecovery: true},
		{name: "stat failure", expectedBefore: "abc", statErr: statErr, wantErr: statErr},
		{name: "directory refused", expectedBefore: "abc", info: directoryInfo, wantRecovery: true},
		{name: "unexpected file refused", expectedBefore: "", info: regularInfo, wantRecovery: true},
		{name: "regular file accepted", expectedBefore: "abc", info: regularInfo, wantExists: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exists, err := restoreDestinationState("regular.txt", "before publishing", tc.expectedBefore, tc.info, tc.statErr)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("restoreDestinationState = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.wantRecovery {
				if !errors.Is(err, ErrRecoveryRequired) {
					t.Fatalf("restoreDestinationState = %v, want ErrRecoveryRequired", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("restoreDestinationState = %v, want nil", err)
			}
			if exists != tc.wantExists {
				t.Fatalf("restoreDestinationState exists = %v, want %v", exists, tc.wantExists)
			}
		})
	}
}

func TestPrepareRestoreTempReportsEveryStageFailure(t *testing.T) {
	t.Parallel()
	perm := os.FileMode(0o600)

	t.Run("chmod", func(t *testing.T) {
		dir := t.TempDir()
		tempPath := createTempForTest(t, dir)
		file := &stubRestoreFile{chmodErr: errors.New("chmod failed")}
		err := prepareRestoreTemp(file, tempPath, perm)
		if !errors.Is(err, file.chmodErr) {
			t.Fatalf("prepareRestoreTemp(chmod) = %v, want %v", err, file.chmodErr)
		}
		if !file.closed {
			t.Fatal("prepareRestoreTemp left the file open after a chmod failure")
		}
		requireMissing(t, tempPath)
	})

	t.Run("sync", func(t *testing.T) {
		dir := t.TempDir()
		tempPath := createTempForTest(t, dir)
		file := &stubRestoreFile{syncErr: errors.New("sync failed")}
		err := prepareRestoreTemp(file, tempPath, perm)
		if !errors.Is(err, file.syncErr) {
			t.Fatalf("prepareRestoreTemp(sync) = %v, want %v", err, file.syncErr)
		}
		if !file.closed {
			t.Fatal("prepareRestoreTemp left the file open after a sync failure")
		}
		requireMissing(t, tempPath)
	})

	t.Run("close", func(t *testing.T) {
		dir := t.TempDir()
		tempPath := createTempForTest(t, dir)
		file := &stubRestoreFile{closeErr: errors.New("close failed")}
		err := prepareRestoreTemp(file, tempPath, perm)
		if !errors.Is(err, file.closeErr) {
			t.Fatalf("prepareRestoreTemp(close) = %v, want %v", err, file.closeErr)
		}
		requireMissing(t, tempPath)
	})

	t.Run("success", func(t *testing.T) {
		dir := t.TempDir()
		tempPath := createTempForTest(t, dir)
		t.Cleanup(func() { _ = os.Remove(tempPath) })
		file := &stubRestoreFile{}
		if err := prepareRestoreTemp(file, tempPath, perm); err != nil {
			t.Fatalf("prepareRestoreTemp(success) = %v", err)
		}
		if want := recordPerm(perm); file.chmodPerm != want {
			t.Fatalf("prepareRestoreTemp chmod = %o, want %o", file.chmodPerm, want)
		}
		if !file.closed {
			t.Fatal("prepareRestoreTemp did not close a healthy temporary")
		}
	})
}

func TestRenameReplacementReportsFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := renameReplacement(filepath.Join(dir, "missing"), filepath.Join(dir, "out")); err == nil {
		t.Fatal("renameReplacement accepted a missing temporary file")
	}
	requireMissing(t, filepath.Join(dir, "out"))

	source := filepath.Join(dir, "source")
	if err := os.WriteFile(source, []byte("content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := renameReplacement(source, target); err != nil {
		t.Fatalf("renameReplacement = %v", err)
	}
	if _, err := os.Lstat(target); err != nil {
		t.Fatalf("renameReplacement did not publish the replacement: %v", err)
	}
	requireMissing(t, source)
}

func TestRemoveRestoreTempKeepsPublishedDestination(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tempPath := filepath.Join(dir, "temp")
	dest := filepath.Join(dir, "dest")
	if err := os.WriteFile(tempPath, []byte("postimage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(tempPath, dest); err != nil {
		t.Fatal(err)
	}
	if err := removeRestoreTemp(tempPath, dest, 0o600); err != nil {
		t.Fatalf("removeRestoreTemp = %v, want nil", err)
	}
	requireMissing(t, tempPath)
	if got := readTestFile(t, dir, "dest"); got != "postimage\n" {
		t.Fatalf("published destination = %q, want the full postimage", got)
	}
}

func TestRemoveRestoreTempRetainsNonWindowsFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows retries a read-only removal")
	}
	dir := t.TempDir()
	err := removeRestoreTemp(filepath.Join(dir, "missing"), filepath.Join(dir, "dest"), 0o600)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removeRestoreTemp(missing) = %v, want os.ErrNotExist", err)
	}
}

func TestRemoveRestoreTempForCoversBothPlatformRules(t *testing.T) {
	t.Parallel()
	firstErr := errors.New("first removal failed")
	secondErr := errors.New("second removal failed")
	chmodErr := errors.New("chmod failed")

	t.Run("first removal succeeds", func(t *testing.T) {
		removed := 0
		err := removeRestoreTempFor("linux", "temp", "dest", 0o444,
			func(string) error { removed++; return nil },
			func(string, os.FileMode) error { return nil })
		if err != nil || removed != 1 {
			t.Fatalf("removeRestoreTempFor = %v after %d removals, want nil after one", err, removed)
		}
	})

	t.Run("non-windows retains the first failure", func(t *testing.T) {
		err := removeRestoreTempFor("linux", "temp", "dest", 0o444,
			func(string) error { return firstErr },
			func(string, os.FileMode) error { t.Fatal("chmod ran on a non-windows host"); return nil })
		if !errors.Is(err, firstErr) {
			t.Fatalf("removeRestoreTempFor = %v, want %v", err, firstErr)
		}
	})

	t.Run("windows retains a failed read-only clear", func(t *testing.T) {
		err := removeRestoreTempFor("windows", "temp", "dest", 0o444,
			func(string) error { return firstErr },
			func(path string, mode os.FileMode) error {
				if path != "temp" || mode != 0o600 {
					t.Fatalf("chmod(%q, %o), want temp with mode 600", path, mode)
				}
				return chmodErr
			})
		if !errors.Is(err, firstErr) {
			t.Fatalf("removeRestoreTempFor = %v, want %v", err, firstErr)
		}
	})

	t.Run("windows retains a failed retry", func(t *testing.T) {
		calls := 0
		err := removeRestoreTempFor("windows", "temp", "dest", 0o444,
			func(string) error {
				calls++
				if calls == 1 {
					return firstErr
				}
				return secondErr
			},
			func(string, os.FileMode) error { return nil })
		if !errors.Is(err, firstErr) {
			t.Fatalf("removeRestoreTempFor = %v, want %v", err, firstErr)
		}
	})

	t.Run("windows unpublished temporary needs no restore", func(t *testing.T) {
		calls := 0
		err := removeRestoreTempFor("windows", "temp", "", 0o444,
			func(string) error {
				calls++
				if calls == 1 {
					return firstErr
				}
				return nil
			},
			func(string, os.FileMode) error { return nil })
		if err != nil {
			t.Fatalf("removeRestoreTempFor = %v, want nil", err)
		}
	})

	t.Run("windows restores the recorded destination mode", func(t *testing.T) {
		calls := 0
		var restored string
		var restoredMode os.FileMode
		err := removeRestoreTempFor("windows", "temp", "dest", 0o444,
			func(string) error {
				calls++
				if calls == 1 {
					return firstErr
				}
				return nil
			},
			func(path string, mode os.FileMode) error {
				if path == "dest" {
					restored = path
					restoredMode = mode
				}
				return nil
			})
		if err != nil {
			t.Fatalf("removeRestoreTempFor = %v, want nil", err)
		}
		if restored != "dest" || restoredMode != recordPermFor("windows", 0o444) {
			t.Fatalf("restored %q with mode %o, want dest with mode %o", restored, restoredMode, recordPermFor("windows", 0o444))
		}
	})

	t.Run("windows retains a failed destination restore", func(t *testing.T) {
		calls := 0
		err := removeRestoreTempFor("windows", "temp", "dest", 0o444,
			func(string) error {
				calls++
				if calls == 1 {
					return firstErr
				}
				return nil
			},
			func(path string, mode os.FileMode) error {
				if path == "dest" {
					return chmodErr
				}
				return nil
			})
		if !errors.Is(err, chmodErr) {
			t.Fatalf("removeRestoreTempFor = %v, want %v", err, chmodErr)
		}
	})
}

func TestVerifyRestoredPermReportsObservationFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := verifyRestoredPerm(filepath.Join(dir, "missing"), "a.txt", 0o600); err == nil {
		t.Fatal("verifyRestoredPerm accepted a missing destination")
	}

	dest := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(dest, []byte("content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyRestoredPerm(dest, "a.txt", info.Mode()); err != nil {
		t.Fatalf("verifyRestoredPerm = %v, want nil", err)
	}
}

// TestFlushFileReportsOpenFailureAndFlushesRegularFile proves the shared flush
// reports a missing artifact and flushes a writable one through the read-only
// handle the non-Windows rule relies on.
func TestFlushFileReportsOpenFailureAndFlushesRegularFile(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing")
	for _, goos := range []string{"linux", "windows"} {
		if err := flushFile(goos, missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("flushFile(%q, missing) = %v, want os.ErrNotExist", goos, err)
		}
	}

	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := flushFile("windows", path); err != nil {
		t.Fatalf("flushFile(windows) = %v, want nil", err)
	}
	// Windows cannot flush a handle opened read-only, so the non-Windows rule is
	// only required to succeed off Windows; it still runs everywhere so both
	// platform outcomes are observed on every host.
	if err := flushFile("linux", path); err != nil && runtime.GOOS != "windows" {
		t.Fatalf("flushFile(linux) = %v, want nil", err)
	}
}

// TestFlushFilePreservesReadOnlyPrivateEvidence proves a published loose object
// keeps its read-only permission bits and exact bytes across the flush. Git owns
// that artifact, so the substrate must never re-open it as writable.
func TestFlushFilePreservesReadOnlyPrivateEvidence(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, []byte("content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	for _, goos := range []string{runtime.GOOS, "windows"} {
		if err := flushFile(goos, path); err != nil {
			t.Fatalf("flushFile(%q) = %v, want nil", goos, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o200 != 0 {
			t.Fatalf("flushFile(%q) left the artifact writable: %v", goos, info.Mode())
		}
		if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, []byte("content\n")) {
			t.Fatalf("flushFile(%q) bytes = %q, %v", goos, data, err)
		}
	}
}

// TestPrivateGitRequestsDurableLooseObjectWrites proves every private Git call
// requests Git's own loose-object fsync. Git can flush the writable temporary it
// owns before publishing the read-only object; Windows cannot flush the
// published artifact afterwards, so that request is the durability guarantee.
func TestPrivateGitRequestsDurableLooseObjectWrites(t *testing.T) {
	t.Parallel()
	txn, _ := startReconcileTransaction(t, "private-git-durable-objects")
	for _, config := range []struct{ key, want string }{
		{key: "core.fsync", want: "loose-object"},
		{key: "core.fsyncMethod", want: "fsync"},
	} {
		var output bytes.Buffer
		if err := txn.privateGit(context.Background(), nil, &output, "config", "get", config.key); err != nil {
			t.Fatalf("privateGit config get %s = %v", config.key, err)
		}
		if got := strings.TrimSpace(output.String()); got != config.want {
			t.Fatalf("%s = %q, want %q", config.key, got, config.want)
		}
	}
}

func TestFirstFailurePrefersPrimary(t *testing.T) {
	t.Parallel()
	primary := errors.New("primary")
	secondary := errors.New("secondary")
	if got := firstFailure(primary, secondary); !errors.Is(got, primary) {
		t.Fatalf("firstFailure(primary, secondary) = %v, want primary", got)
	}
	if got := firstFailure(nil, secondary); !errors.Is(got, secondary) {
		t.Fatalf("firstFailure(nil, secondary) = %v, want secondary", got)
	}
	if got := firstFailure(nil, nil); got != nil {
		t.Fatalf("firstFailure(nil, nil) = %v, want nil", got)
	}
}

// TestRestoreBlobRefusesForeignFileAtPublicationBoundary is the regression for
// the absent-preimage TOCTOU: both destination observations see no file, so a
// foreign file created after the last observation must not be overwritten by
// publication. The link step creates the foreign file at that exact boundary.
func TestRestoreBlobRefusesForeignFileAtPublicationBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	txn, root, oid := restoreBlobFixture(t, "restore-publish-no-clobber")
	dest := filepath.Join(root, "out.txt")
	foreign := []byte("foreign\n")
	steps := restoreSteps{
		prepare: prepareRestoreTemp,
		rename:  renameReplacement,
		link: func(tempPath, destPath string) error {
			if err := os.WriteFile(destPath, foreign, 0o600); err != nil {
				t.Fatalf("write foreign file: %v", err)
			}
			return linkNoClobber(tempPath, destPath)
		},
		remove:  removeRestoreTemp,
		syncDir: syncDirs,
	}
	err := txn.restoreBlobWith(ctx, oid, "out.txt", 0o644, "", steps)
	requireRecovery(t, err, "appeared before publication")
	got, readErr := os.ReadFile(dest)
	if readErr != nil {
		t.Fatalf("read foreign file: %v", readErr)
	}
	if !bytes.Equal(got, foreign) {
		t.Fatalf("destination = %q, want the foreign bytes %q", got, foreign)
	}
	requireNoTemporaryRestoreArtifacts(t, root)
}

func TestRestoreBlobWithReportsPublicationStepFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sentinel := errors.New("publication step failed")

	t.Run("prepare", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-steps-prepare")
		steps := restoreSteps{
			prepare: func(file restoreFile, tempPath string, perm os.FileMode) error {
				// Close before removing: Windows keeps the temporary locked until the
				// only handle is gone, and the fixture must not outlive its cleanup.
				_ = file.Close()
				_ = os.Remove(tempPath)
				return sentinel
			},
			rename:  renameReplacement,
			link:    linkNoClobber,
			remove:  removeRestoreTemp,
			syncDir: syncDirs,
		}
		if err := txn.restoreBlobWith(ctx, oid, "out.txt", 0o644, "", steps); !errors.Is(err, sentinel) {
			t.Fatalf("restoreBlobWith(prepare) = %v, want %v", err, sentinel)
		}
		if _, err := os.Lstat(filepath.Join(root, "out.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination was published after a prepare failure: %v", err)
		}
	})

	t.Run("rename", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-steps-rename")
		writeTestFile(t, root, "out.txt", "checkpoint\n")
		before, err := txn.rawOID(ctx, "out.txt", false)
		if err != nil {
			t.Fatal(err)
		}
		steps := restoreSteps{
			prepare: prepareRestoreTemp,
			rename: func(tempPath, dest string) error {
				_ = os.Remove(tempPath)
				return sentinel
			},
			link:    linkNoClobber,
			remove:  removeRestoreTemp,
			syncDir: syncDirs,
		}
		if err := txn.restoreBlobWith(ctx, oid, "out.txt", 0o644, before, steps); !errors.Is(err, sentinel) {
			t.Fatalf("restoreBlobWith(rename) = %v, want %v", err, sentinel)
		}
		if got := readTestFile(t, root, "out.txt"); got != "checkpoint\n" {
			t.Fatalf("destination = %q, want the unchanged checkpoint", got)
		}
	})

	t.Run("link", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-steps-link")
		steps := restoreSteps{
			prepare: prepareRestoreTemp,
			rename:  renameReplacement,
			link:    func(string, string) error { return sentinel },
			remove:  removeRestoreTemp,
			syncDir: syncDirs,
		}
		err := txn.restoreBlobWith(ctx, oid, "out.txt", 0o644, "", steps)
		if !errors.Is(err, sentinel) {
			t.Fatalf("restoreBlobWith(link) = %v, want %v", err, sentinel)
		}
		if errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("restoreBlobWith(link) = %v, want the underlying link failure", err)
		}
		requireMissing(t, filepath.Join(root, "out.txt"))
		requireNoTemporaryRestoreArtifacts(t, root)
	})

	t.Run("remove published temporary", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-steps-remove")
		steps := restoreSteps{
			prepare: prepareRestoreTemp,
			rename:  renameReplacement,
			link:    linkNoClobber,
			remove: func(tempPath, dest string, perm os.FileMode) error {
				_ = os.Remove(tempPath)
				return sentinel
			},
			syncDir: syncDirs,
		}
		if err := txn.restoreBlobWith(ctx, oid, "out.txt", 0o644, "", steps); !errors.Is(err, sentinel) {
			t.Fatalf("restoreBlobWith(remove) = %v, want %v", err, sentinel)
		}
		if got := readTestFile(t, root, "out.txt"); got != "postimage\n" {
			t.Fatalf("published worktree = %q, want the full postimage", got)
		}
		requireNoTemporaryRestoreArtifacts(t, root)
	})

	t.Run("sync directory", func(t *testing.T) {
		txn, root, oid := restoreBlobFixture(t, "restore-steps-sync")
		steps := restoreSteps{
			prepare: prepareRestoreTemp,
			rename:  renameReplacement,
			link:    linkNoClobber,
			remove:  removeRestoreTemp,
			syncDir: func([]string) error { return sentinel },
		}
		if err := txn.restoreBlobWith(ctx, oid, "out.txt", 0o644, "", steps); !errors.Is(err, sentinel) {
			t.Fatalf("restoreBlobWith(syncDir) = %v, want %v", err, sentinel)
		}
		if got := readTestFile(t, root, "out.txt"); got != "postimage\n" {
			t.Fatalf("published worktree = %q, want the full postimage", got)
		}
	})
}

func createTempForTest(t *testing.T, dir string) string {
	t.Helper()
	file, err := os.CreateTemp(dir, "temp-*")
	if err != nil {
		t.Fatal(err)
	}
	name := file.Name()
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return name
}

func requireMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s still exists (err = %v)", path, err)
	}
}
