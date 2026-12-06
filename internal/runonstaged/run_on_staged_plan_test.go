package runonstaged

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/config"
)

func effectiveRoot(t *testing.T, root string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func testPlan(t *testing.T, root string, files []string, scopes []string, goos string, tasks ...config.RunOnStagedTask) Plan {
	t.Helper()
	plan, err := BuildPlan(context.Background(), repositoryAt(root), config.Config{RunOnStaged: config.RunOnStaged{Concurrency: 4, Tasks: tasks}}, files, scopes, false, goos)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func repositoryAt(root string) gitx.Repository {
	return gitx.Repository{Root: root}
}

func TestScopeFiltersBeforeIncludeAndExclude(t *testing.T) {
	root := t.TempDir()
	files := []string{"dir/a.go", "dir/generated.go", "dir/sub/b.go", "dir2/x.go", "other/c.go"}
	tasks := []config.RunOnStagedTask{
		{Name: "all-go", Include: []string{"**/*.go"}, Exclude: []string{"dir/generated.go"}, Commands: [][]string{{"tool", "{files}"}}},
		{Name: "direct", Include: []string{"dir/*"}, Commands: [][]string{{"tool", "{files}"}}},
		{Name: "docs", Include: []string{"**/*.md"}, Commands: [][]string{{"tool", "{files}"}}},
	}
	plan := testPlan(t, root, files, []string{"dir"}, "linux", tasks...)
	if want := []string{"dir/a.go", "dir/generated.go", "dir/sub/b.go"}; !reflect.DeepEqual(plan.Files, want) {
		t.Fatalf("Files = %q, want %q", plan.Files, want)
	}
	if names := taskNames(plan); !reflect.DeepEqual(names, []string{"all-go", "direct"}) {
		t.Fatalf("tasks = %q", names)
	}
	if got := plan.Tasks[0].Matched; !reflect.DeepEqual(keys(got), []string{"dir/a.go", "dir/sub/b.go"}) {
		t.Fatalf("all-go matched = %q", keys(got))
	}
	if got := plan.Tasks[1].Matched; !reflect.DeepEqual(keys(got), []string{"dir/a.go", "dir/generated.go"}) {
		t.Fatalf("direct matched = %q", keys(got))
	}
	if !reflect.DeepEqual(plan.Skipped, []Skipped{{Name: "docs", Reason: "no-files"}}) {
		t.Fatalf("skipped = %#v", plan.Skipped)
	}

	globbed := testPlan(t, root, files, []string{"**/c.go"}, "linux", tasks...)
	if want := []string{"other/c.go"}; !reflect.DeepEqual(globbed.Files, want) {
		t.Fatalf("glob Files = %q", globbed.Files)
	}
	if names := taskNames(globbed); !reflect.DeepEqual(names, []string{"all-go"}) {
		t.Fatalf("glob tasks = %q", names)
	}

	overlapping := testPlan(t, root, files, []string{"dir", "**/c.go"}, "linux", tasks...)
	if len(overlapping.Files) != 4 {
		t.Fatalf("overlapping Files = %q", overlapping.Files)
	}
	duplicates := testPlan(t, root, []string{"dir/a.go", "dir/a.go"}, []string{"dir"}, "linux", tasks...)
	if want := []string{"dir/a.go"}; !reflect.DeepEqual(duplicates.Files, want) {
		t.Fatalf("deduplicated Files = %q", duplicates.Files)
	}
}

func TestBuildPlanRejectsMatchAndCwdErrors(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, task := range []config.RunOnStagedTask{
		{Name: "include", Include: []string{"["}, Commands: [][]string{{"tool"}}},
		{Name: "exclude", Include: []string{"**/*"}, Exclude: []string{"["}, Commands: [][]string{{"tool"}}},
		{Name: "cwd", Include: []string{"**/*"}, Cwd: "file", Commands: [][]string{{"tool"}}},
	} {
		_, err := BuildPlan(context.Background(), repositoryAt(root), config.Config{RunOnStaged: config.RunOnStaged{Tasks: []config.RunOnStagedTask{task}}}, []string{"a.go"}, nil, false, "linux")
		if err == nil {
			t.Fatalf("task %q was accepted", task.Name)
		}
	}
}

func TestRootDotCwdKeepsFilesRelative(t *testing.T) {
	root := t.TempDir()
	task := config.RunOnStagedTask{Name: "root-dot", Include: []string{"**/*"}, Cwd: ".", Commands: [][]string{{"tool", "{files}"}}}
	plan := testPlan(t, root, []string{"a.go"}, nil, "linux", task)
	if want := [][]string{{"tool", "a.go"}}; !reflect.DeepEqual(plan.Tasks[0].Commands, want) {
		t.Fatalf("commands = %q", plan.Tasks[0].Commands)
	}
}

func TestScopeRejectsEmptyAndMalformedPatterns(t *testing.T) {
	root := t.TempDir()
	for _, scope := range []string{"", "[", "/absolute", "dir/", "a//b", `dir\sub`, "./dir", "dir/../x", "C:dir", `C:\dir`} {
		_, err := BuildPlan(context.Background(), repositoryAt(root), config.Config{}, []string{"a.go"}, []string{scope}, false, "linux")
		if !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("scope %q error = %v", scope, err)
		}
	}
	for _, include := range []string{"", "[", "/absolute"} {
		_, err := BuildPlan(context.Background(), repositoryAt(root), config.Config{RunOnStaged: config.RunOnStaged{Tasks: []config.RunOnStagedTask{{Name: "bad", Include: []string{include}, Commands: [][]string{{"tool"}}}}}}, nil, nil, false, "linux")
		if !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("include %q with empty index error = %v", include, err)
		}
	}
	duplicate := config.Config{RunOnStaged: config.RunOnStaged{Tasks: []config.RunOnStagedTask{{
		Name:     "duplicate",
		Include:  []string{"**/*"},
		Commands: [][]string{{"tool", "{files}", "{files}"}},
	}}}}
	if _, err := BuildPlan(context.Background(), repositoryAt(root), duplicate, nil, nil, false, "linux"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("duplicate placeholder with empty plan error = %v", err)
	}
	badExclude := config.Config{RunOnStaged: config.RunOnStaged{Tasks: []config.RunOnStagedTask{{
		Name:     "exclude",
		Include:  []string{"**/*"},
		Exclude:  []string{"["},
		Commands: [][]string{{"tool"}},
	}}}}
	if _, err := BuildPlan(context.Background(), repositoryAt(root), badExclude, nil, nil, false, "linux"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("invalid exclude with empty plan error = %v", err)
	}
	if !scopeMatches("dir/a.go", "dir/a.go") {
		t.Fatal("exact scope did not match")
	}
	if !scopeMatches("dir", "dir/a.go") {
		t.Fatal("descendant scope did not match")
	}
	if scopeMatches("dir", "dir2/a.go") {
		t.Fatal("sibling-prefix scope matched")
	}
	if scopeMatches("[", "a.go") || patternMatches("[", "a.go") {
		t.Fatal("invalid patterns matched")
	}
	if !scopeMatches("**/*.go", "dir/a.go") || !patternMatches("**/*.go", "dir/a.go") {
		t.Fatal("valid glob did not match")
	}
	if scopeMatches("*.go", "dir/a.go") || patternMatches("*.go", "dir/a.go") {
		t.Fatal("nonmatching glob matched")
	}
}

