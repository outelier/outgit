package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDocumentedHookNames(t *testing.T) {
	want := []string{
		"applypatch-msg",
		"commit-msg",
		"post-applypatch",
		"post-checkout",
		"post-commit",
		"post-index-change",
		"post-merge",
		"post-rewrite",
		"pre-applypatch",
		"pre-auto-gc",
		"pre-commit",
		"pre-merge-commit",
		"pre-push",
		"pre-rebase",
		"prepare-commit-msg",
		"reference-transaction",
	}
	if got := SupportedHookNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("SupportedHookNames() = %v, want %v", got, want)
	}

	document := "version: 1\nhooks:\n"
	for _, name := range want {
		if !IsHookName(name) {
			t.Errorf("IsHookName(%q) = false", name)
		}
		document += "  " + name + ": [[tool]]\n"
	}
	value, err := Decode([]byte(document), t.TempDir())
	if err != nil {
		t.Fatalf("Decode rejected documented hooks: %v", err)
	}
	if got := value.HookNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("HookNames() = %v, want %v", got, want)
	}

	for _, name := range []string{
		"pre-receive",
		"update",
		"post-receive",
		"post-update",
		"push-to-checkout",
		"proc-receive",
		"fsmonitor-watchman",
		"fsmonitor-watchmanv2",
		"p4-changelist",
		"p4-prepare-changelist",
		"p4-post-changelist",
		"p4-pre-submit",
		"sendemail-validate",
		"../pre-commit",
		"PRE-COMMIT",
		"pre_commit",
		"unknown-hook",
	} {
		if IsHookName(name) {
			t.Errorf("IsHookName(%q) = true", name)
		}
		if _, err := Decode([]byte("version: 1\nhooks:\n  "+name+": [[tool]]\n"), t.TempDir()); err == nil {
			t.Errorf("Decode accepted hook name %q", name)
		}
	}
}

func TestSpecDefaultsAndValidation(t *testing.T) {
	got, err := Decode([]byte("version: 1\nrun-on-staged:\n  tasks: []\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.RunOnStaged.Concurrency != 4 || len(got.RunOnStaged.Tasks) != 0 {
		t.Fatalf("decoded config = %#v", got)
	}
	if got.Hooks == nil {
		t.Fatal("hooks map is nil")
	}
	if _, err := Decode([]byte("version: 1\nrun-on-staged:\n  concurrency: 0\n  tasks: []\n"), t.TempDir()); err == nil {
		t.Fatal("explicit zero concurrency was accepted")
	}

	valid := Config{
		Version: 1,
		RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "check", Include: []string{"**/*.go"},
			Commands: [][]string{{"go", "test", "./..."}},
		}}},
		Hooks: Hooks{"pre-commit": {{"outgit", "run-on-staged"}}},
	}
	if err := valid.Validate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if got := valid.HookNames(); !reflect.DeepEqual(got, []string{"pre-commit"}) {
		t.Fatalf("HookNames() = %v", got)
	}
}

func TestConfigFallbackAndUnifiedSection(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "out.yaml", "outgit:\n  version: 1\n  run-on-staged:\n    tasks: []\n")
	got, err := Load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.RunOnStaged.Concurrency != 4 {
		t.Fatalf("fallback config = %#v", got)
	}

	writeFile(t, dir, "outgit.yaml", "version: [bad\n")
	if _, err := Load(dir, ""); err == nil {
		t.Fatal("malformed dedicated config unexpectedly fell back")
	}
}

func TestConfigRejectsUnknownDuplicateAndEnvGitKeys(t *testing.T) {
	cases := []string{
		"version: 1\nunknown: true\n",
		"version: 1\nstaged:\n  tasks: []\n",
		"version: 1\nversion: 1\n",
		"version: 1\nrun-on-staged:\n  tasks: [{name: x, include: [x], commands: [[go]], env: {GIT_INDEX_FILE: x}}]\n",
		"version: 1\nrun-on-staged:\n  tasks: [{name: x, include: [x], commands: [[go]], env: {gIt_home: x}}]\n",
	}
	for _, source := range cases {
		t.Run(strings.Split(source, "\n")[1], func(t *testing.T) {
			if _, err := Decode([]byte(source), t.TempDir()); err == nil {
				t.Fatal("invalid configuration unexpectedly decoded")
			}
		})
	}
}

