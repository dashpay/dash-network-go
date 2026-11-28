package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/provision"
	"github.com/dashpay/dash-network-go/internal/rollout"
)

func (u *UpgradePlan) WithRollout(options rollout.Options) error {
	if options.PauseMining {
		options.Miners = []string{u.Deployment.Miner().Name}
	}
	if options.PauseMining || u.Scope == "core" {
		options.MiningRecipe = node.MiningDigest()
	}
	u.Rollout = &options
	u.ID = ""
	u.ID = hash(*u)
	return u.Validate()
}
func (u UpgradePlan) validateRollout() error {
	if u.Rollout == nil {
		return nil
	}
	if err := u.Rollout.Validate(); err != nil {
		return err
	}
	if u.Rollout.PauseMining && !slices.Equal(u.Rollout.Miners, []string{u.Deployment.Miner().Name}) {
		return errors.New("pause must name the deployment's exact owned miner")
	}
	if (u.Rollout.PauseMining || u.Scope == "core") && !node.MiningRecipeCompatible(u.Rollout.MiningRecipe) {
		return errors.New("mining control recipe changed; replan with exact executor")
	}
	return nil
}

// A host refuses to report a service whose running image is not the one the
// journal intends for it. For a journaled batch member that is the signature
// of a node the rollout has not reached: still serving on its previous images.
// The worker reports it with the stage it had reached ("core-status:..."), so
// only its reason is compared.
func untouched(s samples) bool {
	if len(s.reasons) != len(s.problems) {
		return false
	}
	for _, reason := range s.reasons {
		if reason != "running-image-drift" {
			return false
		}
	}
	return len(s.problems) > 0
}
func serving(t node.Target, s samples) bool {
	return len(s.problems) == 0 && s.core != nil && s.core.Synced && (t.Role != "validator" || (s.core.MasternodeState == "READY" && s.platform != nil && !s.platform.CatchingUp))
}

// fault reports a refusal that names something wrong with the service asked
// about. A busy host says nothing about its services, and an image other than
// the one asked about is a service running on another.
func fault(reason string) bool {
	return reason != "" && reason != "running-image-drift" && !busyReason(reason)
}

// down reports a journaled batch member shown not to be serving: by its own
// answer, or by a refusal that names a fault. Finishing its replacement takes
// no voting power from the fleet.
func down(t node.Target, s samples) bool {
	if len(s.reasons) == len(s.problems) && slices.ContainsFunc(s.reasons, fault) {
		return true
	}
	if s.core != nil && (!s.core.Synced || (t.Role == "validator" && s.core.MasternodeState != "READY")) {
		return true
	}
	return s.platform != nil && s.platform.CatchingUp
}

// undisturbed reports a node observed on its previous images that serves with
// the very processes the operation's baseline recorded: the rollout has not
// reached it, and the journal without it stays true.
func undisturbed(t node.Target, s samples, b provision.Preservation) bool {
	if !serving(t, s) || !preservedCore(s.core, b) {
		return false
	}
	if t.Role == "validator" {
		for _, component := range []string{"drive", "tenderdash", "dapi", "gateway"} {
			if s.platform.Containers[component] != b.Containers[component] || s.platform.Restarts[component] != b.Restarts[component] {
				return false
			}
		}
	}
	return true
}

// corePrevious reports a node whose Core may still run its previous image: it
// neither answered on the journaled one nor was refused for a fault of its own
// (stopped, or not ready on the new image). The host replaces such a
// validator's Core only in the quiet part of the DKG cycle.
func corePrevious(s samples) bool {
	if s.core != nil {
		return false
	}
	for i, problem := range s.problems {
		if strings.HasPrefix(problem, "Core: ") && i < len(s.reasons) && fault(s.reasons[i]) {
			return false
		}
	}
	return true
}

