package lifecycle

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/provision"
	"github.com/dashpay/dash-network-go/internal/rollout"
)

// journaledPair leaves the first batch of two validators journaled, with no
// host reached: the controller lost both applies before they arrived.
func journaledPair(t *testing.T, f *upgradeFixture, u UpgradePlan) []string {
	t.Helper()
	f.remote.before = func(q node.Request) error {
		if q.Action == "upgrade-apply" {
			return errors.New("lost before the host")
		}
		return nil
	}
	if _, e := f.run(t, u); e == nil || len(f.store.record.Upgrade.PendingNodes) != 2 {
		t.Fatal("batch not journaled", e)
	}
	f.remote.before = nil
	return slices.Clone(f.store.record.Upgrade.PendingNodes)
}

// others names validators of the first quorum that are not in the batch.
func others(f *upgradeFixture, batch []string, n int) []string {
	var out []string
	for _, v := range f.plan.Validators()[:12] {
		if !slices.Contains(batch, v.Name) && len(out) < n {
			out = append(out, v.Name)
		}
	}
	return out
}

// briefly runs an upgrade that is expected to stop in a health gate: the test
// runner's wait returns at once, so the gate would otherwise spin for the
// whole of the usual deadline.
func (f *upgradeFixture) briefly(u UpgradePlan) (provision.Record, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return f.runner.Upgrade(ctx, u)
}

func TestNativeResumeFinishesTheDownMemberAndSparesTheOneNotReached(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	if e := u.WithRollout(rollout.Options{Concurrency: 2}); e != nil {
		t.Fatal(e)
	}
	batch := journaledPair(t, f, u)
	down, spared := batch[0], batch[1]
	behind := others(f, batch, 3)
	stopped := refusal(t, "platform-stopped")
	applies := map[string]int{}
	f.remote.before = func(q node.Request) error {
		// One member's Platform was stopped by an apply whose answer was lost.
		if q.Action == "platform-status" && q.Target.Name == down && applies[down] == 0 {
			return stopped
		}
		return nil
	}
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Action == "upgrade-apply" {
			applies[q.Target.Name]++
		}
		if o.Platform != nil && slices.Contains(behind, q.Target.Name) {
			o.Platform.CatchingUp = true
		}
		return nil
	}
	// The other member still serves on its previous images. With one member
	// down and three validators behind, taking it too would leave seven of
	// twelve. The down member is finished; the serving one is not touched.
	_, e := f.briefly(u)
	record := f.store.record
	if e == nil || applies[down] != 1 || applies[spared] != 0 {
		t.Fatal(e, applies)
	}
	if !slices.Equal(record.Upgrade.PendingNodes, []string{down}) || !reflect.DeepEqual(record.Runtime.Images[spared], u.From[spared]) || record.Upgrade.Completed[spared] {
		t.Fatal("the member not reached was not returned to the queue", record.Upgrade.PendingNodes)
	}
	behind = nil
	result, e := f.run(t, u)
	if e != nil || result.Upgrade.Phase != "complete" || applies[spared] != 1 {
		t.Fatal(e, applies)
	}
}

func TestNativeResumeDoesNotWithdrawAMemberItCannotObserve(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	if e := u.WithRollout(rollout.Options{Concurrency: 2}); e != nil {
		t.Fatal(e)
	}
	batch := journaledPair(t, f, u)
	down, silent := batch[0], batch[1]
	behind := others(f, batch, 3)
	stopped := refusal(t, "platform-stopped")
	applies := map[string]int{}
	f.remote.before = func(q node.Request) error {
		if q.Action == "platform-status" && q.Target.Name == down && applies[down] == 0 {
			return stopped
		}
		// The other member's Platform cannot be asked: no answer says whether
		// it serves, on which images, or not at all.
		if q.Action == "platform-status" && q.Target.Name == silent && applies[silent] == 0 {
			return errors.New("connection reset")
		}
		return nil
	}
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Action == "upgrade-apply" {
			applies[q.Target.Name]++
		}
		if o.Platform != nil && slices.Contains(behind, q.Target.Name) {
			o.Platform.CatchingUp = true
		}
		return nil
	}
	// It may be serving, and the fleet cannot spare it: the member that is
	// down is finished first, then the run stops, the batch still journaled.
	_, e := f.run(t, u)
	if e == nil || !strings.Contains(e.Error(), "journaled batch not resumed") || !strings.Contains(e.Error(), silent) || applies[down] != 1 || applies[silent] != 0 {
		t.Fatal(e, applies)
	}
	if !slices.Equal(f.store.record.Upgrade.PendingNodes, batch) {
		t.Fatal("held member left the journal", f.store.record.Upgrade.PendingNodes)
	}
	// With the fleet whole again every quorum keeps its two thirds without
	// it, as when the batch was first admitted: it is reconciled as journaled.
	behind = nil
	result, e := f.run(t, u)
	if e != nil || result.Upgrade.Phase != "complete" || applies[silent] != 1 {
		t.Fatal(e, applies)
	}
}

