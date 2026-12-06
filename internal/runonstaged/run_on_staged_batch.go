package runonstaged

import (
	"fmt"
	"sort"
	"strings"

	"github.com/outelier/core/execx"
)

const (
	// Windows CreateProcessW limits the entire command line to 32767 UTF-16
	// units including the terminating NUL. execx.Batch applies the Windows
	// model only when the running platform is Windows.
	windowsCommandLineLimit = 32767

	// Linux keeps the total argv+envp strings within a quarter of the stack
	// limit (2 MiB for the default 8 MiB stack) and each string within
	// MAX_ARG_STRLEN (32 pages, 128 KiB with 4 KiB pages).
	linuxArgumentLimit   = 2 << 20
	linuxArgumentString  = 128 << 10
	darwinArgumentLimit  = 1 << 20
	posixArgumentLimit   = 256 << 10
	argumentSafetyMargin = 4 << 10
)

// batchCommand expands one configured command with execx.Batch. The budget is
// derived from the effective environment and the target platform's native
// command-line accounting; unfit arguments are rejected before execution.
func batchCommand(command, values, env []string, goos string) ([][]string, error) {
	if err := checkEnvironmentLimit(env, goos); err != nil {
		return nil, err
	}
	batches, err := execx.Batch(command, "{files}", values, commandBudget(goos, env))
	if err != nil {
		return nil, invalid(err)
	}
	for _, argv := range batches {
		if err := checkArgvLimit(argv, goos); err != nil {
			return nil, err
		}
	}
	return batches, nil
}

func commandBudget(goos string, env []string) int {
	if goos == "windows" {
		return windowsCommandLineLimit - 1
	}
	budget := platformArgMax(goos) - environmentSize(env) - argumentSafetyMargin
	if budget < 0 {
		return 0
	}
	return budget
}

func platformArgMax(goos string) int {
	switch goos {
	case "linux":
		return linuxArgumentLimit
	case "darwin":
		return darwinArgumentLimit
	case "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "illumos":
		return posixArgumentLimit
	default:
		return posixArgumentLimit
	}
}

// argStringLimit returns the Linux per-string limit documented by execve(2).
// Darwin documents only the aggregate KERN_ARGMAX limit, and Windows only the
// aggregate command-line limit, so neither gets an invented per-string cap.
func argStringLimit(goos string) int {
	if goos == "linux" {
		return linuxArgumentString
	}
	return 0
}

func checkEnvironmentLimit(env []string, goos string) error {
	limit := argStringLimit(goos)
	if limit == 0 {
		return nil
	}
	for _, entry := range env {
		if len(entry)+1 > limit {
			return invalid(fmt.Errorf("environment entry exceeds the platform argument limit"))
		}
	}
	return nil
}

func checkArgvLimit(argv []string, goos string) error {
	limit := argStringLimit(goos)
	if limit == 0 {
		return nil
	}
	for _, arg := range argv {
		if len(arg)+1 > limit {
			return invalid(fmt.Errorf("command argument exceeds the platform argument limit"))
		}
	}
	return nil
}

func environmentSize(env []string) int {
	size := 0
	for _, entry := range env {
		size += len(entry) + 1
	}
	return size
}

// effectiveEnv overlays task values onto the inherited environment. Existing
// inherited positions are replaced in place, new keys are appended in sorted
// order, and Windows comparisons are case-insensitive so the process does not
// receive duplicate or ambiguously ordered entries.
func effectiveEnv(inherited []string, overrides map[string]string, goos string) []string {
	fold := func(key string) string { return key }
	if goos == "windows" {
		fold = strings.ToUpper
	}
	result := make([]string, 0, len(inherited)+len(overrides))
	positions := make(map[string]int, len(inherited)+len(overrides))
	for _, entry := range inherited {
		keyEnd := strings.IndexByte(entry, '=')
		if keyEnd <= 0 {
			result = append(result, entry)
			continue
		}
		key := fold(entry[:keyEnd])
		if position, exists := positions[key]; exists {
			result[position] = entry
			continue
		}
		positions[key] = len(result)
		result = append(result, entry)
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		entry := key + "=" + overrides[key]
		if position, exists := positions[fold(key)]; exists {
			result[position] = entry
			continue
		}
		positions[fold(key)] = len(result)
		result = append(result, entry)
	}
	return result
}