func TestInitWritesCommentedStarterAndRefusesOverwrite(t *testing.T) {
	first := Starter()
	if len(first) == 0 || !bytes.Contains(first, []byte("#")) {
		t.Fatal("starter is not commented")
	}
	if _, err := Decode(first, t.TempDir()); err != nil {
		t.Fatalf("starter does not decode: %v", err)
	}
}

func TestLoadReadsAndDecodesOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "outgit.yaml")
	writeFile(t, dir, "outgit.yaml", "version: 1\nrun-on-staged:\n  tasks: []\n")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || got.Version != 1 {
		t.Fatalf("load changed or misread selected file: %#v", got)
	}
}

func TestLoadAtValidatesAgainstGitRoot(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "nested")
	if err := os.MkdirAll(filepath.Join(workDir, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "shared"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, workDir, "outgit.yaml", "version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [\"**/*\"]\n      cwd: shared\n      commands: [[tool]]\n")
	if _, err := LoadAt(workDir, "", root); err == nil {
		t.Fatal("LoadAt accepted a cwd that is only valid relative to the nested workdir")
	}
	if err := os.Remove(filepath.Join(root, "shared")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAt(workDir, "", root)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Version != 1 || len(loaded.RunOnStaged.Tasks) != 1 {
		t.Fatalf("LoadAt = %#v", loaded)
	}
}

func TestResolveRunOnStagedCwdRejectsGenericInputs(t *testing.T) {
	root := t.TempDir()
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	missing, err := ResolveRunOnStagedCwd(root, "missing")
	if err != nil || missing != filepath.Join(physicalRoot, "missing") {
		t.Fatalf("missing cwd = %q, %v", missing, err)
	}
	for _, cwd := range []string{"../x", "/absolute", `dir\sub`, "C:dir", `C:\dir`, "a:b"} {
		if _, err := ResolveRunOnStagedCwd(root, cwd); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
			t.Fatalf("cwd %q error = %v", cwd, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveRunOnStagedCwd(root, "file"); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
		t.Fatalf("file cwd error = %v", err)
	}
	if _, err := ResolveRunOnStagedCwd(filepath.Join(t.TempDir(), "missing-root"), ""); err == nil {
		t.Fatal("missing root was accepted")
	}
}

func TestResolveRunOnStagedCwdSharedPolicy(t *testing.T) {
	root := t.TempDir()
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for name, target := range map[string]string{
		"relative-in":  "real",
		"absolute-in":  filepath.Join(root, "real"),
		"relative-out": "../" + filepath.Base(outside),
		"absolute-out": outside,
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			if name == "relative-in" {
				t.Skipf("symlinks are unavailable: %v", err)
			}
			continue
		}
	}
	resolved, err := ResolveRunOnStagedCwd(root, "relative-in")
	if err != nil || resolved != filepath.Join(physicalRoot, "real") {
		t.Fatalf("relative in-tree alias = %q, %v", resolved, err)
	}
	if _, err := ResolveRunOnStagedCwd(root, "absolute-in"); err == nil {
		t.Fatal("absolute in-tree symlink was accepted; policy must fail closed")
	}
	for _, cwd := range []string{"relative-out", "absolute-out", "relative-out/missing"} {
		if _, err := ResolveRunOnStagedCwd(root, cwd); err == nil {
			t.Fatalf("escaping cwd %q was accepted", cwd)
		}
	}
	missing, err := ResolveRunOnStagedCwd(root, "missing")
	if err != nil || missing != filepath.Join(physicalRoot, "missing") {
		t.Fatalf("missing cwd = %q, %v", missing, err)
	}
	if _, err := ResolveRunOnStagedCwd(root, "file"); err == nil {
		t.Fatal("file cwd was accepted")
	}
	if _, err := ResolveRunOnStagedCwd(root, ".."); err == nil {
		t.Fatal("parent cwd was accepted")
	}
	fileRoot := filepath.Join(t.TempDir(), "root-file")
	if err := os.WriteFile(fileRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveRunOnStagedCwd(fileRoot, ""); err == nil {
		t.Fatal("file root was accepted")
	}
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err == nil {
		if _, err := ResolveRunOnStagedCwd(root, "loop"); err == nil {
			t.Fatal("symlink loop was accepted")
		}
	}
	sentinel := errors.New("symlink evaluation failed")
	saved := evalSymlinks
	calls := 0
	evalSymlinks = func(path string) (string, error) {
		calls++
		if calls == 1 {
			return path, nil
		}
		return "", sentinel
	}
	t.Cleanup(func() { evalSymlinks = saved })
	if _, err := ResolveRunOnStagedCwd(root, ""); !errors.Is(err, sentinel) {
		t.Fatalf("physical evaluation error = %v", err)
	}
	evalSymlinks = saved
}

func TestValidateRunOnStagedPatternsAndDuplicateFiles(t *testing.T) {
	base := func(commands [][]string, include, exclude []string) Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: include, Exclude: exclude, Commands: commands,
		}}}}
	}
	for _, command := range [][]string{
		{"tool", "{files}", "{files}"},
	} {
		if err := base([][]string{command}, []string{"**/*"}, nil).Validate(t.TempDir()); err == nil {
			t.Fatalf("duplicate placeholder command %q was accepted", command)
		}
	}
	for _, patterns := range [][2][]string{
		{{"["}, nil},
		{
			{"/absolute"}, nil},
		{nil, {""}},
		{nil, {"["}},
	} {
		if err := base([][]string{{"tool"}}, patterns[0], patterns[1]).Validate(t.TempDir()); err == nil {
			t.Fatalf("invalid patterns %q were accepted", patterns)
		}
	}
	if err := base([][]string{{"tool", "{files}"}}, []string{"**/*.{js,ts}"}, []string{"**/*.generated.*"}).Validate(t.TempDir()); err != nil {
		t.Fatalf("valid patterns were rejected: %v", err)
	}
}

