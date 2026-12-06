package runonstaged_test

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/config"
	"github.com/outelier/outgit/internal/runonstaged"
)

func TestSpecExampleConfigParsesAndPlans(t *testing.T) {
	root := t.TempDir()
	data, err := os.ReadFile(filepath.Join("..", "config", "testdata", "spec-example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Decode(data, root)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := runonstaged.BuildPlan(t.Context(), gitx.Repository{Root: root}, cfg, []string{"main.go"}, nil, false, runtime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		name string
		argv []string
	}{
		{"format-go", []string{"gofmt", "-w", "main.go"}},
		{"test-go", []string{"go", "test", "./..."}},
	}
	if len(plan.Tasks) != len(want) {
		t.Fatalf("tasks = %#v", plan.Tasks)
	}
	for i, task := range plan.Tasks {
		if task.Name != want[i].name || !reflect.DeepEqual(task.Commands, [][]string{want[i].argv}) {
			t.Fatalf("planned task = %#v, want %q %q", task, want[i].name, want[i].argv)
		}
	}
}