// journaledBatch settles what a resume does with the batch the journal says
// was being replaced. The journal records intent only, and the fleet may have
// degraded since that batch was admitted, so each member is taken for what it
// is now:
//
//   - A member that serves on the journaled images, or is shown to be down, is
//     reconciled as journaled. Finishing it withdraws nothing.
//   - A member the rollout never reached (it serves on its previous images,
//     with the processes of the operation's baseline) leaves the batch, and
//     the journal names its previous images again. It is withdrawn later, in
//     a batch admitted against the fleet as it then is.
//   - A member that could not be observed, or that answers in a way that fits
//     neither, may still be serving. It is reconciled only if every quorum
//     keeps more than two thirds without it. Otherwise it stays journaled:
//     the members above are reconciled first, then the run stops (hold).
//
// quiet reports that a member's Core may still run its previous image, so the
// blocks must be held from a quiet DKG window, as for a new Core batch.
func (e *execution) journaledBatch(u UpgradePlan) (targets []node.Target, quiet bool, hold, err error) {
	observed := e.runner.sample(e.ctx, e.p, e.r, 0)
	journaled := slices.Clone(e.r.Upgrade.PendingNodes)
	var returned []string
	var doubtful []node.Target
	doubt := map[string]bool{}
	for _, t := range upgradeOrder(e.p, u.Scope) {
		if !slices.Contains(journaled, t.Name) {
			continue
		}
		s := observed[t.Name]
		if serving(t, s) || down(t, s) {
			continue
		}
		if untouched(s) {
			previous := e.r
			runtime := *e.r.Runtime
			runtime.Images = cloneImages(e.r.Runtime.Images)
			runtime.Images[t.Name] = cloneImages(u.From)[t.Name]
			previous.Runtime = &runtime
			if s = e.runner.observe(e.ctx, e.p, previous, t, 0); undisturbed(t, s, e.r.Upgrade.Baseline[t.Name]) {
				// As it serves: a healthy validator, and a witness of its quorum.
				observed[t.Name] = s
				returned = append(returned, t.Name)
				continue
			}
		}
		doubtful, doubt[t.Name] = append(doubtful, t), true
	}
	if len(returned) > 0 {
		e.r.Upgrade.PendingNodes = slices.DeleteFunc(slices.Clone(journaled), func(name string) bool { return slices.Contains(returned, name) })
		for _, name := range returned {
			e.r.Runtime.Images[name] = cloneImages(u.From)[name]
			e.report("upgrade " + name + " was journaled but never reached; it returns to the queue")
		}
		if err = e.save(); err != nil {
			return
		}
	}
	if len(doubtful) > 0 {
		if x := e.admission(doubtful, observed, journaled); x != nil {
			var names []string
			for _, t := range doubtful {
				names = append(names, t.Name)
			}
			hold = fmt.Errorf("journaled batch not resumed: %s may still be serving, and the fleet cannot spare it: %w", strings.Join(names, ", "), x)
		}
	}
	for _, name := range e.r.Upgrade.PendingNodes {
		for _, t := range upgradeOrder(e.p, u.Scope) {
			if t.Name == name && (hold == nil || !doubt[name]) {
				targets = append(targets, t)
				quiet = quiet || (u.Scope == "core" && t.Role == "validator" && corePrevious(observed[name]))
			}
		}
	}
	return
}

func (e *execution) batchAdmission(targets []node.Target, observed map[string]samples) error {
	return e.admission(targets, observed, nil)
}