func TestNativeMemberRestartedOnItsPreviousImagesIsNotTakenForUntouched(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	if e := u.WithRollout(rollout.Options{Concurrency: 2}); e != nil {
		t.Fatal(e)
	}
	batch := journaledPair(t, f, u)
	restarted := batch[0]
	behind := others(f, batch, 3)
	applies := 0
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Action == "upgrade-apply" {
			applies++
		}
		// Its services run the previous images, but not as the baseline saw
		// them: something restarted Drive. The journal without this member
		// would no longer be true, so it stays in its batch.
		if o.Platform != nil && q.Target.Name == restarted && applies == 0 {
			o.Platform.Restarts["drive"] = 1
		}
		if o.Platform != nil && slices.Contains(behind, q.Target.Name) {
			o.Platform.CatchingUp = true
		}
		return nil
	}
	if _, e := f.run(t, u); e == nil || !strings.Contains(e.Error(), "journaled batch not resumed") || !strings.Contains(e.Error(), restarted) || applies != 0 {
		t.Fatal(e, applies)
	}
	if !slices.Equal(f.store.record.Upgrade.PendingNodes, []string{restarted}) {
		t.Fatal(f.store.record.Upgrade.PendingNodes)
	}
}

// chain gives the miner host a Core height that moves only while it mines,
// and replaces a validator's Core only in the quiet part of the DKG cycle, as
// the host worker does (it gives up when no quiet height comes).
type chain struct {
	f      *upgradeFixture
	u      UpgradePlan
	height int64
	paused bool
}

func (c *chain) hook(q node.Request, o *node.Observation) error {
	leased(c.u, &c.paused, q, o)
	if o.Core != nil && q.Action == "core-status" && q.Target.Name == c.f.plan.Miner().Name {
		if !c.paused {
			c.height++
		}
		o.Core.Height, o.Core.Headers, o.Core.ChainLockHeight = c.height, c.height, c.height-1
	}
	return nil
}

func TestNativeCoreMemberLeftWithdrawnIsReplacedInAQuietWindow(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "core", "b")
	if e := u.WithRollout(rollout.Options{Concurrency: 2}); e != nil {
		t.Fatal(e)
	}
	c := &chain{f: f, u: u, height: 24 * 30}
	f.hook = c.hook
	batch := journaledPair(t, f, u)
	withdrawn := batch[0]
	if c.paused {
		t.Fatal("interrupted batch left the blocks held")
	}
	// The first run's apply stopped one member's Platform and went no
	// further: its Core still runs the previous image. The chain has moved on
	// since, to the start of a DKG cycle.
	c.height = 24 * 31
	stopped, drift := refusal(t, "platform-stopped"), refusal(t, "core-image-drift")
	replaced := map[string]bool{}
	f.remote.before = func(q node.Request) error {
		name := q.Target.Name
		for _, image := range q.Target.Images {
			// A Core that was not replaced runs the image the operation began with.
			if q.Action == "core-status" && image.Component == "core" && !replaced[name] && image.Pinned != u.From[name]["core"] {
				return drift
			}
		}
		if q.Action == "platform-status" && name == withdrawn && !replaced[name] {
			return stopped
		}
		if q.Action == "upgrade-apply" {
			if q.Target.Role == "validator" && (!c.paused || !quietDKG(c.height)) {
				return errors.New("no quiet DKG window for the Core replacement")
			}
			replaced[name] = true
		}
		return nil
	}
	result, e := f.run(t, u)
	if e != nil || result.Upgrade.Phase != "complete" || c.paused {
		t.Fatal(e, c.paused, c.height%24)
	}
}

