package runonstaged

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/pathmatch"
	"github.com/outelier/outgit/internal/config"
)

const SchemaVersion = 1

var (
	evalSymlinks = filepath.EvalSymlinks
	relativePath = filepath.Rel
)

// ErrInvalidPlan marks invalid scopes, patterns, placeholders, cwd values, or
// command sizes. The command layer maps it to a usage exit; filesystem and Git
// failures remain operational errors.
var ErrInvalidPlan = errors.New("invalid run-on-staged plan")

// Plan is the deterministic result of scope filtering and task matching.
// Env is execution input only and is never serialized or printed.
type Plan struct {
	Files   []string
	Tasks   []PlannedTask
	Skipped []Skipped
}

type PlannedTask struct {
	Name     string
	Cwd      string
	Env      []string `json:"-"`
	Commands [][]string
	Matched  map[string]struct{}
}

type Skipped struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// PlanView is the public DTO. It contains no environment values and no
// matched-set internals used only for execution ordering.
type PlanView struct {
	SchemaVersion int            `json:"schema_version"`
	Files         []string       `json:"files"`
	Tasks         []PlanTaskView `json:"tasks"`
	Skipped       []Skipped      `json:"skipped"`
}

type PlanTaskView struct {
	Name     string     `json:"name"`
	Cwd      string     `json:"cwd"`
	Commands [][]string `json:"commands"`
}

func (p Plan) View() PlanView {
	view := PlanView{
		SchemaVersion: SchemaVersion,
		Files:         append([]string{}, p.Files...),
		Tasks:         make([]PlanTaskView, 0, len(p.Tasks)),
		Skipped:       append([]Skipped{}, p.Skipped...),
	}
	for _, task := range p.Tasks {
		commands := make([][]string, 0, len(task.Commands))
		for _, command := range task.Commands {
			commands = append(commands, append([]string{}, command...))
		}
		view.Tasks = append(view.Tasks, PlanTaskView{Name: task.Name, Cwd: task.Cwd, Commands: commands})
	}
	return view
}

// BuildPlan applies D5 scopes before per-task include/exclude matching and
// resolves every task cwd against the Git root, never a nested caller cwd.
func BuildPlan(_ context.Context, repo gitx.Repository, cfg config.Config, files, scopes []string, _ bool, goos string) (Plan, error) {
	for _, scope := range scopes {
		if err := validateScope(scope); err != nil {
			return Plan{}, err
		}
	}
	for _, task := range cfg.RunOnStaged.Tasks {
		for _, command := range task.Commands {
			if err := config.ValidateRunOnStagedCommand(command); err != nil {
				return Plan{}, invalid(err)
			}
		}
	}
	physicalRoot, err := evalSymlinks(filepath.Clean(repo.Root))
	if err != nil {
		return Plan{}, err
	}
	scoped := filterScopes(files, scopes, goos)
	plan := Plan{Files: scoped, Tasks: []PlannedTask{}, Skipped: []Skipped{}}
	for _, task := range cfg.RunOnStaged.Tasks {
		matched, err := matchTask(task, scoped)
		if err != nil {
			return Plan{}, err
		}
		if len(matched) == 0 {
			plan.Skipped = append(plan.Skipped, Skipped{Name: task.Name, Reason: "no-files"})
			continue
		}
		cwd, err := resolveTaskCwd(physicalRoot, task.Cwd, goos)
		if err != nil {
			return Plan{}, err
		}
		env := effectiveEnv(os.Environ(), task.Env, goos)
		commands, err := expandCommands(task, physicalRoot, cwd, matched, env, goos)
		if err != nil {
			return Plan{}, err
		}
		plan.Tasks = append(plan.Tasks, PlannedTask{
			Name:     task.Name,
			Cwd:      cwd,
			Env:      effectiveEnv(nil, task.Env, goos),
			Commands: commands,
			Matched:  matchedSet(matched),
		})
	}
	return plan, nil
}

func invalid(err error) error {
	return fmt.Errorf("%w: %v", ErrInvalidPlan, err)
}

func validateScope(scope string) error {
	if scope == "" || strings.HasPrefix(scope, "/") || strings.ContainsAny(scope, `\:`) {
		return invalid(errors.New("scope must be a relative, slash-separated path or glob"))
	}
	for _, part := range strings.Split(scope, "/") {
		if part == "" || part == "." || part == ".." {
			return invalid(errors.New("scope must not contain empty, dot, or parent segments"))
		}
	}
	if !hasGlobMeta(scope) {
		return nil
	}
	if _, err := pathmatch.Match(scope, "x"); err != nil {
		return invalid(err)
	}
	return nil
}