func TestExcludeWinsAndCwdRendersRelativeFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dir", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	task := config.RunOnStagedTask{
		Name:     "format",
		Include:  []string{"dir/**"},
		Exclude:  []string{"dir/skip.go"},
		Cwd:      "dir",
		Commands: [][]string{{"tool", "{files}"}},
	}
	plan := testPlan(t, root, []string{"dir/a.go", "dir/skip.go", "dir/sub/b.go", "top.go"}, nil, runtime.GOOS, task)
	if want := []string{"dir/a.go", "dir/sub/b.go"}; !reflect.DeepEqual(keys(plan.Tasks[0].Matched), want) {
		t.Fatalf("matched = %q", keys(plan.Tasks[0].Matched))
	}
	if plan.Tasks[0].Cwd != filepath.ToSlash(effectiveRoot(t, root))+"/dir" {
		t.Fatalf("cwd = %q", plan.Tasks[0].Cwd)
	}
	if want := [][]string{{"tool", "a.go", "sub/b.go"}}; !reflect.DeepEqual(plan.Tasks[0].Commands, want) {
		t.Fatalf("commands = %q", plan.Tasks[0].Commands)
	}

	outside := task
	outside.Include = []string{"**/*.go"}
	outside.Exclude = nil
	_, err := BuildPlan(context.Background(), repositoryAt(root), config.Config{RunOnStaged: config.RunOnStaged{Tasks: []config.RunOnStagedTask{outside}}}, []string{"top.go"}, nil, false, "linux")
	if err == nil {
		t.Fatal("matched file outside cwd was accepted")
	}
}

