package managed

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// behind is a validator that answers in full but is not serving: it is still
// catching up, at the height it has reached.
func behind(o *Observation, height int64) {
	o.Chain.CatchingUp = true
	o.Chain.PlatformHeight, o.Chain.DAPIHeight = height, height
}

func TestReferenceHeightIsTheLowestAHealthyValidatorReports(t *testing.T) {
	s, _, _, _ := setup(t)
	alter := func(change func(name string, o *Observation)) Snapshot {
		out := s
		out.Nodes = map[string]Observation{}
		for name, o := range s.Nodes {
			o = clone(o)
			change(name, &o)
			out.Nodes[name] = o
		}
		return out
	}
	top := s.Nodes["validator-01"].Chain.PlatformHeight
	// A validator that fell behind answers with the height it stopped at.
	if got := referenceHeight(alter(func(name string, o *Observation) {
		if name == "validator-03" {
			behind(o, 40)
		}
	})); got != top {
		t.Fatal("a validator that is catching up lowered the reference", got, top)
	}
	// Healthy validators are a block or two apart: each must have the block.
	if got := referenceHeight(alter(func(name string, o *Observation) {
		if name == "validator-03" {
			o.Chain.PlatformHeight, o.Chain.DAPIHeight = top-2, top-2
		}
	})); got != top-2 {
		t.Fatal("reference above a healthy validator's height", got)
	}
	if got := referenceHeight(alter(func(name string, o *Observation) {
		if name == "validator-03" {
			platformDown(o)
		}
	})); got != top {
		t.Fatal("a validator without Platform moved the reference", got)
	}
	// Nobody healthy: the lowest height reported still compares blocks.
	if got := referenceHeight(alter(func(name string, o *Observation) {
		behind(o, o.Chain.PlatformHeight)
		if name == "validator-03" {
			behind(o, 40)
		}
	})); got != 40 {
		t.Fatal("no reference although validators report heights", got)
	}
}

// A validator left behind at height 40 must not move the comparison down to
// height 40: the fork is above it.
func TestDoctorSeesAForkAboveAValidatorThatFellBehind(t *testing.T) {
	s, r, _, b := setup(t)
	b.observe = func(q Request, o *Observation) {
		switch q.Target.Name {
		case "validator-03":
			behind(o, 40)
			if q.ReferenceHeight > 40 {
				platformDown(o) // it has no such block yet
			}
		case "validator-07":
			if q.ReferenceHeight > 40 {
				o.Chain.PlatformHash = h64("another-block")
			}
		}
	}
	ctx, c := deadline()
	defer c()
	h, err := Doctor(ctx, s, b, time.Second, r.Wait)
	if err != nil || disagreement(h) == "" {
		t.Fatal("fork above the lagging validator not seen", err, h.Problems)
	}
}

// A fork is reported once, under no validator's name, whatever the order in
// which the validators are listed.
func TestForkIsReportedForTheFleetInEitherOrder(t *testing.T) {
	for _, witness := range []string{"validator-01", "validator-13"} {
		s, _, _, b := setup(t)
		first := Observe(context.Background(), s.Fleet, b, 0)
		b.observe = func(q Request, o *Observation) {
			if q.Target.Name == witness {
				o.Chain.PlatformHash = h64("another-block")
			}
		}
		h := assessHealth(s, first, Observe(context.Background(), s.Fleet, b, referenceHeight(first)), nil, "test", true)
		forks := 0
		for _, p := range h.Problems {
			if strings.Contains(p, "consensus block disagreement") {
				forks++
				for _, target := range s.Fleet.Targets {
					if strings.HasPrefix(p, target.Name+": ") {
						t.Fatal("a fork attributed to one validator", p)
					}
				}
			}
		}
		if forks != 1 || disagreement(h) == "" {
			t.Fatal(witness, h.Problems)
		}
	}
}

