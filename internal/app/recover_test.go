package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
)

func TestRecoverCommandDoesNotLoadConfiguration(t *testing.T) {
	root := initRepository(t)
	writeConfig(t, root, "invalid: [\n")
	result := runCLI(t, root, "", "--json", "run-on-staged", "recover")
	if result.code != cli.ExitOK || result.out != "{\"schema_version\":1,\"state\":\"none\",\"journal\":\"\"}\n" || result.err != "" {
		t.Fatalf("recover = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(root, ".git", "outgit")); !os.IsNotExist(err) {
		t.Fatalf("recovery without a journal created state: %v", err)
	}
}

func TestRecoverCommandRejectsTaskArguments(t *testing.T) {
	for _, args := range [][]string{{"additional"}, {"--scope", "src"}, {"--serial"}} {
		command := append([]string{"run-on-staged", "recover"}, args...)
		result := runCLI(t, t.TempDir(), "", command...)
		if result.code != cli.ExitUsage || !strings.Contains(result.err, "run-on-staged recover does not accept arguments") {
			t.Errorf("%q = %+v", command, result)
		}
	}
}

func TestRecoverCommandRequiresRepository(t *testing.T) {
	if result := runCLI(t, t.TempDir(), "", "run-on-staged", "recover"); result.code != cli.ExitError {
		t.Fatalf("recover outside repository = %+v", result)
	}
}

func TestRecoverQuietSuppressesOnlyHumanOutput(t *testing.T) {
	root := initRepository(t)
	if result := runCLI(t, root, "", "--quiet", "run-on-staged", "recover"); result.code != cli.ExitOK || result.out != "" || result.err != "" {
		t.Fatalf("quiet recover = %+v", result)
	}
	if result := runCLI(t, root, "", "--quiet", "--json", "run-on-staged", "recover"); result.code != cli.ExitOK || !strings.Contains(result.out, `"state":"none"`) {
		t.Fatalf("quiet JSON recovery = %+v", result)
	}
}

func TestRecoverDryRunExplainsLeaseIsNotAcquired(t *testing.T) {
	root := initRepository(t)
	result := runCLI(t, root, "", "run-on-staged", "recover", "--dry-run")
	if result.code != cli.ExitOK || !strings.Contains(result.out, "No transaction") || !strings.Contains(result.out, "does not acquire the lease") {
		t.Fatalf("recover --dry-run = %+v", result)
	}
}

func TestStandaloneRecoverIsNotACommand(t *testing.T) {
	result := runCLI(t, initRepository(t), "", "recover")
	if result.code != cli.ExitUsage || result.out != "" {
		t.Fatalf("standalone recover = %+v", result)
	}
}
