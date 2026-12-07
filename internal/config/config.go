package config

import (
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"

	coreconfig "github.com/outelier/core/config"
)

type Config struct {
	Version     int         `yaml:"version"`
	RunOnStaged RunOnStaged `yaml:"run-on-staged"`
	Hooks       Hooks       `yaml:"hooks"`
}

type Hooks map[string][][]string

type wireConfig struct {
	Version     int             `yaml:"version"`
	RunOnStaged wireRunOnStaged `yaml:"run-on-staged"`
	Hooks       Hooks           `yaml:"hooks"`
}

//go:embed testdata/init-starter.yaml
var starter []byte

func Load(workDir, explicit string) (Config, error) {
	return LoadAt(workDir, explicit, workDir)
}

// LoadAt keeps configuration discovery at workDir while validating task paths
// against gitRoot, so a nested --cwd does not redefine the task directory.
func LoadAt(workDir, explicit, gitRoot string) (Config, error) {
	value, err := coreconfig.Load[wireConfig](coreconfig.Options{
		CWD:  workDir,
		Path: explicit,
		Tool: "outgit",
	}, func(value wireConfig) error {
		return normalize(value).Validate(gitRoot)
	})
	if err != nil {
		return Config{}, err
	}
	return normalize(value), nil
}

func (c Config) Validate(workDir string) error {
	return validateConfig(c, workDir)
}

// supportedHookNames covers Husky's development hooks plus local ref and index changes.
var supportedHookNames = []string{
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

func SupportedHookNames() []string { return slices.Clone(supportedHookNames) }

// ValidateHookCommand reports whether a hook command is a non-empty executable
// followed by arguments that only use whole-element {args} placeholders. A
// placeholder may never be the executable and may never be embedded inside an
// argument; unknown placeholders are rejected. Arbitrary literal braces, such as
// those in JSON argv, are not placeholders and remain valid.
func ValidateHookCommand(command []string) error {
	return validateCommand(command, "{args}", "hook command")
}

func validateCommand(command []string, allowed, kind string) error {
	if len(command) == 0 {
		return fmt.Errorf("%s executable must not be empty", kind)
	}
	if command[0] == "" || placeholderToken.MatchString(command[0]) {
		return fmt.Errorf("%s executable must not be empty or a placeholder", kind)
	}
	for i, arg := range command[1:] {
		for _, token := range placeholderToken.FindAllString(arg, -1) {
			if token != arg {
				return fmt.Errorf("%s argument %d must not embed a placeholder", kind, i)
			}
			if token != allowed {
				return fmt.Errorf("%s argument %d uses an unsupported placeholder", kind, i)
			}
		}
	}
	return nil
}

var placeholderToken = regexp.MustCompile(`\{[A-Za-z_][A-Za-z0-9_]*\}`)

func IsHookName(name string) bool { return slices.Contains(supportedHookNames, name) }

func (c Config) HookNames() []string {
	result := make([]string, 0, len(c.Hooks))
	for name := range c.Hooks {
		result = append(result, name)
	}
	sort.Strings(result)
	return result
}

func Decode(section []byte, workDir string) (Config, error) {
	value, err := coreconfig.Decode[wireConfig](section, func(value wireConfig) error {
		return normalize(value).Validate(workDir)
	})
	if err != nil {
		return Config{}, err
	}
	return normalize(value), nil
}

func Starter() []byte {
	return append([]byte(nil), starter...)
}

func normalize(value wireConfig) Config {
	concurrency := 4
	if value.RunOnStaged.Concurrency != nil {
		concurrency = *value.RunOnStaged.Concurrency
	}
	if value.Hooks == nil {
		value.Hooks = Hooks{}
	}
	return Config{
		Version:     value.Version,
		RunOnStaged: RunOnStaged{Concurrency: concurrency, Tasks: value.RunOnStaged.Tasks},
		Hooks:       value.Hooks,
	}
}

func validateConfig(value Config, workDir string) error {
	if value.Version != 1 {
		return fmt.Errorf("version must be 1")
	}
	if err := value.RunOnStaged.validate(workDir); err != nil {
		return err
	}
	for name, commands := range value.Hooks {
		if !IsHookName(name) {
			return errors.New("hooks contain an unsupported hook name")
		}
		for i, command := range commands {
			if err := ValidateHookCommand(command); err != nil {
				return fmt.Errorf("hook command %d: %w", i, err)
			}
		}
	}
	return nil
}
