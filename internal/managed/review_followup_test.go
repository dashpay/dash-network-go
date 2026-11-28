package managed

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// A journaled member that cannot be observed is reconciled only if the fleet
// can spare it. The count of voting power reads each validator's own health;
// two blocks at one height are no single validator's report. With the fleet
// whole the count would spare the member, and the fork must still stop it.
func TestManagedResumeDoesNotWithdrawADoubtfulMemberUnderAFork(t *testing.T) {
	p, r, hosts, batch := journaledPair(t)
	doubtful := batch[1]
	hosts.silent = doubtful
	const witness = "validator-07"
	if slices.Contains(batch, witness) {
		t.Fatal("fixture changed: the witness is in the batch")
	}
	previous := hosts.b.base.observe
	hosts.b.base.observe = func(q Request, o *Observation) {
		if previous != nil {
			previous(q, o)
		}
		if q.Target.Name == witness && q.ReferenceHeight > 0 {
			o.Chain.PlatformHash = h64("another-block")
		}
	}
	ctx, c := deadline()
	defer c()
	record, err := r.Execute(ctx, p)
	if err == nil || !strings.Contains(err.Error(), "journaled batch not resumed") || !strings.Contains(err.Error(), disagreementProblem) {
		t.Fatal("a fork did not stop the journaled batch:", err)
	}
	if hosts.applied(doubtful) != 0 || !slices.Contains(record.PendingTargets, doubtful) {
		t.Fatal("a member that may be serving was withdrawn under a fork", hosts.applies, record.PendingTargets)
	}
}

// pausedRun is a reviewed Core rollout whose first run lost its hosts with the
// miners held: the apply never arrived, and of the resumes that followed, only
// those the test lets through.
type pausedRun struct {
	mu     sync.Mutex
	b      *fleetBackend
	lose   func(Request) bool
	before func(Request) error
}

func (h *pausedRun) Call(ctx context.Context, q Request) (Observation, error) {
	h.mu.Lock()
	lose, before := h.lose, h.before
	h.mu.Unlock()
	if lose != nil && lose(q) {
		return Observation{}, errors.New("connection lost")
	}
	if before != nil {
		if err := before(q); err != nil {
			return Observation{}, err
		}
	}
	return h.b.Call(ctx, q)
}
func (h *pausedRun) set(lose func(Request) bool, before func(Request) error) {
	h.mu.Lock()
	h.lose, h.before = lose, before
	h.mu.Unlock()
}

func interruptedUnderPause(t *testing.T, lose func(Request) bool) (Plan, Runner, *fleetBackend, *pausedRun, *memory) {
	t.Helper()
	p, r, b := coreRollout(t, "validator-25", "validator-26")
	hosts := &pausedRun{b: b, lose: lose}
	r.Remote = hosts
	ctx, c := deadline()
	defer c()
	if _, err := r.Execute(ctx, p); err == nil {
		t.Fatal("interruption not constructed")
	}
	hosts.set(nil, nil)
	b.calls = nil
	return p, r, b, hosts, r.Store.(*memory)
}

// A pause the hosts confirmed is adopted as what it is. Were the journal put
// back to "pausing" for the adoption, a controller that died right then would
// leave a journal that no longer says the pause was ever confirmed: the next
// run, coming after the hosts' watchdogs had restored mining, would pause anew
// without a word about the blocks that came while batch members were down.
func TestRolloutAdoptedPauseStaysPausedInTheJournal(t *testing.T) {
	p, r, b, hosts, store := interruptedUnderPause(t, func(q Request) bool { return q.Action == "apply" || q.Action == "mining_resume" })
	if len(b.paused) != 2 {
		t.Fatal("interruption not constructed", b.paused)
	}
	// The journal is left where a controller that died outright leaves it.
	store.r.MiningPhase = "paused"
	// The next controller adopts the pause and dies at once: the journal is
	// whatever it held when the first host was asked.
	var died atomic.Pointer[Record]
	hosts.set(func(q Request) bool { return died.Load() != nil }, func(q Request) error {
		if q.Action == "mining_pause" && died.Load() == nil {
			journal := clone(store.r)
			died.Store(&journal)
			return errors.New("controller died")
		}
		return nil
	})
	ctx, c := deadline()
	defer c()
	if _, err := r.Execute(ctx, p); err == nil || died.Load() == nil {
		t.Fatal("adoption not constructed", err)
	}
	if died.Load().MiningPhase != "paused" {
		t.Fatal("an adopted pause was journaled as", died.Load().MiningPhase)
	}
	// Fifteen minutes on, each host's watchdog has restored its miner.
	store.r, store.owner = *died.Load(), ""
	hosts.set(nil, nil)
	b.paused, b.calls = map[string]bool{}, nil
	record, err := r.Execute(ctx, p)
	if err == nil || !strings.Contains(err.Error(), "mining pause expired") || record.MiningPhase != "resumed" {
		t.Fatal("an expired pause was taken up again without a word:", err, record.MiningPhase)
	}
	for _, q := range b.calls {
		if q.Action == "mining_pause" || q.Action == "apply" {
			t.Fatal("rollout went on after its pause had expired:", q.Action)
		}
	}
}