func TestValidateDoesNotMutate(t *testing.T) {
	config := Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 4, Tasks: []RunOnStagedTask{{
		Name: "check", Include: []string{"**/*.go"}, Commands: [][]string{{"go"}},
	}}}}
	before := config
	if err := config.Validate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(config, before) {
		t.Fatalf("Validate mutated config: before %#v after %#v", before, config)
	}
}

func TestValidationRejectsMalformedValues(t *testing.T) {
	base := func() Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"**/*"}, Commands: [][]string{{"tool"}},
		}}}}
	}
	checks := []struct {
		name string
		edit func(*Config)
	}{
		{"version", func(c *Config) { c.Version = 2 }},
		{"zero concurrency", func(c *Config) { c.RunOnStaged.Concurrency = 0 }},
		{"empty name", func(c *Config) { c.RunOnStaged.Tasks[0].Name = "" }},
		{"duplicate name", func(c *Config) { c.RunOnStaged.Tasks = append(c.RunOnStaged.Tasks, c.RunOnStaged.Tasks[0]) }},
		{"empty include", func(c *Config) { c.RunOnStaged.Tasks[0].Include = nil }},
		{"missing commands", func(c *Config) { c.RunOnStaged.Tasks[0].Commands = nil }},
		{"empty command", func(c *Config) { c.RunOnStaged.Tasks[0].Commands = [][]string{{}} }},
		{"empty executable", func(c *Config) { c.RunOnStaged.Tasks[0].Commands = [][]string{{""}} }},
		{"unknown hook", func(c *Config) { c.Hooks = Hooks{"fsmonitor-watchmanv2": {{"tool"}}} }},
		{"empty hook command", func(c *Config) { c.Hooks = Hooks{"pre-push": {{}}} }},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			value := base()
			check.edit(&value)
			if err := value.Validate(t.TempDir()); err == nil {
				t.Fatal("invalid value was accepted")
			}
		})
	}
}