func TestBuildPlanResolvesCwdFromGitRootNotNestedCwd(t *testing.T) {
	root := t.TempDir()
	task := config.RunOnStagedTask{Name: "web", Include: []string{"**/*.ts"}, Cwd: "web", Commands: [][]string{{"tool", "{files}"}}}
	plan := testPlan(t, root, []string{"web/a.ts"}, nil, runtime.GOOS, task)
	want := filepath.ToSlash(filepath.Join(effectiveRoot(t, root), "web"))
	if plan.Tasks[0].Cwd != want {
		t.Fatalf("cwd = %q, want %q", plan.Tasks[0].Cwd, want)
	}
	rootTask := config.RunOnStagedTask{Name: "root", Include: []string{"**/*.ts"}, Commands: [][]string{{"tool"}}}
	plan = testPlan(t, root, []string{"web/a.ts"}, nil, runtime.GOOS, rootTask)
	if plan.Tasks[0].Cwd != filepath.ToSlash(effectiveRoot(t, root)) {
		t.Fatalf("root cwd = %q, want %q", plan.Tasks[0].Cwd, effectiveRoot(t, root))
	}
}

func TestTaskEnvAndCwdPlan(t *testing.T) {
	root := t.TempDir()
	task := config.RunOnStagedTask{
		Name:     "secret",
		Include:  []string{"**/*.go"},
		Env:      map[string]string{"OUTGIT_SECRET": "s3cr3t", "ZED": "1", "ALPHA": "a"},
		Commands: [][]string{{"tool", "{files}"}},
	}
	plan := testPlan(t, root, []string{"a.go"}, nil, "linux", task)
	env := plan.Tasks[0].Env
	if !contains(env, "OUTGIT_SECRET=s3cr3t") || !contains(env, "ZED=1") || !contains(env, "ALPHA=a") {
		t.Fatalf("env is missing overrides: %d entries", len(env))
	}
	encoded, err := json.Marshal(plan.View())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "s3cr3t") || strings.Contains(string(encoded), "OUTGIT_SECRET") {
		t.Fatalf("view leaked environment: %s", encoded)
	}
	encodedPlan, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encodedPlan), "s3cr3t") {
		t.Fatalf("plan leaked environment: %s", encodedPlan)
	}
}

func TestEffectiveEnvironmentMergesDeterministically(t *testing.T) {
	got := effectiveEnv([]string{"A=1", "B=2", "BROKEN"}, map[string]string{"A": "x", "Z": "9", "C": "3"}, "linux")
	want := []string{"A=x", "B=2", "BROKEN", "C=3", "Z=9"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("effectiveEnv = %q, want %q", got, want)
	}
	windows := effectiveEnv([]string{"Path=a", "PATH=b", "Other=1"}, map[string]string{"path": "c"}, "windows")
	wantWindows := []string{"path=c", "Other=1"}
	if !reflect.DeepEqual(windows, wantWindows) {
		t.Fatalf("windows env = %q, want %q", windows, wantWindows)
	}
}

