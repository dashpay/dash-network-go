package lifecycle

import (
	"errors"
	"strings"
	"testing"

	"github.com/dashpay/dash-network-go/internal/provision"
)

// A checkpoint that the journal refuses must not cost the interruption record:
// the runner may not count a revision the journal never stored.
func TestFailedCheckpointStillRecordsTheDeploymentInterruption(t *testing.T) {
	p, r, s, _ := setup(t)
	saves := 0
	s.failSave = func(provision.Record) error {
		if saves++; saves == 3 {
			return errors.New("journal unavailable")
		}
		return nil
	}
	if _, err := execute(t, p, r); err == nil || saves < 4 {
		t.Fatal("expected the checkpoint failure and a later interruption write", err, saves)
	}
	if s.record.Deployment == nil || s.record.Deployment.Phase != "interrupted" || !strings.Contains(s.record.LastError, "journal unavailable") || s.owner != "" {
		t.Fatalf("interruption lost: %+v, error %q", s.record.Deployment, s.record.LastError)
	}
	s.failSave = nil
	if got, err := execute(t, p, r); err != nil || got.Deployment.Phase != "network-ready" {
		t.Fatal("resume after a failed checkpoint", err)
	}
}