func TestValidationRejectsCwdEscapeAndReservedEnv(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	value := Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
		Name: "task", Include: []string{"x"}, Commands: [][]string{{"tool"}}, Cwd: "../outside",
	}}}}
	if err := value.Validate(dir); err == nil {
		t.Fatal("parent traversal was accepted")
	}
	value.RunOnStaged.Tasks[0].Cwd = "link"
	if err := value.Validate(dir); err == nil {
		t.Fatal("symlink escape was accepted")
	}
	value.RunOnStaged.Tasks[0].Cwd = ""
	value.RunOnStaged.Tasks[0].Env = map[string]string{"GIT_INDEX_FILE": "x"}
	if err := value.Validate(dir); err == nil {
		t.Fatal("reserved environment key was accepted")
	}
}

func TestDecodedHooksAreNonNilAndValidateEveryCommand(t *testing.T) {
	value, err := Decode([]byte("version: 1\nhooks:\n  pre-commit: [[pre]]\n  commit-msg: [[commit]]\n  pre-push: [[push]]\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if value.Hooks == nil || len(value.Hooks) != 3 {
		t.Fatalf("decoded hooks = %#v", value.Hooks)
	}
	if got := value.HookNames(); !reflect.DeepEqual(got, []string{"commit-msg", "pre-commit", "pre-push"}) {
		t.Fatalf("HookNames() = %v", got)
	}
	for _, name := range []string{"pre-commit", "commit-msg", "pre-push"} {
		invalid := value
		invalid.Hooks = Hooks{name: {{}}}
		if err := invalid.Validate(t.TempDir()); err == nil {
			t.Fatalf("empty %s command was accepted", name)
		}
	}
}

func TestCwdValidationHandlesExistingMissingAndInvalidPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := func(cwd string) Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"x"}, Cwd: cwd, Commands: [][]string{{"tool"}},
		}}}}
	}
	for _, cwd := range []string{"", "existing", "missing"} {
		if err := base(cwd).Validate(dir); err != nil {
			t.Fatalf("cwd %q rejected: %v", cwd, err)
		}
	}
	for _, cwd := range []string{"/absolute", `nested\\dir`, `C:\\absolute`, `C:relative`} {
		if err := base(cwd).Validate(dir); err == nil {
			t.Fatalf("invalid cwd %q was accepted", cwd)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := base("file").Validate(dir); err == nil {
		t.Fatal("non-directory cwd was accepted")
	}
	if err := base("missing").Validate(""); err != nil {
		t.Fatalf("empty work root rejected: %v", err)
	}
	missingRoot := filepath.Join(t.TempDir(), "missing-root")
	if _, err := Decode([]byte("version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [x]\n      cwd: child\n      commands: [[tool]]\n"), missingRoot); err == nil {
		t.Fatal("missing work root was accepted")
	}
}

func TestEnvKeyValidationRejectsEveryNonNameForm(t *testing.T) {
	for _, key := range []string{"", "1START", "bad-key", "café", "GIT_INDEX_FILE"} {
		value := Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"x"}, Commands: [][]string{{"tool"}},
			Env: map[string]string{key: "value"},
		}}}}
		if err := value.Validate(t.TempDir()); err == nil {
			t.Fatalf("invalid environment key %q was accepted", key)
		}
	}
}