func TestFilesPlaceholderIsWholeElementOnly(t *testing.T) {
	root := t.TempDir()
	base := config.RunOnStagedTask{Name: "task", Include: []string{"**/*"}}
	for _, command := range [][]string{
		nil,
		{""},
		{"{files}"},
		{"tool", "x{files}"},
		{"tool", "{args}"},
		{"tool", "{files}", "{files}"},
	} {
		candidate := base
		candidate.Commands = [][]string{command}
		_, err := BuildPlan(context.Background(), repositoryAt(root), config.Config{RunOnStaged: config.RunOnStaged{Tasks: []config.RunOnStagedTask{candidate}}}, []string{"a.go"}, nil, false, "linux")
		if !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("command %q error = %v", command, err)
		}
	}

	good := base
	good.Commands = [][]string{{"tool"}, {"tool", "{files}"}}
	plan := testPlan(t, root, []string{"a.go", "b.go"}, nil, "linux", good)
	want := [][]string{{"tool"}, {"tool", "a.go", "b.go"}}
	if !reflect.DeepEqual(plan.Tasks[0].Commands, want) {
		t.Fatalf("commands = %q, want %q", plan.Tasks[0].Commands, want)
	}
}

func TestOverlappingMatchedSetsSerializeWithoutFilesPlaceholder(t *testing.T) {
	root := t.TempDir()
	tasks := []config.RunOnStagedTask{
		{Name: "with-files", Include: []string{"dir/*.go"}, Commands: [][]string{{"tool", "{files}"}}},
		{Name: "without-files", Include: []string{"dir/*"}, Commands: [][]string{{"tool", "--check"}}},
		{Name: "outside", Include: []string{"other/*"}, Commands: [][]string{{"tool"}}},
	}
	files := []string{"dir/a.go", "dir/b.go", "other/c.go"}
	serial, err := BuildPlan(context.Background(), repositoryAt(root), config.Config{RunOnStaged: config.RunOnStaged{Tasks: tasks}}, files, nil, true, "linux")
	if err != nil {
		t.Fatal(err)
	}
	concurrent := testPlan(t, root, files, nil, "linux", tasks...)
	if !reflect.DeepEqual(serial, concurrent) {
		t.Fatalf("--serial changed planning:\n%#v\n%#v", serial, concurrent)
	}
	if !intersects(serial.Tasks[0].Matched, serial.Tasks[1].Matched) {
		t.Fatal("expected overlapping matched sets")
	}
	if intersects(serial.Tasks[0].Matched, serial.Tasks[2].Matched) {
		t.Fatal("unexpected overlap")
	}
	if len(serial.Tasks[1].Commands) != 1 || !reflect.DeepEqual(serial.Tasks[1].Commands[0], []string{"tool", "--check"}) {
		t.Fatalf("commands without {files} = %q", serial.Tasks[1].Commands)
	}
}

func TestInTreeSymlinkCwdUsesPhysicalDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real", "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "alias")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	task := config.RunOnStagedTask{Name: "alias", Include: []string{"real/*"}, Cwd: "alias", Commands: [][]string{{"tool", "{files}"}}}
	plan := testPlan(t, root, []string{"real/a.go"}, nil, runtime.GOOS, task)
	if want := filepath.ToSlash(filepath.Join(effectiveRoot(t, root), "real")); plan.Tasks[0].Cwd != want {
		t.Fatalf("cwd = %q, want %q", plan.Tasks[0].Cwd, want)
	}
	if want := [][]string{{"tool", "a.go"}}; !reflect.DeepEqual(plan.Tasks[0].Commands, want) {
		t.Fatalf("commands = %q, want %q", plan.Tasks[0].Commands, want)
	}
}

func TestTaskWithoutFilesSkipsCwdRelativization(t *testing.T) {
	root := t.TempDir()
	task := config.RunOnStagedTask{Name: "whole", Include: []string{"**/*.go"}, Cwd: "dir", Commands: [][]string{{"tool", "--check"}}}
	plan := testPlan(t, root, []string{"top.go"}, nil, "linux", task)
	if _, exists := plan.Tasks[0].Matched["top.go"]; !exists {
		t.Fatalf("matched = %q", keys(plan.Tasks[0].Matched))
	}
	if want := [][]string{{"tool", "--check"}}; !reflect.DeepEqual(plan.Tasks[0].Commands, want) {
		t.Fatalf("commands = %q", plan.Tasks[0].Commands)
	}
}