func hasGlobMeta(pattern string) bool {
	return strings.ContainsAny(pattern, `*?[{\`)
}

func filterScopes(files, scopes []string, goos string) []string {
	if len(scopes) == 0 {
		return normalizeFiles(files, goos)
	}
	result := make([]string, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		display := displayPath(file, goos)
		for _, scope := range scopes {
			if !scopeMatches(scope, display) {
				continue
			}
			if _, duplicate := seen[display]; !duplicate {
				seen[display] = struct{}{}
				result = append(result, display)
			}
			break
		}
	}
	sort.Strings(result)
	return result
}

func normalizeFiles(files []string, goos string) []string {
	result := make([]string, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		display := displayPath(file, goos)
		if _, duplicate := seen[display]; duplicate {
			continue
		}
		seen[display] = struct{}{}
		result = append(result, display)
	}
	sort.Strings(result)
	return result
}

func scopeMatches(scope, path string) bool {
	if hasGlobMeta(scope) {
		matched, err := pathmatch.Match(scope, path)
		if err != nil {
			return false
		}
		return matched
	}
	return path == scope || strings.HasPrefix(path, scope+"/")
}

func matchTask(task config.RunOnStagedTask, files []string) ([]string, error) {
	if err := config.ValidateRunOnStagedPatterns(task.Include, task.Exclude); err != nil {
		return nil, invalid(err)
	}
	matched := make([]string, 0, len(files))
	for _, file := range files {
		included := false
		for _, pattern := range task.Include {
			if patternMatches(pattern, file) {
				included = true
				break
			}
		}
		if !included {
			continue
		}
		excluded := false
		for _, pattern := range task.Exclude {
			if patternMatches(pattern, file) {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}
		matched = append(matched, file)
	}
	return matched, nil
}

func patternMatches(pattern, file string) bool {
	matched, err := pathmatch.Match(pattern, file)
	if err != nil {
		return false
	}
	return matched
}

func resolveTaskCwd(root, cwd, goos string) (string, error) {
	physical, err := config.ResolveRunOnStagedCwd(root, cwd)
	if err != nil {
		if errors.Is(err, config.ErrInvalidRunOnStagedCwd) {
			return "", invalid(err)
		}
		return "", err
	}
	return displayPath(physical, goos), nil
}

func expandCommands(task config.RunOnStagedTask, root, cwd string, matched, env []string, goos string) ([][]string, error) {
	values := []string(nil)
	if usesFiles(task.Commands) {
		effectiveCwd := filepath.FromSlash(cwd)
		values = make([]string, 0, len(matched))
		for _, file := range matched {
			physical, err := physicalFile(root, file)
			if err != nil {
				return nil, err
			}
			relative, err := relativePath(effectiveCwd, physical)
			if err != nil {
				return nil, err
			}
			if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return nil, invalid(errors.New("matched file is outside the task cwd"))
			}
			values = append(values, displayPath(relative, goos))
		}
	}
	batches := make([][]string, 0, len(task.Commands))
	for _, command := range task.Commands {
		expanded, err := batchCommand(command, values, env, goos)
		if err != nil {
			return nil, err
		}
		batches = append(batches, expanded...)
	}
	return batches, nil
}

func usesFiles(commands [][]string) bool {
	for _, command := range commands {
		for _, arg := range command[1:] {
			if arg == "{files}" {
				return true
			}
		}
	}
	return false
}

func physicalFile(root, slashPath string) (string, error) {
	absolute := filepath.Join(root, filepath.FromSlash(slashPath))
	parent, err := evalSymlinks(filepath.Dir(absolute))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return absolute, nil
		}
		return "", err
	}
	return filepath.Join(parent, filepath.Base(absolute)), nil
}

func matchedSet(matched []string) map[string]struct{} {
	set := make(map[string]struct{}, len(matched))
	for _, file := range matched {
		set[file] = struct{}{}
	}
	return set
}

func displayPath(path, goos string) string {
	if goos == "windows" {
		return strings.ReplaceAll(path, `\`, "/")
	}
	return path
}
