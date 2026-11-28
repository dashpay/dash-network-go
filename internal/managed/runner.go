package managed

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dashpay/dash-network-go/internal/checkpoint"
	"github.com/dashpay/dash-network-go/internal/inventory"
	"github.com/dashpay/dash-network-go/internal/node"
)

type Runner struct {
	Targets  []string
	Identity inventory.STS
	Cloud    inventory.EC2
	Store    Store
	Remote   Backend
	Owner    string
	Window   time.Duration
	// ReadyTimeout bounds how long a replaced target may take to serve again
	// (synced, ChainLocked, masternode READY) before the fleet-wide gate.
	ReadyTimeout time.Duration
	Progress     func(string)
	Wait         func(context.Context, time.Duration) error
	// Set only by the fleet controller while verified owned leases are held.
	fleetPaused  bool
	batchTargets []string
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func (r Runner) wait(ctx context.Context, d time.Duration) error {
	if r.Wait != nil {
		return r.Wait(ctx, d)
	}
	return sleep(ctx, d)
}
func (r Runner) check(ctx context.Context, f Fleet) error {
	if r.Remote == nil || r.Store == nil || r.Owner == "" {
		return errors.New("authenticated backend, store and owner required")
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("operation deadline required")
	}
	return VerifyCloud(ctx, f, r.Identity, r.Cloud)
}
func (r Runner) report(s string) {
	if r.Progress != nil {
		r.Progress(s)
	}
}
func (r Runner) window() time.Duration {
	if r.Window == 0 {
		return 4 * time.Minute
	}
	return r.Window
}
func (r Runner) health(ctx context.Context, s Snapshot, focus []string) (Health, error) {
	return doctor(ctx, s, r.Remote, r.window(), r.wait, focus)
}

// awaitReady waits for a replaced target to serve again before the fleet-wide
// gate. A new Core release may rebuild or migrate its databases on first start
// (v24 moves the address, spent and timestamp indexes into their own databases:
// several minutes on a testnet masternode), and a fleet-wide gate round costs a
// whole observation window plus two sweeps of every node. Only the target is
// polled here, every 15 s.
func (r Runner) awaitReady(ctx context.Context, f Fleet, t Target) error {
	timeout := r.ReadyTimeout
	if timeout == 0 {
		timeout = 60 * time.Minute
	}
	ready, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := ""
	for {
		status := ""
		o, e := r.Remote.Call(ready, request(f, t, "observe"))
		switch {
		case e != nil && ready.Err() != nil:
			status = last // cut off by the deadline; keep what was last seen
		case e != nil:
			status = "observation unavailable: " + truncate(node.SafeError(e), 200)
		case o.Chain.MasternodeState == "POSE_BANNED" || o.Chain.MasternodeState == "REMOVED":
			return fmt.Errorf("%s: masternode %s after the change", t.Name, o.Chain.MasternodeState)
		default:
			if e = o.Healthy(t); e == nil {
				if last != "" {
					r.report("managed target " + t.Name + " ready")
				}
				return nil
			}
			status = e.Error()
		}
		if status != last {
			r.report("managed target " + t.Name + " starting: " + status)
			last = status
		}
		if e := r.wait(ready, 15*time.Second); e != nil {
			// The operation deadline bounds the whole rollout, this wait included.
			if ctx.Err() != nil {
				return fmt.Errorf("%s was still starting when the operation stopped (%s): %w", t.Name, status, ctx.Err())
			}
			return fmt.Errorf("%s not ready within %s: %s", t.Name, timeout, status)
		}
	}
}
func (r Runner) Enroll(ctx context.Context, s Snapshot) (record Record, err error) {
	if err = s.CompleteTargets(r.Targets); err != nil {
		return
	}
	f := s.Fleet
	if err = r.check(ctx, f); err != nil {
		return
	}
	record, err = r.Store.Acquire(ctx, f, s, r.Owner)
	if err != nil {
		return
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if e := r.Store.Release(c, f, r.Owner); e != nil {
			err = errors.Join(err, e)
		}
	}()
	if record.SnapshotID != s.ID && record.Phase == "enrolling" {
		return record, errors.New("resume enrollment with its original snapshot")
	}
	if record.OperationID != "" && record.Phase != "complete" && record.Phase != "enrolled" {
		return record, errors.New("already in managed operation; enrollment is not redeployment")
	}
	if record.Instances == nil {
		// A record from before instances were pinned enrolled names alone.
		// Pin each of them to the instance it names now: an empty map would
		// turn every earlier enrollment into none the moment one target is added.
		record.Instances = map[string]string{}
		for _, t := range f.Targets {
			if record.Enrolled[t.Name] {
				record.Instances[t.Name] = t.InstanceID
			}
		}
	}
	// An already enrolled network can enroll targets added (or replaced) since.
	record.SnapshotID = s.ID
	for _, t := range f.Targets {
		if record.IsEnrolled(t) || len(r.Targets) > 0 && !slices.Contains(r.Targets, t.Name) {
			continue
		}
		q := request(f, t, "enroll")
		v := s.Nodes[t.Name]
		q.Expected = &v
		if _, err = r.Remote.Call(ctx, q); err != nil {
			return
		}
		record.Enrolled[t.Name] = true
		record.Instances[t.Name] = t.InstanceID
		record.Revision++
		if err = r.Store.Save(ctx, f, record, r.Owner); err != nil {
			return
		}
		r.report("enrolled " + t.Name + "; services unchanged")
	}
	// Enrolling a newcomer does not undo a finished operation: its plan must
	// still replay as complete, read-only.
	if record.Phase != "complete" {
		record.Phase = "enrolled"
	}
	record.Revision++
	err = r.Store.Save(ctx, f, record, r.Owner)
	return
}

// enrolled refuses implicit enrollment: every target a plan changes, and
// every miner it pauses, completed explicit enrollment as this instance.
func (p Plan) enrolled(record Record) error {
	for _, t := range p.Snapshot.Fleet.Targets {
		if (p.Selects(t) || (p.miningPolicy() != nil && slices.Contains(p.miningPolicy().Miners, t.Name))) && !record.IsEnrolled(t) {
			return errors.New("finish explicit enrollment first")
		}
	}
	return nil
}
func (r Runner) Execute(ctx context.Context, p Plan) (record Record, err error) {
	if err = p.Validate(); err != nil {
		return
	}
	f := p.Snapshot.Fleet
	if err = r.check(ctx, f); err != nil {
		return
	}
	// Refuse implicit enrollment when executing a plan: before claiming (a
	// claim on a network nobody enrolled would create its record) and again
	// below on the record the claim returned, which is the one that counts.
	prior, _, err := r.Store.Read(ctx, f)
	if err != nil {
		return
	}
	if err = p.enrolled(prior); err != nil {
		return
	}
	record, err = r.Store.Acquire(ctx, f, p.Snapshot, r.Owner)
	if err != nil {
		return
	}
	mutated := false
	// A revision counts only once its write is stored: see package checkpoint.
	var journal checkpoint.Sequence
	write := func(ctx context.Context) error {
		return journal.Save(&record.Revision, func() error { return r.Store.Save(ctx, f, record, r.Owner) })
	}
	save := func() error { return write(ctx) }
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err != nil && mutated {
			record.Phase = "interrupted"
			record.LastError = node.SafeError(err)
			if e := write(c); e != nil {
				err = errors.Join(err, e)
			}
		}
		if e := r.Store.Release(c, f, r.Owner); e != nil {
			err = errors.Join(err, e)
		}
	}()
	if err = p.enrolled(record); err != nil {
		return
	}
	// Recover an owned pause after controller loss, never a foreign pause.
	if len(miningTargets(p)) > 0 && !fleetPause(p) && p.Rollout == nil {
		if err = r.resumeMining(p); err != nil {
			return
		}
	}
	resuming := record.OperationID == p.ID
	if !resuming {
		if record.OperationID != p.PreviousID || (record.Phase != "enrolled" && record.Phase != "complete") {
			return record, errors.New("stale plan or a different unfinished operation")
		}
		observedFleet := f
		if p.Rollout != nil {
			observedFleet = r.rolloutSnapshot(p).Fleet
		}
		current := Observe(ctx, observedFleet, r.Remote, 0)
		for _, t := range f.Targets {
			if !p.Selects(t) {
				continue
			}
			selected := []string{}
			if p.Operation == "deploy" {
				for c := range p.Images[t.Name] {
					selected = append(selected, c)
				}
			}
			if err = Preserved(p.Snapshot.Nodes[t.Name], current.Nodes[t.Name], selected); err != nil {
				return record, fmt.Errorf("%s preflight: %w", t.Name, err)
			}
			// A stopped workload may change running/start counters, not ownership.
			// Reject same-name replacements before staging anything on any host.
			for _, c := range selected {
				before, now := p.Snapshot.Nodes[t.Name].Components[c], current.Nodes[t.Name].Components[c]
				if before.ID != now.ID || before.ImageID != now.ImageID {
					return record, fmt.Errorf("%s/%s: deployment source was replaced", t.Name, c)
				}
			}
		}
		if p.Operation == "upgrade" {
			h, e := r.planHealth(ctx, p)
			if e != nil {
				return record, e
			}
			if !healthSelected(h, p) {
				return record, errors.New("selected upgrade targets failed health checks: " + strings.Join(h.Problems, "; "))
			}
		}
		record.OperationID = p.ID
		record.Phase = "staging"
		record.Completed = map[string]bool{}
		record.LastError = ""
		for _, t := range f.Targets {
			record.Completed[t.Name] = len(p.Images[t.Name]) == 0
		}
		mutated = true
		record.MiningPhase = ""
		if err = save(); err != nil {
			return
		}
	}
	if record.Phase == "complete" {
		h, e := r.planHealth(ctx, p)
		if e != nil {
			return record, e
		}
		if !healthSelected(h, p) {
			return record, errors.New("completed operation is currently unhealthy")
		}
		return record, nil
	}
	mutated = true
	r.report("managed-staging")
	// A live owned pause resumes from its already-staged reviewed plan. Once
	// mining is confirmed resumed, an image may have been pruned since: stage again.
	if (!fleetPause(p) && (p.Rollout == nil || !p.Rollout.PauseMining)) || record.MiningPhase == "" || record.MiningPhase == "resumed" {
		if err = r.stage(ctx, p); err != nil {
			return
		}
	}

	if p.Rollout != nil {
		err = r.executeRollout(ctx, p, &record, save)
		return
	}
	if fleetPause(p) {
		err = r.executeFleet(ctx, p, &record, save)
		return
	}
	targets := slices.Clone(f.Targets)
	if current := record.Current; current != "" {
		sort.SliceStable(targets, func(i, j int) bool { return targets[i].Name == current && targets[j].Name != current })
	}
	for _, t := range targets {
		if record.Completed[t.Name] {
			continue
		}
		if err = VerifyCloud(ctx, f, r.Identity, r.Cloud); err != nil {
			return
		}
		// Resume only the journaled target; it may be between stop/remove/create.
		freshWithdrawal := record.Current == ""
		if record.Current == t.Name {
			// The host can refuse before stopping anything (a busy lock, a
			// changed baseline, the epoch/DKG gate), and a request can be lost
			// on the way. A pending journal name alone is not permission to
			// skip a fresh quorum gate: a target that is healthy and does not
			// yet run its pinned images would be withdrawn by this resume.
			o, e := r.Remote.Call(ctx, request(f, t, "observe"))
			if e == nil && o.Healthy(t) == nil && (p.Migration != nil || !onPins(o, p.Images[t.Name])) {
				freshWithdrawal = true
			}
		}
		if p.Operation == "upgrade" && freshWithdrawal {
			h, e := r.withdrawalHealth(ctx, p)
			if e != nil {
				return record, e
			}
			if !healthSelected(h, p) {
				return record, errors.New("fleet unhealthy before next withdrawal")
			}
			if err = canWithdrawSelected(h.Snapshot, t, p.Images[t.Name]); err != nil {
				return
			}
		}
		record.Current = t.Name
		record.Phase = "applying"
		if err = save(); err != nil {
			return
		}
		r.report("managed target " + t.Name + " applying")
		r.report("managed-applying")
		q := request(f, t, "apply")
		v := p.Snapshot.Nodes[t.Name]
		q.Expected = &v
		q.Pins = maps.Clone(p.Images[t.Name])
		q.Operation = p.Operation
		q.OperationID = p.ID
		q.Migration = p.Migration
		if err = r.applyWithMining(ctx, p, t, q, freshWithdrawal); err != nil {
			return
		}
		record.Phase = "verifying"
		if err = save(); err != nil {
			return
		}
		if p.Operation == "upgrade" {
			if err = r.verify(ctx, p, record); err != nil {
				return
			}
		}
		record.Completed[t.Name] = true
		record.Current = ""
		if err = save(); err != nil {
			return
		}
		r.report("managed target " + t.Name + " applied")
	}
	if err = r.verify(ctx, p, record); err != nil {
		return
	}
	record.Phase = "complete"
	record.LastError = ""
	err = save()
	return
}
func (r Runner) verify(ctx context.Context, p Plan, record Record) error {
	// One gate round is a window plus two fleet sweeps, and a round may extend
	// while the network is between blocks; allow several.
	check, cancel := context.WithTimeout(ctx, max(10*time.Minute, (idleExtensions+5)*r.window()))
	defer cancel()
	r.report("managed-verifying")
	for {
		h, e := r.planHealth(check, p)
		if e != nil {
			return e
		}
		if r.rolloutHealthy(h, p) {
			for _, t := range p.Snapshot.Fleet.Targets {
				if !p.Selects(t) || p.Rollout != nil && len(r.batchTargets) > 0 && !slices.Contains(r.batchTargets, t.Name) {
					continue
				}
				selected := []string{}
				if record.Completed[t.Name] || record.Current == t.Name || slices.Contains(record.PendingTargets, t.Name) {
					for c := range p.Images[t.Name] {
						selected = append(selected, c)
					}
				}
				current := p.normalized(h.Snapshot.Nodes[t.Name])
				if e = Preserved(p.Snapshot.Nodes[t.Name], current, selected); e != nil {
					return fmt.Errorf("%s: %w", t.Name, e)
				}
				for _, c := range selected {
					pin := p.Images[t.Name][c]
					found := false
					for _, d := range current.Components[c].Digests {
						_, got, ok := strings.Cut(d, "@")
						_, want, _ := strings.Cut(pin, "@")
						if ok && got == want {
							found = true
						}
					}
					if !found {
						return fmt.Errorf("%s/%s: running artifact not verified", t.Name, c)
					}
				}
			}
			return nil
		}
		// Waiting cannot repair a fork, and the validator that showed it may
		// not answer the next round: a gate that then passed would have
		// forgotten what it saw.
		if fork := disagreement(h); fork != "" {
			return errors.New("managed health gate stopped: " + fork)
		}
		r.report("managed health gate waiting: " + strings.Join(h.Problems, "; "))
		if e = r.wait(check, 15*time.Second); e != nil {
			return e
		}
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Display/monitoring is per-node. Operations require the selected nodes healthy;
// withdrawing a validator additionally proves the remaining observed quorum.
func healthSelected(h Health, p Plan) bool {
	if len(p.Targets) == 0 {
		return h.Healthy
	}
	for _, name := range p.Targets {
		if !h.Nodes[name].Healthy {
			return false
		}
	}
	return true
}

func canWithdrawSelected(s Snapshot, t Target, pins map[string]string) error {
	for _, c := range []string{"core", "drive", "tenderdash"} {
		if pins[c] != "" {
			return CanWithdraw(s, t)
		}
	}
	return nil
}