func TestNativeFailureBeforeAPauseArrivesLeavesNoMiningClaim(t *testing.T) {
	never := refusal(t, "mining-never-paused")
	for _, failure := range []string{"before the pause is journaled", "before the pause reaches the host"} {
		t.Run(failure, func(t *testing.T) {
			f := upgradeSetup(t)
			u := f.change(t, "platform", "b")
			if e := u.WithRollout(rollout.Options{Concurrency: 2, PauseMining: true}); e != nil {
				t.Fatal(e)
			}
			resumes := 0
			f.hook = func(q node.Request, o *node.Observation) error {
				switch q.Action {
				case "rollout-mining-pause":
					return errors.New("connection refused")
				case "rollout-mining-resume":
					// The host never heard of a pause.
					resumes++
					return never
				}
				return nil
			}
			if failure == "before the pause is journaled" {
				f.store.failSave = func(r provision.Record) error {
					if r.Upgrade != nil && r.Upgrade.MiningPhase == "pausing" {
						return errors.New("journal unavailable")
					}
					return nil
				}
			}
			// What the run hands back is what its last journal write carries.
			record, e := f.run(t, u)
			if e == nil || miningHeld(record.Upgrade.MiningPhase) || node.RefusalReason(e) != "" {
				t.Fatal("journal still claims a pause that never arrived:", record.Upgrade.MiningPhase, e)
			}
			if failure == "before the pause is journaled" {
				if resumes != 0 || record.Upgrade.MiningPhase != "" || record.Upgrade.MiningContainerID != "" {
					t.Fatal("resume attempted for a pause that was never journaled", resumes, record.Upgrade.MiningPhase)
				}
				return
			}
			// Nothing reached any host: another plan may take this network.
			if resumes != 1 || !recoverableInterruptedUpgrade(f.store.record) {
				t.Fatal("zero-progress upgrade cannot be superseded", resumes, f.store.record.Upgrade.Phase, f.store.record.Upgrade.MiningPhase)
			}
		})
	}
}

func TestNativeAdoptedPauseIsRenewedBeforeItIsJudged(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	if e := u.WithRollout(rollout.Options{Concurrency: 2, PauseMining: true}); e != nil {
		t.Fatal(e)
	}
	paused, lost, renewals := false, true, 0
	expires := time.Time{}
	f.hook = func(q node.Request, o *node.Observation) error {
		switch q.Action {
		case "rollout-mining-pause":
			// As the host: a pause it already holds keeps the expiry it has.
			if !paused {
				paused, expires = true, time.Now().Add(15*time.Minute)
			}
		case "rollout-mining-renew":
			if !paused {
				return errors.New("no lease to renew")
			}
			renewals++
			expires = time.Now().Add(15 * time.Minute)
		case "rollout-mining-resume":
			if lost {
				return errors.New("connection lost")
			}
			paused = false
		case "upgrade-apply":
			if lost {
				return errors.New("connection lost")
			}
		}
		if q.MiningControl != nil {
			o.MiningPause = &node.MiningPause{OperationID: u.ID, ContainerID: q.MiningControl.ContainerID, Paused: paused, ExpiresAt: expires.Unix()}
		}
		if o.Core != nil && o.Core.Mining != nil {
			o.Core.Mining.Running = !paused
		}
		return nil
	}
	// The controller loses the hosts with the blocks held.
	if _, e := f.run(t, u); e == nil || !paused || !miningHeld(f.store.record.Upgrade.MiningPhase) {
		t.Fatal("interruption not constructed", e, paused)
	}
	// It comes back when the lease has ninety seconds left.
	lost, renewals, expires = false, 0, time.Now().Add(90*time.Second)
	result, e := f.run(t, u)
	if e != nil || result.Upgrade.Phase != "complete" || paused || renewals == 0 {
		t.Fatal(e, paused, renewals)
	}
}
