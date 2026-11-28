package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The result of an apply is written once, to a file that must not exist yet.
// That is checked before anything is read or contacted: an apply that changed
// the seed and then could not write its result cannot be repeated.
func TestSeedTLSRefusesExistingOutputBeforeAnyAccess(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "result.json")
	if err := os.WriteFile(existing, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"seed-tls-apply", "--plan", filepath.Join(dir, "no-plan.json"), "--confirm", "x"},
		{"seed-tls-rollback", "--plan", filepath.Join(dir, "no-plan.json"), "--confirm", "x"},
		{"seed-tls-inspect", "--target", filepath.Join(dir, "no-target.json")},
		{"seed-tls-doctor", "--target", filepath.Join(dir, "no-target.json")},
	} {
		t.Run(args[0], func(t *testing.T) {
			var out, errout bytes.Buffer
			err := Run(context.Background(), append(args, "--out", existing), &out, &errout, "test")
			// The plan and target files do not exist either: the output is refused first.
			if err == nil || !strings.Contains(err.Error(), "output already exists") {
				t.Fatalf("existing output not refused first: %v", err)
			}
			if b, _ := os.ReadFile(existing); string(b) != "{}\n" {
				t.Fatal("existing output changed")
			}
		})
	}
}
