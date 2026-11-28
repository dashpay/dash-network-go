package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/node"
)

// A deploy or stop that cannot even reach the fleet must leave a ready
// network's record as it found it: an upgrade requires "network-ready".
func TestFailedPreflightLeavesAReadyNetworkReady(t *testing.T) {
	for _, stop := range []bool{false, true} {
		p, r, s, f := setup(t)
		if _, err := execute(t, p, r); err != nil {
			t.Fatal(err)
		}
		revision, start := s.record.Revision, len(f.calls)
		f.before = func(q node.Request) error {
			if q.Target.Name == p.Targets[3].Name {
				return errors.New("host unreachable")
			}
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := r.Execute(ctx, p, stop)
		cancel()
		if err == nil || !strings.Contains(err.Error(), p.Targets[3].Name) {
			t.Fatal("accepted an unreachable host", err)
		}
		if len(f.calls)-start != len(p.Targets) {
			t.Fatal("preflight did not ask every target", len(f.calls)-start)
		}
		for _, q := range f.calls[start:] {
			if q.Action != "inspect" {
				t.Fatal("mutated before the fleet preflight passed:", q.Action)
			}
		}
		if d := s.record.Deployment; d.Phase != "network-ready" || d.Stage != "ready" || s.record.Revision != revision || s.record.LastError != "" || s.owner != "" {
			t.Fatalf("failed preflight changed a ready network: phase %q stage %q", d.Phase, d.Stage)
		}
		if err = s.record.Validate(p.Bootstrap.Compute); err != nil {
			t.Fatal(err)
		}
		f.before = nil
		if got, err := execute(t, p, r); err != nil || got.Deployment.Phase != "network-ready" {
			t.Fatal("ready network could not be deployed again", err)
		}
	}
}