func TestValidationDiagnosticsDoNotExposeUnsafeValues(t *testing.T) {
	value := Config{
		Version: 1,
		RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"x"}, Commands: [][]string{{"tool"}},
			Env: map[string]string{"SECRET_ENV_VALUE": "x"},
		}}},
		Hooks: Hooks{"foreign-secret-hook": {{"tool"}}},
	}
	err := value.Validate(t.TempDir())
	if err == nil || strings.Contains(err.Error(), "foreign-secret-hook") || strings.Contains(err.Error(), "SECRET_ENV_VALUE") {
		t.Fatalf("unsafe validation diagnostic: %v", err)
	}
}

func TestValidateHookCommandPlaceholderBoundary(t *testing.T) {
	allowed := []struct {
		name    string
		command []string
	}{
		{"whole args", []string{"commitlint", "--edit", "{args}"}},
		{"repeated whole args", []string{"tool", "{args}", "{args}"}},
		{"json argv", []string{"tool", "--set", `{"key":"value"}`}},
		{"single braces", []string{"tool", "{}"}},
		{"literal spaced braces", []string{"tool", "{ not an identifier }"}},
		{"plain arguments", []string{"tool", "plain", "-x"}},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if err := ValidateHookCommand(tc.command); err != nil {
				t.Fatalf("ValidateHookCommand(%q) = %v", tc.command, err)
			}
		})
	}

	rejected := []struct {
		name    string
		command []string
	}{
		{"empty", nil},
		{"empty executable", []string{""}},
		{"placeholder executable", []string{"{args}"}},
		{"embedded placeholder executable", []string{"pre{args}"}},
		{"mismatched files", []string{"tool", "{files}"}},
		{"unknown", []string{"tool", "{nope}"}},
		{"embedded", []string{"tool", "pre{args}post"}},
		{"adjacent embedded", []string{"tool", "{args}{args}"}},
	}
	for _, tc := range rejected {
		t.Run("rejected/"+tc.name, func(t *testing.T) {
			if err := ValidateHookCommand(tc.command); err == nil {
				t.Fatalf("ValidateHookCommand(%q) accepted", tc.command)
			}
		})
	}
}

func TestValidateRunOnStagedCommandPlaceholderBoundary(t *testing.T) {
	base := func(commands [][]string) Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"**/*"}, Commands: commands,
		}}}}
	}
	allowed := []struct {
		name     string
		commands [][]string
	}{
		{"files", [][]string{{"gofmt", "-w", "{files}"}}},
		{"plain", [][]string{{"go", "test", "./..."}}},
		{"json", [][]string{{"tool", "--set", `{"key":"value"}`}}},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if err := base(tc.commands).Validate(t.TempDir()); err != nil {
				t.Fatalf("Validate = %v", err)
			}
		})
	}
	rejected := []struct {
		name     string
		commands [][]string
	}{
		{"args", [][]string{{"tool", "{args}"}}},
		{"unknown", [][]string{{"tool", "{nope}"}}},
		{"embedded", [][]string{{"tool", "pre{files}post"}}},
		{"executable", [][]string{{"{files}"}}},
	}
	for _, tc := range rejected {
		t.Run("rejected/"+tc.name, func(t *testing.T) {
			if err := base(tc.commands).Validate(t.TempDir()); err == nil {
				t.Fatalf("Validate accepted %v", tc.commands)
			}
		})
	}
}

func TestValidateHookCommandBoundaryThroughConfig(t *testing.T) {
	base := func(hooks Hooks) Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1}, Hooks: hooks}
	}
	if err := base(Hooks{"commit-msg": {{"commitlint", "--edit", "{args}"}}}).Validate(t.TempDir()); err != nil {
		t.Fatalf("whole args hook rejected: %v", err)
	}
	for _, hooks := range []Hooks{
		{"pre-commit": {{"tool", "{files}"}}},
		{"pre-commit": {{"tool", "pre{args}"}}},
		{"pre-commit": {{"{args}"}}},
	} {
		if err := base(hooks).Validate(t.TempDir()); err == nil {
			t.Fatalf("Validate accepted hook %v", hooks)
		}
	}
}

func writeFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}
