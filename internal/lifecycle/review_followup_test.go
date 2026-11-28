package lifecycle

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/rollout"
)

// A pause that was journaled and never confirmed may be written off once the
// miner host says it holds no lease. Until the host has answered, the journal
// must keep saying "pausing": a resume that did not reach the host used to
// leave "resuming", which reads as a pause the host once confirmed, and the
// host's "no such lease" was then an error on every later run.
func TestNativeUnconfirmedPauseStaysPausingUntilTheHostAnswers(t *testing.T) {
	never := refusal(t, "mining-never-paused")
	f := upgradeSetup(t)
	u := f.change(t, "core", "b")
	if e := u.WithRollout(rollout.Options{Concurrency: 2, PauseMining: true}); e != nil {
		t.Fatal(e)
	}
	paused, lost, resumes := false, true, 0
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Action == "rollout-mining-resume" {
			if lost {
				return errors.New("connection lost")
			}
			// The host holds no lease of this operation.
			resumes++
			return never
		}
		leased(u, &paused, q, o)
		if o.Core != nil && q.Action == "core-status" && q.Target.Name == f.plan.Miner().Name {
			if phase := f.store.record.Upgrade; phase != nil && (phase.MiningPhase == "pausing" || paused) {
				o.Core.Height, o.Core.Headers = 517, 517
			}
		}
		return nil
	}
	// Every validator is done and only the miner remains when the controller
	// is lost. The journal is then put where a controller that died right
	// after journaling its pause, before the host heard of it, leaves it.
	if _, e := f.run(t, u); e == nil || f.store.record.Upgrade.Completed[f.plan.Miner().Name] {
		t.Fatal("interruption not constructed", e)
	}
	f.store.record.Upgrade.MiningPhase = "pausing"
	paused = false
	// The next run cannot reach the miner host either.
	if _, e := f.run(t, u); e == nil || resumes != 0 {
		t.Fatal("unreachable host not constructed", e, resumes)
	}
	if phase := f.store.record.Upgrade.MiningPhase; phase != "pausing" {
		t.Fatal("an unconfirmed pause was journaled as", phase)
	}
	// Then the host answers: it never heard of a pause.
	lost = false
	result, e := f.run(t, u)
	if e != nil || result.Upgrade.Phase != "complete" || result.Upgrade.MiningPhase != "resumed" || resumes != 1 {
		t.Fatal("a pause that never arrived could not be written off:", e, result.Upgrade.MiningPhase, resumes)
	}
}

// An interrupted run left the miner paused and a batch journaled. The next run
// cannot settle that batch (its members cannot be observed, and the fleet
// cannot spare them), so it stops before it takes the pause up. The pause is
// this operation's all the same: it is restored on the way out, not left for
// the host's watchdog to end.
func TestNativeHeldBatchDoesNotLeaveAnAdoptedPauseHeld(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	if e := u.WithRollout(rollout.Options{Concurrency: 2, PauseMining: true}); e != nil {
		t.Fatal(e)
	}
	paused, lost, applies := false, true, 0
	var behind []string
	f.hook = func(q node.Request, o *node.Observation) error {
		switch q.Action {
		case "upgrade-apply":
			if lost {
				return errors.New("connection lost")
			}
			applies++
		case "rollout-mining-resume":
			if lost {
				return errors.New("connection lost")
			}
		}
		leased(u, &paused, q, o)
		if o.Platform != nil && slices.Contains(behind, q.Target.Name) {
			o.Platform.CatchingUp = true
		}
		return nil
	}
	if _, e := f.run(t, u); e == nil || !paused || len(f.store.record.Upgrade.PendingNodes) != 2 {
		t.Fatal("interruption not constructed", e, paused)
	}
	batch := slices.Clone(f.store.record.Upgrade.PendingNodes)
	// The journal is left where a controller that died outright leaves it.
	f.store.record.Upgrade.MiningPhase = "paused"
	lost, behind = false, others(f, batch, 3)
	f.remote.before = func(q node.Request) error {
		if q.Action == "platform-status" && slices.Contains(batch, q.Target.Name) {
			return errors.New("connection reset")
		}
		return nil
	}
	_, e := f.run(t, u)
	if e == nil || !strings.Contains(e.Error(), "journaled batch not resumed") || applies != 0 {
		t.Fatal("held batch not constructed", e, applies)
	}
	if paused || f.store.record.Upgrade.MiningPhase != "resumed" {
		t.Fatal("the miner was left paused by a run that stopped before taking the pause up:", paused, f.store.record.Upgrade.MiningPhase)
	}
	if !slices.Equal(f.store.record.Upgrade.PendingNodes, batch) {
		t.Fatal("held members left the journal", f.store.record.Upgrade.PendingNodes)
	}
}