// A journaled batch member that reports no validator set (it is down, or was
// not observed) is not asked for one: it cannot report, and counts as lost.
func (e *execution) admission(targets []node.Target, observed map[string]samples, journaled []string) error {
	excluded := map[string]bool{}
	for _, t := range targets {
		if t.Role == "validator" {
			excluded[strings.ToLower(e.r.Deployment.Nodes[t.Name].ProTxHash)] = true
		}
	}
	if len(excluded) == 0 {
		return nil
	}
	healthy := map[string]bool{}
	for _, t := range e.p.Validators() {
		s := observed[t.Name]
		if s.core != nil && s.core.Synced && s.core.MasternodeState == "READY" && s.platform != nil && !s.platform.CatchingUp && s.platform.Height > 0 {
			healthy[strings.ToLower(e.r.Deployment.Nodes[t.Name].ProTxHash)] = true
		}
	}
	for _, t := range e.p.Validators() {
		s := observed[t.Name]
		if s.platform == nil && slices.Contains(journaled, t.Name) {
			continue
		}
		if s.platform == nil || len(s.platform.Validators) < platformQuorumMinimum {
			return errors.New("batch quorum membership unavailable")
		}
		remaining := 0
		for _, id := range s.platform.Validators {
			if healthy[strings.ToLower(id)] && !excluded[strings.ToLower(id)] {
				remaining++
			}
		}
		if remaining <= 2*len(s.platform.Validators)/3 {
			return fmt.Errorf("requested batch lacks observed >2/3 remaining voting power at %s; reduce concurrency", t.Name)
		}
	}
	return nil
}

// miningHeld reports a journal that may still own a pause on the miner host.
func miningHeld(phase string) bool {
	return phase == "pausing" || phase == "paused" || phase == "resuming"
}

func (e *execution) miningRequest(u UpgradePlan, action string) node.Request {
	q := runtimeRequest(e.p, e.r, e.p.Miner(), action)
	q.MiningControl = &node.MiningControl{OperationID: u.ID, ContainerID: e.r.Upgrade.MiningContainerID, RecipeSHA256: u.Rollout.MiningRecipe}
	return q
}

// The miner host's lock is non-blocking and every observation of that host
// takes it too, so a mining control call can meet a health sample, and the
// renewer can meet either. Nothing ran on a busy host: ask again shortly. A
// host that stays busy, and every other failure, is returned as before.
var hostBusyRetry = 3 * time.Second

const hostBusyAttempts = 6

func busyReason(reason string) bool { return reason == "host-busy" }
func hostBusy(err error) bool       { return busyReason(node.RefusalReason(err)) }
func (e *execution) miningCall(ctx context.Context, q node.Request) (o node.Observation, err error) {
	for attempt := 1; ; attempt++ {
		o, err = e.runner.Remote.Call(ctx, q)
		if err == nil || !hostBusy(err) || attempt == hostBusyAttempts {
			return o, err
		}
		timer := time.NewTimer(hostBusyRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return o, err
		case <-timer.C:
		}
	}
}

// A new lease runs for fifteen minutes. One with less than this left is a
// pause adopted from an interrupted run, with the expiry that run gave it.
const adoptedLease = 10 * time.Minute

func (e *execution) checkMining(u UpgradePlan, action string) error {
	o, err := e.miningCall(e.ctx, e.miningRequest(u, action))
	if err != nil {
		return err
	}
	// The host answers a pause it already holds with that pause, unextended.
	// Renew it before judging it, or a resume in the lease's last minutes
	// gives up a pause it holds, with a validator's Core perhaps still down.
	if p := o.MiningPause; action == "rollout-mining-pause" && p != nil && p.Paused && p.OperationID == u.ID && p.ExpiresAt < time.Now().Add(adoptedLease).Unix() {
		if o, err = e.miningCall(e.ctx, e.miningRequest(u, "rollout-mining-renew")); err != nil {
			return err
		}
	}
	if o.MiningPause == nil || !o.MiningPause.Paused || o.MiningPause.OperationID != u.ID || o.MiningPause.ContainerID != e.r.Upgrade.MiningContainerID || o.MiningPause.ExpiresAt < time.Now().Add(2*time.Minute).Unix() {
		return errors.New("owned mining lease lost; stop rollout")
	}
	return nil
}

