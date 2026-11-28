package provision

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The journal write that fails is the one before the first launch. Whether it
// was refused or stored with its answer lost, the interruption must land: the
// runner may not count a revision the journal never stored.
func TestFailedCheckpointStillRecordsTheInterruption(t *testing.T) {
	for _, kind := range []string{"refused", "stored, acknowledgement lost"} {
		t.Run(kind, func(t *testing.T) {
			p, c, s := setup(t)
			failed := false
			once := func(r Record) error {
				if !failed && r.Nodes[p.Targets[0].Name].Phase == "launching" {
					failed = true
					return errors.New("journal unavailable")
				}
				return nil
			}
			if kind == "refused" {
				s.failSave = once
			} else {
				s.lostAck = once
			}
			if _, err := run(context.Background(), p, c, s, "runner-1"); err == nil || !failed {
				t.Fatal("expected the checkpoint failure", err)
			}
			if s.record.Phase != "interrupted" || !strings.Contains(s.record.LastError, "journal unavailable") || s.owner != "" {
				t.Fatalf("interruption lost: phase %q, error %q", s.record.Phase, s.record.LastError)
			}
			if len(c.Requests) != 0 {
				t.Fatal("launched past a failed checkpoint")
			}
		})
	}
}
