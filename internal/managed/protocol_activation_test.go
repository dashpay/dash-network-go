package managed

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// replacedReport makes every validator the rollout has replaced report the
// Platform protocol that report() chooses for it. A host reports the version
// its Tenderdash started with, so after the network has activated a new one,
// that is how the change appears: on each validator as it is restarted.
func replacedReport(b *fleetBackend, report func(name string) uint32) {
	replaced := map[string]bool{} // read and written under the backend's lock
	previous := b.base.observe
	b.base.observe = func(q Request, o *Observation) {
		previous(q, o)
		if replaced[q.Target.Name] {
			o.Chain.PlatformProtocol = report(q.Target.Name)
		}
	}
	b.base.after = func(q Request) error {
		replaced[q.Target.Name] = replaced[q.Target.Name] || q.Action == "apply"
		return nil
	}
}

// The network activates a Platform protocol version at an epoch boundary, and
// an operation is not what decides when. On Testnet one activated four hours
// into a rollout. A validator replaced after that reads "identity/
// configuration/protocol changed" against the plan; the operation stops, and
// neither its own plan nor a new one can be run.
func TestRolloutCompletesAcrossAProtocolActivation(t *testing.T) {
	chosen := []string{"validator-25", "validator-26", "validator-27"}
	for name, everyone := range map[string]bool{"each replaced validator in turn": false, "every validator at once": true} {
		t.Run(name, func(t *testing.T) {
			p, r, b := coreRollout(t, chosen...)
			planned := p.Snapshot.Nodes[chosen[0]].Chain.PlatformProtocol
			replacedReport(b, func(string) uint32 { return planned + 1 })
			if everyone {
				// All of them restarted (a release that restarts Tenderdash).
				activated := false
				previous, after := b.base.observe, b.base.after
				b.base.observe = func(q Request, o *Observation) {
					previous(q, o)
					if activated && q.Target.Role == "validator" {
						o.Chain.PlatformProtocol = planned + 1
					}
				}
				b.base.after = func(q Request) error {
					activated = activated || q.Action == "apply"
					return after(q)
				}
			}
			ctx, c := deadline()
			defer c()
			record, err := r.Execute(ctx, p)
			if err != nil || record.Phase != "complete" || record.MiningPhase != "resumed" || len(b.paused) != 0 {
				t.Fatal(err, record.Phase, record.MiningPhase, b.paused)
			}
			if got := applied(b); !slices.Equal(got, chosen) {
				t.Fatal("applied", got)
			}
			for _, name := range chosen {
				if b.base.nodes[name].Chain.PlatformProtocol != planned+1 {
					t.Fatal("the activation was not observed", name)
				}
			}
		})
	}
}

// What is accepted is one version up. Anything else on a replaced validator
// still stops the rollout before the next one is withdrawn.
func TestRolloutStillStopsOnAProtocolThatIsNotTheNextOne(t *testing.T) {
	chosen := []string{"validator-25", "validator-26", "validator-27"}
	for name, step := range map[string]int{"two versions up": 2, "a lower version": -1} {
		t.Run(name, func(t *testing.T) {
			p, r, b := coreRollout(t, chosen...)
			planned := p.Snapshot.Nodes[chosen[0]].Chain.PlatformProtocol
			replacedReport(b, func(string) uint32 { return uint32(int(planned) + step) })
			ctx, c := deadline()
			defer c()
			record, err := r.Execute(ctx, p)
			if err == nil || record.Phase == "complete" {
				t.Fatal("accepted", err, record.Phase)
			}
			if got := applied(b); !slices.Equal(got, chosen[:1]) || len(b.paused) != 0 {
				t.Fatal("withdrew another validator, or left mining paused", got, b.paused)
			}
		})
	}
}

// Validators that restarted since the activation report the new version next
// to others that still report the old one. The readiness gate, which ends on
// a changed identity at once, must not take that for one.
func TestReadinessAcceptsValidatorsOnEitherSideOfAnActivation(t *testing.T) {
	p, r, b := coreRollout(t, "validator-25")
	planned := p.Snapshot.Nodes["validator-25"].Chain.PlatformProtocol
	previous := b.base.observe
	b.base.observe = func(q Request, o *Observation) {
		previous(q, o)
		if q.Target.Role == "validator" && strings.HasSuffix(q.Target.Name, "5") {
			o.Chain.PlatformProtocol = planned + 1
		}
	}
	r.Wait = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
	ctx, c := deadline()
	defer c()
	h, err := r.planHealth(ctx, p)
	if err != nil || !h.Healthy {
		t.Fatal(err, h.Problems)
	}
}

func TestOrdinaryPlanAcceptsOnlyOneProtocolStepUp(t *testing.T) {
	s, _, _, _ := setup(t)
	p, err := Build(s, "upgrade", "platform", "", pins(s, "platform", "b"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	target := s.Fleet.Targets[0]
	base := s.Nodes[target.Name]
	at := func(protocol uint32) Observation {
		o := clone(base)
		o.Chain.PlatformProtocol = protocol
		return o
	}
	for _, c := range []struct {
		first, current uint32
		same           bool
	}{
		{14, 14, true}, {14, 15, true}, {15, 15, true},
		{0, 15, true}, // the first sample could not read Platform
		{15, 14, false}, {13, 14, false}, {14, 16, false}, {14, 13, false}, {16, 16, false},
	} {
		if got := samePlannedIdentity(base, at(c.first), at(c.current), target, &p); got != c.same {
			t.Fatalf("protocol %d then %d against planned 14: %v", c.first, c.current, got)
		}
	}
	// A doctor run compares a snapshot with the fleet, under no operation.
	if samePlannedIdentity(base, at(14), at(15), target, nil) {
		t.Fatal("a comparison without a plan accepted another protocol")
	}
	// Everything else about the identity stays exact.
	foreign := at(15)
	foreign.Chain.ProTxHash = h64("foreign")
	if samePlannedIdentity(base, at(14), foreign, target, &p) {
		t.Fatal("an activation excused another identity")
	}
}

// The exit for an operation that an activation stopped: its own plan resumes.
func TestOperationInterruptedBeforeAnActivationResumesAfterIt(t *testing.T) {
	s, r, m, b := setup(t)
	enroll(t, s, r)
	p, err := Build(s, "upgrade", "tenderdash", "", pins(s, "tenderdash", "b"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	lost := false
	b.after = func(q Request) error {
		if q.Action == "apply" && !lost {
			lost = true
			return errors.New("lost-after-apply")
		}
		return nil
	}
	ctx, c := deadline()
	defer c()
	if _, err = r.Execute(ctx, p); err == nil || m.r.Phase != "interrupted" {
		t.Fatal(err, m.r.Phase)
	}
	b.after = nil
	for name, o := range b.nodes {
		o.Chain.PlatformProtocol++
		b.nodes[name] = o
	}
	waits := 0
	r.Wait = func(ctx context.Context, _ time.Duration) error {
		if waits++; waits > 200 {
			return context.DeadlineExceeded
		}
		return ctx.Err()
	}
	record, err := r.Execute(ctx, p)
	if err != nil || record.Phase != "complete" {
		t.Fatal(err, record.Phase, record.LastError)
	}
}