// journalPause records the intent to pause before any request for it reaches
// the miner host. Until it is journaled there is nothing to restore; a save
// that failed leaves the journal's mining state as it was.
func (e *execution) journalPause() error {
	o, err := e.call(e.p.Miner(), "core-status", nil)
	if err != nil {
		return err
	}
	if o.Core == nil || o.Core.Mining == nil || len(o.Core.Mining.ContainerID) != 64 {
		return errors.New("owned mining baseline unavailable")
	}
	container, phase := e.r.Upgrade.MiningContainerID, e.r.Upgrade.MiningPhase
	e.r.Upgrade.MiningContainerID = o.Core.Mining.ContainerID
	// A pause the host once confirmed stays one: only a pause nobody ever
	// confirmed may later be written off as never having arrived.
	if phase != "paused" && phase != "resuming" {
		e.r.Upgrade.MiningPhase = "pausing"
	}
	if err = e.save(); err != nil {
		e.r.Upgrade.MiningContainerID, e.r.Upgrade.MiningPhase = container, phase
	}
	return err
}

// quiet: the blocks must stop in the quiet part of the DKG cycle, because a
// validator's Core is replaced under this pause.
func (e *execution) pauseRolloutMining(u UpgradePlan, quiet bool) error {
	deadline := time.Now().Add(e.cycleWait())
	for {
		if quiet {
			o, err := e.call(e.p.Miner(), "core-status", nil)
			if err != nil {
				return err
			}
			if o.Core == nil || !quietDKG(o.Core.Height) {
				if time.Now().After(deadline) {
					return errors.New("no quiet DKG window before batch")
				}
				if err = e.pause(2 * time.Second); err != nil {
					return err
				}
				continue
			}
		}
		if err := e.checkMining(u, "rollout-mining-pause"); err != nil {
			return err
		}
		if !quiet {
			break
		}
		o, err := e.call(e.p.Miner(), "core-status", nil)
		if err == nil && o.Core != nil && quietDKG(o.Core.Height) {
			break
		}
		if err = e.resumeRolloutMining(u); err != nil {
			return err
		}
		e.r.Upgrade.MiningPhase = "pausing"
	}
	e.runner.miningPaused = true
	e.r.Upgrade.MiningPhase = "paused"
	e.report("owned mining paused for the reviewed upgrade")
	return e.save()
}

