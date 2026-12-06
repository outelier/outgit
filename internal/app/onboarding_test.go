package app

import (
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestOnboardingPinsExactBootstrapRC(t *testing.T) {
	const version = "0.1.0-rc.0"
	dir := t.TempDir()
	binary := filepath.Join(dir, "outgit")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-X main.version="+version, "-o", binary, "../../cmd/outgit")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build bootstrap RC: %v\n%s", err, data)
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	resolved, err := exec.LookPath("outgit")
	if err != nil || resolved != binary {
		t.Fatalf("PATH resolved outgit to %q, want %q: %v", resolved, binary, err)
	}
	data, err = os.ReadFile(resolved)
	if err != nil || sha256.Sum256(data) != digest {
		t.Fatalf("resolved RC does not match the selected bytes: %v", err)
	}
	output, err := exec.CommandContext(t.Context(), resolved, "--version").Output()
	if err != nil || string(output) != version+"\n" {
		t.Fatalf("bootstrap version = %q, want bare version %q: %v", output, version, err)
	}
}