// A new pause is this operation's to restore once its intent is journaled. If
// that write fails, no host was asked for anything: nothing is resumed, and
// the journal claims no mining state.
func TestRolloutPauseThatWasNeverJournaledIsNotResumed(t *testing.T) {
	p, r, b := coreRollout(t, "validator-25", "validator-26")
	m := r.Store.(*memory)
	r.Store = &faultyStore{memory: m, fail: func(r Record) bool { return r.MiningPhase == "pausing" }}
	ctx, c := deadline()
	defer c()
	_, err := r.Execute(ctx, p)
	if err == nil || !strings.Contains(err.Error(), "journal unavailable") {
		t.Fatal("expected the failed journal write", err)
	}
	for _, q := range b.calls {
		if strings.HasPrefix(q.Action, "mining_") && q.Action != "mining_status" {
			t.Fatal("a miner was asked for a pause that was never journaled:", q.Action)
		}
	}
	if m.r.MiningPhase != "" || m.r.Phase != "interrupted" {
		t.Fatal("journal claims a mining state for a pause that never began:", m.r.MiningPhase, m.r.Phase)
	}
}

// An interrupted run restored one miner and could not reach the other: the
// journal says "resuming", and one miner is still held.
func resumingWithOneMinerHeld(t *testing.T) (Plan, Runner, *fleetBackend, *pausedRun, *memory) {
	t.Helper()
	p, r, b, hosts, store := interruptedUnderPause(t, func(q Request) bool {
		return q.Action == "apply" || (q.Action == "mining_resume" && q.Target.Name == "miner-2")
	})
	if store.r.MiningPhase != "resuming" || len(b.paused) != 1 || !b.paused["miner-2"] {
		t.Fatal("half-finished resume not constructed", store.r.MiningPhase, b.paused)
	}
	return p, r, b, hosts, store
}

// Such a pause is still this operation's to restore. A run that stops before
// it stops any miner (here: a journaled member that may be serving, in a fleet
// that cannot spare it) must not leave the second miner held.
func TestRolloutHalfFinishedResumeIsFinishedOnAnEarlyExit(t *testing.T) {
	p, r, b, hosts, store := resumingWithOneMinerHeld(t)
	behind := []string{"validator-03", "validator-04", "validator-05", "validator-06"}
	previous := b.base.observe
	b.base.observe = func(q Request, o *Observation) {
		if previous != nil {
			previous(q, o)
		}
		o.Chain.CatchingUp = slices.Contains(behind, q.Target.Name)
	}
	hosts.set(func(q Request) bool { return q.Action == "observe" && q.Target.Name == "validator-25" }, nil)
	ctx, c := deadline()
	defer c()
	record, err := r.Execute(ctx, p)
	if err == nil || !strings.Contains(err.Error(), "journaled batch not resumed") {
		t.Fatal("early exit not constructed", err)
	}
	if len(b.paused) != 0 || record.MiningPhase != "resumed" || store.r.MiningPhase != "resumed" {
		t.Fatal("a miner was left held by a run that paused nothing:", b.paused, record.MiningPhase, store.r.MiningPhase)
	}
	for _, q := range b.calls {
		if q.Action == "mining_pause" || q.Action == "apply" {
			t.Fatal("the held run went on:", q.Action)
		}
	}
}

// A run that goes on finishes the resume first: the pause it then takes is a
// new one, on miners that all run.
func TestRolloutHalfFinishedResumeIsFinishedBeforeANewPause(t *testing.T) {
	p, r, b, _, _ := resumingWithOneMinerHeld(t)
	ctx, c := deadline()
	defer c()
	record, err := r.Execute(ctx, p)
	if err != nil || record.Phase != "complete" || record.MiningPhase != "resumed" || len(b.paused) != 0 {
		t.Fatal(err, record.Phase, record.MiningPhase, b.paused)
	}
	restored := false
	for _, q := range b.calls {
		if q.Action == "mining_resume" && q.Target.Name == "miner-2" {
			restored = true
		}
		if q.Action == "mining_pause" {
			if !restored {
				t.Fatal("paused anew over a resume that was never finished")
			}
			break
		}
	}
}