func TestResolveTaskCwdRejectsUnsafeInputs(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{"../x", "/abs", `a\b`, "a:b", "file"} {
		if _, err := resolveTaskCwd(root, cwd, "linux"); err == nil {
			t.Fatalf("cwd %q was accepted", cwd)
		}
	}
	if missing, err := resolveTaskCwd(effectiveRoot(t, root), "missing", runtime.GOOS); err != nil || missing != filepath.ToSlash(filepath.Join(effectiveRoot(t, root), "missing")) {
		t.Fatalf("missing cwd = %q, %v", missing, err)
	}
	missingRoot := config.Config{RunOnStaged: config.RunOnStaged{Tasks: []config.RunOnStagedTask{{
		Name:     "x",
		Include:  []string{"**/*"},
		Commands: [][]string{{"tool"}},
	}}}}
	if _, err := BuildPlan(context.Background(), repositoryAt(filepath.Join(root, "missing-root")), missingRoot, []string{"a.go"}, nil, false, "linux"); err == nil || errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("missing root error = %v", err)
	}

	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err == nil {
		if _, err := resolveTaskCwd(root, "link", "linux"); err == nil {
			t.Fatal("symlink escaping the root was accepted")
		}
	}
}

func TestResolveTaskCwdReportsOperationalFailures(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err == nil {
		if _, err := resolveTaskCwd(root, "loop", "linux"); err == nil {
			t.Fatal("symlink loop was accepted")
		}
	}
	fileRoot := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(fileRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveTaskCwd(fileRoot, "child", "linux"); err == nil {
		t.Fatal("non-directory root was accepted")
	}
}

func TestExpandCommandsReportsFileResolutionFailures(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err == nil {
		task := config.RunOnStagedTask{Name: "loop", Commands: [][]string{{"tool", "{files}"}}}
		if _, err := expandCommands(task, root, root, []string{"loop/a.go"}, nil, "linux"); err == nil {
			t.Fatal("symlink loop file was accepted")
		}
	}
	task := config.RunOnStagedTask{Name: "files", Commands: [][]string{{"tool", "{files}"}}}
	sentinel := errors.New("relative path failed")
	saved := relativePath
	relativePath = func(string, string) (string, error) { return "", sentinel }
	t.Cleanup(func() { relativePath = saved })
	if _, err := expandCommands(task, root, root, []string{"a.go"}, nil, "linux"); !errors.Is(err, sentinel) {
		t.Fatalf("relative error = %v", err)
	}
	relativePath = func(string, string) (string, error) { return "..", nil }
	if _, err := expandCommands(task, root, root, []string{"a.go"}, nil, "linux"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("parent result error = %v", err)
	}
	oversized := []string{strings.Repeat("a", linuxArgumentString)}
	if _, err := expandCommands(task, root, root, oversized, nil, "linux"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("oversized command error = %v", err)
	}
	fixed := config.RunOnStagedTask{Name: "fixed", Commands: [][]string{{"tool", strings.Repeat("a", linuxArgumentString)}}}
	if _, err := expandCommands(fixed, root, root, []string{"a.go"}, nil, "linux"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("oversized fixed argument error = %v", err)
	}
}

func TestBatchSplitUsesPlatformBudget(t *testing.T) {
	values := make([]string, 0, 12000)
	for i := 0; i < 12000; i++ {
		values = append(values, fmt.Sprintf("%s%05d.go", strings.Repeat("a", 190), i))
	}
	batches, err := batchCommand([]string{"tool", "{files}"}, values, []string{"PATH=/bin"}, runtime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) < 2 {
		t.Fatalf("expected multiple batches, got %d", len(batches))
	}
	flattened := make([]string, 0, len(values))
	for _, argv := range batches {
		flattened = append(flattened, argv[1:]...)
	}
	if !reflect.DeepEqual(flattened, values) {
		t.Fatalf("flattened batches differ from input")
	}
	one, err := batchCommand([]string{"tool", "--check"}, values, nil, runtime.GOOS)
	if err != nil || !reflect.DeepEqual(one, [][]string{{"tool", "--check"}}) {
		t.Fatalf("command without {files} = %q, %v", one, err)
	}
}

func TestBatchPlatformBudgetsAndLimits(t *testing.T) {
	if _, err := batchCommand([]string{"tool", "{files}"}, []string{strings.Repeat("a", 40000)}, nil, "windows"); err == nil {
		t.Fatal("oversized windows argument was accepted")
	}
	if _, err := batchCommand([]string{"tool", "{files}"}, []string{strings.Repeat("a", linuxArgumentString)}, nil, "linux"); err == nil {
		t.Fatal("oversized linux argument was accepted")
	}
	if _, err := batchCommand([]string{"tool"}, nil, []string{"BIG=" + strings.Repeat("a", linuxArgumentString)}, "linux"); err == nil {
		t.Fatal("oversized linux environment entry was accepted")
	}

	if budget := commandBudget("windows", []string{strings.Repeat("a", 1<<20)}); budget != windowsCommandLineLimit-1 {
		t.Fatalf("windows budget = %d", budget)
	}
	if budget := commandBudget("darwin", nil); budget != darwinArgumentLimit-argumentSafetyMargin {
		t.Fatalf("darwin budget = %d", budget)
	}
	if budget := commandBudget("linux", []string{strings.Repeat("a", 1<<21)}); budget != 0 {
		t.Fatalf("oversized environment budget = %d", budget)
	}
	for _, goos := range []string{"linux", "darwin", "freebsd", "plan9"} {
		if platformArgMax(goos) <= 0 {
			t.Fatalf("platformArgMax(%q) = %d", goos, platformArgMax(goos))
		}
	}
	if argStringLimit("linux") != linuxArgumentString {
		t.Fatalf("linux per-string limit = %d", argStringLimit("linux"))
	}
	for _, goos := range []string{"windows", "darwin", "freebsd", "plan9"} {
		if argStringLimit(goos) != 0 {
			t.Fatalf("argStringLimit(%q) = %d, want no invented per-string limit", goos, argStringLimit(goos))
		}
	}
	if err := checkArgvLimit([]string{strings.Repeat("a", 100000)}, "windows"); err != nil {
		t.Fatalf("windows argv limit = %v", err)
	}
	if err := checkArgvLimit([]string{strings.Repeat("a", 100000)}, "darwin"); err != nil {
		t.Fatalf("darwin argv limit = %v", err)
	}
	if err := checkEnvironmentLimit([]string{"A=1"}, "windows"); err != nil {
		t.Fatalf("windows environment limit = %v", err)
	}
	if err := checkArgvLimit([]string{strings.Repeat("a", linuxArgumentString)}, "linux"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("linux argv limit = %v", err)
	}
}

func TestViewUsesEmptyArraysAndPublicFieldsOnly(t *testing.T) {
	encoded, err := json.Marshal(Plan{}.View())
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"schema_version":1,"files":[],"tasks":[],"skipped":[]}` {
		t.Fatalf("empty view = %s", encoded)
	}
	plan := Plan{
		Files:   []string{"a.go"},
		Tasks:   []PlannedTask{{Name: "task", Cwd: "/root", Env: []string{"SECRET=x"}, Commands: [][]string{{"tool", "a.go"}}, Matched: map[string]struct{}{"a.go": {}}}},
		Skipped: []Skipped{{Name: "skip", Reason: "no-files"}},
	}
	encoded, err = json.Marshal(plan.View())
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"schema_version":1,"files":["a.go"],"tasks":[{"name":"task","cwd":"/root","commands":[["tool","a.go"]]}],"skipped":[{"name":"skip","reason":"no-files"}]}`; string(encoded) != want {
		t.Fatalf("view = %s", encoded)
	}
}

func TestDisplayPathOnlyNormalizesWindows(t *testing.T) {
	if got := displayPath(`a\b`, "windows"); got != "a/b" {
		t.Fatalf("windows = %q", got)
	}
	if got := displayPath(`a\b`, "linux"); got != `a\b` {
		t.Fatalf("linux = %q", got)
	}
	if got := normalizeFiles([]string{`a\b`, "a/b", "a/b"}, "windows"); !reflect.DeepEqual(got, []string{"a/b"}) {
		t.Fatalf("normalize = %q", got)
	}
}

func taskNames(plan Plan) []string {
	names := make([]string, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		names = append(names, task.Name)
	}
	return names
}

func keys(set map[string]struct{}) []string {
	result := make([]string, 0, len(set))
	for key := range set {
		result = append(result, key)
	}
	sort.Strings(result)
	return result
}

func intersects(left, right map[string]struct{}) bool {
	for key := range left {
		if _, exists := right[key]; exists {
			return true
		}
	}
	return false
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