// The validator that shows the other block may itself be unhealthy, and may be
// unreachable a round later. The readiness gate used to set such a report
// aside when the unhealthy validator was the one it was attributed to, and
// then passed once that validator had gone silent.
func TestReadinessStopsOnAForkItsWitnessCannotRepeat(t *testing.T) {
	for _, witness := range []string{"validator-01", "validator-29"} {
		t.Run(witness, func(t *testing.T) {
			p, r, b := coreRollout(t, "validator-10")
			var mu sync.Mutex
			sweeps, gone := 0, false
			r.Remote = stagingBackend(func(ctx context.Context, q Request) (Observation, error) {
				if q.Action != "observe" || q.Target.Name != witness {
					return b.Call(ctx, q)
				}
				mu.Lock()
				defer mu.Unlock()
				if gone {
					return Observation{}, errors.New("ssh: connection timed out")
				}
				o, err := b.Call(ctx, q)
				o.Chain.CatchingUp = true
				// The second sweep is the first that asks for a block.
				if sweeps++; sweeps == 2 {
					o.Chain.PlatformHash = h64("another-block")
					gone = true
				}
				return o, err
			})
			waits := 0
			r.Wait = func(context.Context, time.Duration) error {
				if waits++; waits > 6 {
					return context.DeadlineExceeded
				}
				return nil
			}
			ctx, c := deadline()
			defer c()
			_, err := r.planHealth(ctx, p)
			if err == nil || !strings.Contains(err.Error(), "consensus block disagreement") {
				t.Fatal("the gate forgot a fork it had seen", err, waits)
			}
		})
	}
}

// The same on the gate after a batch, which samples once and is asked again.
func TestRolloutStopsOnAForkSeenOnceAfterABatch(t *testing.T) {
	for _, witness := range []string{"validator-01", "validator-29"} {
		t.Run(witness, func(t *testing.T) {
			chosen := []string{"validator-25", "validator-26"}
			p, r, b := coreRollout(t, chosen...)
			var mu sync.Mutex
			replaced, gone := false, false
			r.Remote = stagingBackend(func(ctx context.Context, q Request) (Observation, error) {
				mu.Lock()
				defer mu.Unlock()
				if q.Action == "apply" {
					replaced = true
				}
				if q.Action != "observe" || q.Target.Name != witness {
					return b.Call(ctx, q)
				}
				if gone {
					return Observation{}, errors.New("ssh: connection timed out")
				}
				o, err := b.Call(ctx, q)
				o.Chain.CatchingUp = true
				if replaced && q.ReferenceHeight > 0 {
					o.Chain.PlatformHash = h64("another-block")
					gone = true
				}
				return o, err
			})
			ctx, c := deadline()
			defer c()
			record, err := r.Execute(ctx, p)
			if err == nil || !strings.Contains(err.Error(), "consensus block disagreement") || record.Phase == "complete" {
				t.Fatal("the rollout went on after a fork", err, record.Phase)
			}
			if got := applied(b); !slices.Equal(got, chosen[:1]) || len(b.paused) != 0 {
				t.Fatal("withdrew another validator, or left mining paused", got, b.paused)
			}
		})
	}
}

// A validator that answers in full reports its own identity. Being unhealthy
// (still catching up) does not make another identity acceptable; only a host
// that could not be read proves nothing.
func TestReadinessStopsOnAnotherIdentityFromAValidatorThatIsCatchingUp(t *testing.T) {
	for _, unread := range []bool{false, true} {
		p, r, b := coreRollout(t, "validator-10")
		previous := b.base.observe
		b.base.observe = func(q Request, o *Observation) {
			previous(q, o)
			if q.Target.Name == "validator-29" {
				o.Chain.CatchingUp = true
				o.Chain.PlatformNodeID = h64("foreign")[:40]
				if unread {
					platformDown(o)
				}
			}
		}
		waits := 0
		r.Wait = func(context.Context, time.Duration) error {
			if waits++; waits > 6 {
				return context.DeadlineExceeded
			}
			return nil
		}
		ctx, c := deadline()
		h, err := r.planHealth(ctx, p)
		c()
		if unread {
			if err != nil || !h.Nodes["validator-10"].Healthy {
				t.Fatal("a validator that could not be read stopped the gate", err, h.Problems)
			}
		} else if err == nil || !strings.Contains(err.Error(), "identity/configuration/protocol changed") {
			t.Fatal("another identity accepted from a validator that answered in full", err)
		}
	}
}
