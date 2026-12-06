package recover

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outgit/internal/runonstaged/txn"
	"github.com/outelier/outgit/internal/testgit"
)

func TestRecoverExplainsVerifiedOutcome(t *testing.T) {
	for _, phase := range []string{txn.PhasePrepared, txn.PhaseCommitted, "unknown"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			if err := testgit.Init(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			repo, err := gitx.Discover(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			transaction, err := txn.Begin(t.Context(), repo, "report")
			if err != nil {
				t.Fatal(err)
			}
			if err := transaction.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(repo.GitDir, "outgit", "run-on-staged", "journal.json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var journal txn.Journal
			if err := json.Unmarshal(data, &journal); err != nil {
				t.Fatal(err)
			}
			journal.Phase = phase
			data, err = json.Marshal(journal)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			err = Recover(t.Context(), repo, false, &output)
			want := map[string]string{txn.PhasePrepared: "Transaction restored.", txn.PhaseCommitted: "Transaction finalized.", "unknown": "Recovery required"}
			if (err != nil) != (phase == "unknown") || !strings.Contains(output.String(), want[phase]) {
				t.Fatalf("recover %q = %q, %v", phase, output.String(), err)
			}
		})
	}
}