// A pause that was journaled but never confirmed, and of which the miner host
// holds no lease, never arrived: there is nothing to restore, and the journal
// must not go on claiming a pause (it would block a superseding plan). Until
// the host has answered, such a pause stays "pausing" in the journal: were it
// written to "resuming" and the host then not reached, the next run could no
// longer tell it from a pause the host once confirmed, and would never be
// allowed to write it off.
func (e *execution) resumeRolloutMining(u UpgradePlan) error {
	unconfirmed := e.r.Upgrade.MiningPhase == "pausing"
	if !unconfirmed {
		e.r.Upgrade.MiningPhase = "resuming"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	o, err := e.miningCall(ctx, e.miningRequest(u, "rollout-mining-resume"))
	if err == nil && (o.MiningPause == nil || o.MiningPause.Paused || o.MiningPause.ContainerID != e.r.Upgrade.MiningContainerID || o.MiningPause.OperationID != u.ID) {
		err = errors.New("mining resume unverified")
	}
	if unconfirmed && node.RefusalReason(err) == "mining-owner-or-drift" {
		e.runner.miningPaused = false
		e.r.Upgrade.MiningPhase = "resumed"
		return nil
	}
	if err == nil {
		e.runner.miningPaused = false
		e.r.Upgrade.MiningPhase = "resumed"
		e.report("mining resumed")
	}
	return err
}

func (e *execution) upgradeBatches(u UpgradePlan) (health Health, err error) {
	originalCtx := e.ctx
	var stop func() error
	// owned: this run paused (or took up) the miner and renews its lease.
	// adopted: an interrupted run's pause that this run has not taken up yet.
	// Either is restored on the way out: a run that stops before it takes the
	// pause up (the journaled batch could not be settled) must not leave the
	// blocks held until the host's own watchdog ends the lease.
	owned, adopted := false, false
	cleanup := func() error {
		var result error
		if stop != nil {
			result = stop()
			stop = nil
		}
		e.ctx = originalCtx
		if owned || adopted {
			result = errors.Join(result, e.resumeRolloutMining(u))
			adopted = false
			if !e.runner.miningPaused {
				owned = false
			}
		}
		return result
	}
	defer func() { err = errors.Join(err, cleanup()) }()
	// A pause journaled by an interrupted run is this operation's to restore.
	// begin adopts it while a batch still needs blocks held. With only the
	// miner (or nothing) left, nothing below would resume it: blocks would
	// return only with the host's own watchdog, after the final health gate
	// had already waited for them.
	if phase := e.r.Upgrade.MiningPhase; miningHeld(phase) {
		held := false
		for _, t := range upgradeOrder(e.p, u.Scope) {
			held = held || (!e.r.Upgrade.Completed[t.Name] && t.Name != e.p.Miner().Name)
		}
		if !held {
			// A pause that was journaled but never reached the host left no
			// lease there: resumeRolloutMining clears that one by itself.
			if err = e.resumeRolloutMining(u); err != nil {
				return
			}
			if err = e.save(); err != nil {
				return
			}
		}
	}
	adopted = miningHeld(e.r.Upgrade.MiningPhase)
	begin := func(quiet bool) error {
		// A pause an interrupted run journaled is already this operation's to
		// restore. A new one becomes so when its intent is journaled: a failure
		// before that has nothing to resume, and must not leave the journal
		// claiming a resume in progress.
		owned = miningHeld(e.r.Upgrade.MiningPhase)
		if x := e.journalPause(); x != nil {
			return x
		}
		owned = true
		if x := e.pauseRolloutMining(u, quiet); x != nil {
			return x
		}
		// Capture immutable request intent before workers or journal checkpoints.
		request := e.miningRequest(u, "rollout-mining-renew")
		e.ctx, stop = rollout.Keep(originalCtx, func(ctx context.Context) error {
			o, x := e.miningCall(ctx, request)
			if x == nil && (o.MiningPause == nil || !o.MiningPause.Paused || o.MiningPause.OperationID != u.ID || o.MiningPause.ExpiresAt < time.Now().Add(2*time.Minute).Unix()) {
				x = errors.New("mining lease renewal lost")
			}
			return x
		})
		return nil
	}
	for {
		var targets []node.Target
		// A new Core batch is withdrawn in a quiet DKG window. A journaled one
		// needs the window only while a member's Core is still to be replaced.
		quiet := u.Scope == "core"
		var hold error
		journaled := len(e.r.Upgrade.PendingNodes) > 0
		if journaled {
			if targets, quiet, hold, err = e.journaledBatch(u); err != nil {
				return
			}
			if len(targets) == 0 {
				if err = hold; err != nil {
					return
				}
				// Nothing of the batch had been reached: schedule anew.
				continue
			}
		} else {
			for _, t := range upgradeOrder(e.p, u.Scope) {
				if e.r.Upgrade.Completed[t.Name] {
					continue
				}
				if t.Name == e.p.Miner().Name && len(targets) > 0 {
					break
				}
				targets = append(targets, t)
				if len(targets) == u.Rollout.Concurrency || t.Name == e.p.Miner().Name {
					break
				}
			}
		}
		if len(targets) == 0 {
			break
		}
		minerBatch := targets[0].Name == e.p.Miner().Name
		// The miner is upgraded last, alone, after generation is restored. Its own
		// Core upgrade retains the existing graceful stop/restart semantics.
		if minerBatch && owned {
			if err = cleanup(); err != nil {
				return
			}
			if health, err = e.verifyUpgrade(); err != nil {
				return
			}
		}
		if !minerBatch && !owned && (u.Rollout.PauseMining || u.Scope == "core") {
			if err = begin(quiet); err != nil {
				return
			}
		}
		if owned {
			if err = e.checkMining(u, "rollout-mining-status"); err != nil {
				return
			}
		}
		if !journaled {
			if err = liveScope(e.ctx, e.p, e.r, e.runner.Cloud); err != nil {
				return
			}
			if health, err = e.verifyUpgrade(); err != nil {
				return
			}
			observed := e.runner.sample(e.ctx, e.p, e.r, 0)
			for {
				err = e.batchAdmission(targets, observed)
				if err == nil {
					break
				}
				if len(targets) == 1 {
					return
				}
				targets = targets[:len(targets)-1]
			}
			for _, t := range targets {
				e.r.Upgrade.PendingNodes = append(e.r.Upgrade.PendingNodes, t.Name)
				e.r.Runtime.Images[t.Name] = cloneImages(u.To)[t.Name]
			}
			e.r.Upgrade.Phase = "applying"
			if err = e.save(); err != nil {
				return
			}
		}
		type result struct {
			name        string
			observation node.Observation
			err         error
		}
		results := make(chan result, len(targets))
		var wg sync.WaitGroup
		// Prepare every request on the journal-owning goroutine.
		for _, t := range targets {
			q := e.upgradeRequest(u, t, "upgrade-apply")
			e.report("upgrade " + t.Name + " applying")
			wg.Add(1)
			go func(name string, q node.Request) {
				defer wg.Done()
				o, x := e.runner.Remote.Call(e.ctx, q)
				results <- result{name, o, x}
			}(t.Name, q)
		}
		wg.Wait()
		close(results)
		for x := range results {
			if x.err != nil {
				err = errors.Join(err, fmt.Errorf("%s: %w", x.name, x.err))
				continue
			}
			b := e.r.Upgrade.Baseline[x.name]
			if u.Scope == "core" {
				if x.observation.Core == nil || x.observation.Core.ConfigSHA256 != b.CoreConfig || x.observation.Core.Genesis != b.CoreGenesis {
					err = errors.Join(err, fmt.Errorf("%s: Core preservation failed", x.name))
				}
			} else if !preservedCore(x.observation.Core, b) || x.observation.Render == nil || !slices.Equal(x.observation.Render.Changes, e.r.Upgrade.Changes[x.name]) {
				err = errors.Join(err, fmt.Errorf("%s: staged changes or Core preservation failed", x.name))
			}
		}
		if err != nil {
			return
		}
		// As on the serial path: blocks stay held until every replaced
		// validator Core is READY and reconnected, so no DKG session can
		// start without it (PoSe). The health gate alone asks for one peer.
		if u.Scope == "core" {
			if err = e.settle(targets...); err != nil {
				return
			}
		}
		// The members shown to be down are back. One that may still be serving
		// stays journaled, and the batch with it: the run stops for that member.
		if err = hold; err != nil {
			return
		}
		if owned {
			if err = e.checkMining(u, "rollout-mining-status"); err != nil {
				return
			}
		}
		e.r.Upgrade.Phase = "verifying"
		e.report("upgrade-verifying")
		if err = e.save(); err != nil {
			return
		}
		if health, err = e.verifyUpgrade(); err != nil {
			return
		}
		for _, t := range targets {
			e.r.Upgrade.Completed[t.Name] = true
		}
		e.r.Upgrade.PendingNodes = nil
		if err = e.save(); err != nil {
			return
		}
		for _, t := range targets {
			e.report("upgrade " + t.Name + " verified; whole fleet healthy")
		}
		if owned && !u.Rollout.PauseMining {
			if err = cleanup(); err != nil {
				return
			}
			if health, err = e.verifyUpgrade(); err != nil {
				return
			}
		}
	}
	if err = cleanup(); err != nil {
		return
	}
	return e.verifyUpgrade()
}
