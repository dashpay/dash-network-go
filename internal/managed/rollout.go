package managed

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dashpay/dash-network-go/internal/rollout"
)

func (p *Plan) WithRollout(options rollout.Options) error {
	p.Rollout = &options
	p.ID = ""
	p.ID = hash(*p)
	return p.Validate()
}
func (p Plan) validateRollout() error {
	if p.Rollout == nil {
		return nil
	}
	if err := p.Rollout.Validate(); err != nil {
		return err
	}
	if p.Operation != "upgrade" {
		return errors.New("rollout options require an image upgrade")
	}
	for _, name := range p.Rollout.Miners {
		found := false
		for _, t := range p.Snapshot.Fleet.Targets {
			if t.Name != name {
				continue
			}
			if p.Selects(t) || t.Role != "core" || t.MiningService != "dashd-generate-miner.service" || p.Snapshot.Fleet.ChainType != "testnet" {
				return errors.New("pause only explicit unselected owned Testnet miners")
			}
			o := p.Snapshot.Nodes[name]
			if o.Mining == nil || !o.Mining.Active || !digestRE.MatchString(o.Mining.ServiceHash) || o.Healthy(t) != nil {
				return errors.New("healthy active mining baseline required")
			}
			found = true
		}
		if !found {
			return fmt.Errorf("mining target %s missing from reviewed snapshot", name)
		}
	}
	return nil
}

// The identity-verified miner lease protocol, under the wire name it has had
// since the migration it was written for (LegacyTestnetV5). Only mining calls
// carry it, and only a rollout that pauses mining has one.
func (p Plan) miningPolicy() *Migration {
	if p.Rollout != nil && p.Rollout.PauseMining {
		return &Migration{Kind: LegacyTestnetV5, ReadinessDriven: true, FleetMiningPause: true, Miners: slices.Clone(p.Rollout.Miners)}
	}
	return nil
}

