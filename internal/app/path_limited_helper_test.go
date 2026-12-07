package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const pathLimitedHelperArg = "outgit-path-limited-helper"

// The contract helper prints one marker per stream on every invocation. Real
// Git commands forward those bytes, so the installed wrapper and the direct
// control hook must produce the same per-channel counts.
const (
	contractStdoutMarker = "outgit-contract-stdout"
	contractStderrMarker = "outgit-contract-stderr"
)

// contractInvocation is one recorded Git-to-hook delivery. The contract tests
// compare these records between an installed Outgit wrapper and a direct hook
// script on an equivalent disposable repository.
//
// The fields are the raw observation at the hook boundary. Only fixture paths,
// object IDs, and timestamps are normalized before comparison.
type contractInvocation struct {
	Cwd    string            `json:"cwd"`
	Args   []string          `json:"args"`
	Stdin  string            `json:"stdin"`
	Env    map[string]string `json:"env"`
	Files  map[string]string `json:"files,omitempty"`
	Staged []string          `json:"staged,omitempty"`
}

// pathLimitedObservation is the state a configured post-commit user command
// sees after the internal cleanup already ran. It also proves the user command
// ran exactly once for a path-limited commit.
type pathLimitedObservation struct {
	Index   string `json:"index"`
	Journal bool   `json:"journal"`
	Work    string `json:"work"`
	Head    string `json:"head"`
	Count   int    `json:"count"`
}

// The installed Git wrappers still run normally; only the configured fixture
// commands re-execute the native test binary so they do not need sh on PATH.
func runPathLimitedHelper(mode string, files []string) int {
	switch mode {
	case "record", "record-exit", "veto-phase", "record-index":
		return runContractHelper(mode, files)
	case "post-commit-observer":
		return runPostCommitObserver(files)
	case "count":
		if len(files) < 1 {
			return 2
		}
		file, err := os.OpenFile(files[0], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		_, err = file.WriteString("ran\n")
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	case "corrupt":
		if len(files) < 1 {
			return 2
		}
		if err := os.WriteFile(files[0], []byte("version: [\ninvalid\n"), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	case "marker":
		if len(files) < 1 {
			return 2
		}
		if err := os.WriteFile(files[0], []byte("ran\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if mode == "reject" {
		fmt.Fprintln(os.Stderr, "rejected-message")
		return 7
	}
	if len(files) == 0 {
		return 2
	}
	content := "formatted\n"
	if mode == "format-observed" {
		observed := os.Getenv("GIT_INDEX_FILE") + "\n" + strings.Join(files, "\n") + "\n"
		if err := os.WriteFile("hook-observed", []byte(observed), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		content = "formatted a\n"
	}
	if err := os.WriteFile(files[0], []byte(content), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

const pathLimitedCommandTimeout = 90 * time.Second

// pathLimitedCommand runs one fixture build, Git, or Outgit command with a
// bounded lifetime and the inherited test environment.
func pathLimitedCommand(t *testing.T, dir, program string, args ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), pathLimitedCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	return cmd.CombinedOutput()
}

// runContractHelper records one hook invocation and implements the tiny
// behaviors the contract table needs: a plain success, a chosen exit status,
// a phase-specific veto, and an index observation.
func runContractHelper(mode string, files []string) int {
	if len(files) < 1 {
		return 2
	}
	out := files[0]
	rest := files[1:]
	exit := 0
	target := ""
	switch mode {
	case "record-exit":
		if len(rest) < 1 {
			return 2
		}
		code, err := strconv.Atoi(rest[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		exit = code
		rest = rest[1:]
	case "veto-phase":
		if len(rest) < 1 {
			return 2
		}
		target = rest[0]
		rest = rest[1:]
	}

	record := contractInvocation{Cwd: mustGetwd(), Args: rest, Env: contractEnvironment()}
	for _, arg := range rest {
		if data, ok := contractFileContents(arg); ok {
			if record.Files == nil {
				record.Files = map[string]string{}
			}
			record.Files[arg] = data
		}
	}
	if input, err := io.ReadAll(os.Stdin); err == nil {
		record.Stdin = string(input)
	}
	if mode == "record-index" {
		record.Staged = stagedPaths()
	}
	if err := appendContractInvocation(out, record); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if _, err := fmt.Fprintln(os.Stdout, contractStdoutMarker); err != nil {
		return 1
	}
	if _, err := fmt.Fprintln(os.Stderr, contractStderrMarker); err != nil {
		return 1
	}
	if target != "" && len(rest) > 0 && rest[0] == target {
		return 3
	}
	return exit
}

func mustGetwd() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return cwd
}

func contractEnvironment() map[string]string {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(name, "GIT_") || strings.HasPrefix(name, "OUTGIT_") {
			env[name] = value
		}
	}
	return env
}

func contractFileContents(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(data), true
}

func stagedPaths() []string {
	output, ok := fixtureGitOutput("diff", "--cached", "--name-only", "--")
	if !ok {
		return nil
	}
	return strings.Fields(output)
}

// fixtureGitOutput runs a nested Git query from the helper process with the
// same bounded lifetime as the outer fixture and closes capture pipes when the
// context expires.
func fixtureGitOutput(args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), pathLimitedCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return string(output), true
}

func appendContractInvocation(path string, record contractInvocation) error {
	encoded, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(encoded, '\n'))
	if closeErr := file.Close(); writeErr == nil {
		writeErr = closeErr
	}
	return writeErr
}

// runPostCommitObserver records what a configured post-commit user command
// sees after the internal path-limited cleanup. It exits with the requested
// status so the caller can prove Git ignores it.
func runPostCommitObserver(files []string) int {
	if len(files) < 2 {
		return 2
	}
	out := files[0]
	code, err := strconv.Atoi(files[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	journal := filepath.Join(".git", "outgit", "run-on-staged", "journal.json")
	_, journalErr := os.Stat(journal)
	observation := pathLimitedObservation{
		Index:   os.Getenv("GIT_INDEX_FILE"),
		Journal: journalErr == nil,
		Work:    readFileOrEmpty("a.txt"),
		Head:    gitOutput("show", "HEAD:a.txt"),
	}
	observations := readObservations(out)
	observation.Count = len(observations) + 1
	observations = append(observations, observation)
	var contents strings.Builder
	for _, item := range observations {
		encoded, err := json.Marshal(item)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		contents.Write(encoded)
		contents.WriteByte('\n')
	}
	if err := os.WriteFile(out, []byte(contents.String()), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return code
}

func readObservations(path string) []pathLimitedObservation {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var result []pathLimitedObservation
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var item pathLimitedObservation
		if json.Unmarshal([]byte(line), &item) == nil {
			result = append(result, item)
		}
	}
	return result
}

func readFileOrEmpty(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

func gitOutput(args ...string) string {
	output, _ := fixtureGitOutput(args...)
	return output
}

func pathLimitedHelperCommand(t *testing.T, mode string, args ...string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{executable, pathLimitedHelperArg, mode}, args...)
	encoded, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