func canWithdrawBatch(s Snapshot, p Plan, targets []Target) error {
	names := map[string]bool{}
	for _, t := range targets {
		for _, component := range []string{"core", "drive", "tenderdash"} {
			if p.Images[t.Name][component] != "" && t.Role == "validator" {
				names[t.Name] = true
			}
		}
	}
	// Exclude every member of the proposed batch from remaining voting power.
	s.Nodes = maps.Clone(s.Nodes)
	for name := range names {
		o := s.Nodes[name]
		o.Chain.MasternodeState = "WITHDRAWING"
		s.Nodes[name] = o
	}
	for _, t := range targets {
		if names[t.Name] {
			if err := CanWithdraw(s, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// onPins reports a target that runs every image its plan pins. By digest, as
// verify compares: Docker may list the same image under another spelling of
// its repository.
func onPins(o Observation, pins map[string]string) bool {
	for component, pin := range pins {
		_, want, _ := strings.Cut(pin, "@")
		if !slices.ContainsFunc(o.Components[component].Digests, func(d string) bool {
			_, got, ok := strings.Cut(d, "@")
			return ok && got == want
		}) {
			return false
		}
	}
	return true
}

// unreached reports a healthy target that still runs, for everything its plan
// pins, the very containers the plan's snapshot saw: no replacement began.
func unreached(base, o Observation, t Target, pins map[string]string) bool {
	if o.Healthy(t) != nil || onPins(o, pins) {
		return false
	}
	for component := range pins {
		if was, now := base.Components[component], o.Components[component]; was.ID != now.ID || was.ImageID != now.ImageID {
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
//   - A member that is unhealthy, that its own host refuses to describe, or
//     that already runs its pinned images is reconciled as journaled.
//     Finishing it withdraws nothing.
//   - A member no replacement reached (healthy, on the containers the plan's
//     snapshot saw) leaves the batch. It is withdrawn later, in a batch
//     admitted against the fleet as it then is.
//   - A member that could not be reached, or that is healthy part-way through
//     its replacement, may be serving. It is reconciled only if every quorum
//     keeps more than two thirds without it. Otherwise it stays journaled:
//     the members above are reconciled first, then the run stops (hold).
func (r Runner) journaledBatch(ctx context.Context, p Plan, record *Record, save func() error) (targets []Target, hold, err error) {
	f := p.Snapshot.Fleet
	var returned, names []string
	var doubtful []Target
	for _, t := range f.Targets {
		if !slices.Contains(record.PendingTargets, t.Name) {
			continue
		}
		o, e := r.Remote.Call(ctx, request(f, t, "observe"))
		var refused *workerError
		switch {
		case errors.As(e, &refused), e == nil && (o.Healthy(t) != nil || onPins(o, p.Images[t.Name])):
		case e == nil && unreached(p.Snapshot.Nodes[t.Name], o, t, p.Images[t.Name]):
			returned = append(returned, t.Name)
		default:
			doubtful, names = append(doubtful, t), append(names, t.Name)
		}
	}
	if len(returned) > 0 {
		record.PendingTargets = slices.DeleteFunc(slices.Clone(record.PendingTargets), func(name string) bool { return slices.Contains(returned, name) })
		if len(record.PendingTargets) == 0 {
			record.PendingTargets = nil
		}
		if err = save(); err != nil {
			return
		}
		for _, name := range returned {
			r.report("managed target " + name + " was journaled but never reached; it returns to the queue")
		}
	}
	if len(doubtful) > 0 {
		if err = VerifyCloud(ctx, f, r.Identity, r.Cloud); err != nil {
			return
		}
		r.batchTargets = names
		var h Health
		if h, err = r.withdrawalHealth(ctx, p); err != nil {
			return
		}
		// The quorum count below reads each validator's own health. Two blocks
		// at one height are a fact about the fleet that no single validator
		// reports: nothing that may be serving is withdrawn under a fork.
		if fork := disagreement(h); fork != "" {
			return nil, nil, errors.New("journaled batch not resumed: " + fork)
		}
		if x := canWithdrawBatch(h.Snapshot, p, doubtful); x != nil {
			hold = fmt.Errorf("journaled batch not resumed: %s may still be serving, and the fleet cannot spare it: %w", strings.Join(names, ", "), x)
		}
	}
	for _, name := range record.PendingTargets {
		for _, t := range f.Targets {
			if t.Name == name && (hold == nil || !slices.Contains(names, name)) {
				targets = append(targets, t)
			}
		}
	}
	return
}

// Pending intent is persisted for the ENTIRE batch before any SSH apply. The
// caller alone writes the journal; failed/lost replies retain every pending
// target, and resume reconciles that exact batch before admitting another.
func (r Runner) executeRollout(ctx context.Context, p Plan, record *Record, save func() error) (err error) {
	operationCtx := ctx
	// A journaled pause is this operation's to restore on any exit, also one
	// whose restoring was begun and not finished: a miner may still be held.
	owned := record.MiningPhase == "pausing" || record.MiningPhase == "paused" || record.MiningPhase == "resuming"
	var lease *fleetLease
	var stop func() error
	defer func() {
		if stop != nil {
			err = errors.Join(err, stop())
		}
		if owned {
			record.MiningPhase = "resuming"
			cleanup := r.resumeMining(p)
			if cleanup == nil {
				record.MiningPhase = "resumed"
			}
			err = errors.Join(err, cleanup)
		}
	}()
	pending := false
	for _, t := range p.Snapshot.Fleet.Targets {
		pending = pending || !record.Completed[t.Name]
	}
	// The miners stop once, for the first batch that is admitted: a batch that
	// is refused stops nobody's blocks.
	pause := func() error {
		if !p.Rollout.PauseMining || lease != nil {
			return nil
		}
		if record.MiningPhase == "paused" {
			// The interrupted run's pause is adopted only while it still holds.
			// Once a host's watchdog has restored mining, blocks came while
			// batch members were down: say so, and let the next run pause anew.
			for _, t := range miningTargets(p) {
				o, e := r.miningCall(ctx, p, t, "mining_status")
				if e != nil {
					return e
				}
				if o.Mining == nil || !o.Mining.Paused || o.Mining.ExpiresAt <= time.Now().Unix() {
					return errors.New("mining pause expired while the rollout was interrupted; mining is restored: run the same plan again")
				}
			}
		}
		if record.MiningPhase == "resuming" {
			// An interrupted run began restoring mining and did not finish: some
			// miners run, some may not. Finish that first. The pause below is
			// then a new one, as after any run that restored mining. Either
			// way nothing is left for the way out to restore a second time: a
			// resume that failed here stays "resuming" for the next run.
			owned = false
			if e := r.resumeMining(p); e != nil {
				return e
			}
			record.MiningPhase = "resumed"
		}
		// A pause the hosts confirmed stays "paused" in the journal while it
		// is adopted: written back to "pausing", a run that died here would
		// let the next one pause anew without the check above. A new pause is
		// this operation's to restore once its intent is journaled, not before.
		if previous := record.MiningPhase; previous != "paused" {
			record.MiningPhase = "pausing"
			if e := save(); e != nil {
				record.MiningPhase = previous
				return e
			}
		}
		owned = true
		for _, t := range miningTargets(p) {
			if _, e := r.miningCall(ctx, p, t, "mining_pause"); e != nil {
				return e
			}
		}
		lease = &fleetLease{r: r, p: p}
		if _, _, e := lease.check(ctx, false); e != nil {
			return e
		}
		ctx, stop = lease.keep(ctx, time.Minute)
		r.fleetPaused = true
		record.MiningPhase = "paused"
		if e := save(); e != nil {
			return e
		}
		r.report("owned mining paused for the upgrade")
		return nil
	}
	for {
		var targets []Target
		var hold error
		if len(record.PendingTargets) > 0 {
			if targets, hold, err = r.journaledBatch(ctx, p, record, save); err != nil {
				return
			}
			if len(targets) == 0 {
				if err = hold; err != nil {
					return
				}
				// No replacement had reached the batch: schedule anew.
				continue
			}
			if err = pause(); err != nil {
				return
			}
		} else {
			for _, t := range p.Snapshot.Fleet.Targets {
				if !record.Completed[t.Name] {
					targets = append(targets, t)
					if len(targets) == p.Rollout.Concurrency {
						break
					}
				}
			}
			if len(targets) == 0 {
				break
			}
			r.batchTargets = nil
			for _, t := range targets {
				r.batchTargets = append(r.batchTargets, t.Name)
			}
			if err = VerifyCloud(ctx, p.Snapshot.Fleet, r.Identity, r.Cloud); err != nil {
				return
			}
			var h Health
			if h, err = r.withdrawalHealth(ctx, p); err != nil {
				return
			}
			if !r.rolloutHealthy(h, p) {
				return errors.New("fleet unhealthy before batch withdrawal")
			}
			for {
				err = canWithdrawBatch(h.Snapshot, p, targets)
				if err == nil {
					break
				}
				if len(targets) == 1 {
					return
				}
				targets = targets[:len(targets)-1]
			}
			if err = pause(); err != nil {
				return
			}
			record.PendingTargets = nil
			for _, t := range targets {
				record.PendingTargets = append(record.PendingTargets, t.Name)
			}
			record.Phase = "applying"
			if err = save(); err != nil {
				return
			}
		}
		r.batchTargets = nil
		for _, t := range targets {
			r.batchTargets = append(r.batchTargets, t.Name)
		}
		var checkpoint int64
		var checkpointHash string
		if lease != nil {
			if checkpoint, checkpointHash, err = lease.check(ctx, false); err != nil {
				return
			}
		}
		for _, t := range targets {
			r.report("managed target " + t.Name + " applying")
		}
		r.report("managed-applying")
		type result struct {
			name string
			err  error
			line string
		}
		results := make(chan result, len(targets))
		var wg sync.WaitGroup
		for _, t := range targets {
			q := request(p.Snapshot.Fleet, t, "apply")
			baseline := p.Snapshot.Nodes[t.Name]
			q.Expected = &baseline
			q.Pins = p.Images[t.Name]
			q.Operation = p.Operation
			q.OperationID = p.ID
			q.CoreCheckpointHeight, q.CoreCheckpointHash = checkpoint, checkpointHash
			wg.Add(1)
			go func(t Target, q Request) {
				defer wg.Done()
				worker := r
				worker.Progress = func(line string) { results <- result{line: line} }
				_, e := r.Remote.Call(ctx, q)
				if e == nil {
					e = worker.awaitReady(ctx, p.Snapshot.Fleet, t)
				}
				// A target without Core (a seed running Tenderdash alone) holds
				// no Core tip to compare.
				if e == nil && checkpoint > 0 && t.Containers["core"] != "" {
					check := request(p.Snapshot.Fleet, t, "observe")
					check.CoreCheckpointHeight = checkpoint
					o, ce := r.Remote.Call(ctx, check)
					e = ce
					if e == nil && (o.Chain.CoreCheckpointHash != checkpointHash || o.Chain.CoreHeight < checkpoint) {
						e = errors.New("restarted node lost paused Core checkpoint")
					}
				}
				results <- result{name: t.Name, err: e}
			}(t, q)
		}
		for completed := 0; completed < len(targets); {
			x := <-results
			if x.line != "" {
				r.report(x.line)
				continue
			}
			completed++
			if x.err != nil {
				err = errors.Join(err, fmt.Errorf("%s: %w", x.name, x.err))
			}
		}
		wg.Wait()
		if err != nil {
			return
		}
		// The members shown to be down are back. One that may still be serving
		// stays journaled, and the batch with it: the run stops for that member.
		if err = hold; err != nil {
			return
		}
		if lease != nil {
			if _, _, err = lease.check(ctx, false); err != nil {
				return
			}
		}
		record.Phase = "verifying"
		if err = save(); err != nil {
			return
		}
		if err = r.verify(ctx, p, *record); err != nil {
			return
		}
		for _, t := range targets {
			record.Completed[t.Name] = true
		}
		record.PendingTargets = nil
		if err = save(); err != nil {
			return
		}
		for _, t := range targets {
			r.report("managed target " + t.Name + " applied")
		}
	}
	if owned || (p.Rollout.PauseMining && !pending) {
		if stop != nil {
			// Stopped here, whatever it reports: the deferred stop must not
			// report the same lost renewal a second time.
			stopped := stop
			stop = nil
			if err = stopped(); err != nil {
				return
			}
			ctx = operationCtx
		}
		record.MiningPhase = "resuming"
		if err = save(); err != nil {
			return
		}
		if err = r.resumeMining(p); err != nil {
			return
		}
		owned = false
		r.fleetPaused = false
		record.MiningPhase = "resumed"
		if err = save(); err != nil {
			return
		}
		r.report("mining resumed; verifying chain progression")
	}
	r.batchTargets = nil
	if err = r.verify(ctx, p, *record); err != nil {
		return
	}
	record.Phase = "complete"
	record.LastError = ""
	return save()
}

// Ordinary masternodes do not vote in Platform consensus. Their batches need
// only target readiness, not repeated scans of every unrelated fleet service.
// Validator batches additionally sample the current voting set for admission.
func (r Runner) rolloutSnapshot(p Plan) Snapshot {
	s := p.Snapshot
	s.Fleet.Targets = nil
	validators := false
	selected := func(t Target) bool {
		if len(r.batchTargets) > 0 {
			return slices.Contains(r.batchTargets, t.Name)
		}
		return p.Selects(t)
	}
	for _, t := range p.Snapshot.Fleet.Targets {
		validators = validators || selected(t) && t.Role == "validator"
	}
	for _, t := range p.Snapshot.Fleet.Targets {
		if selected(t) || validators && t.Role == "validator" {
			s.Fleet.Targets = append(s.Fleet.Targets, t)
		}
	}
	return s
}
func (r Runner) rolloutHealthy(h Health, p Plan) bool {
	if p.Rollout == nil || len(r.batchTargets) == 0 {
		return healthSelected(h, p)
	}
	for _, name := range r.batchTargets {
		if !h.Nodes[name].Healthy {
			return false
		}
	}
	return true
}
