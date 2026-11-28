package managed

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"
)

const readinessPoll = 15 * time.Second
const progressTimeout = 10 * time.Minute

// referenceHeight is the Platform height at which the validators' blocks are
// compared: the lowest one a healthy validator reports, so that every healthy
// validator has that block. A validator that is stuck or still catching up
// answers too, with a height the chain has left behind; it must not pull the
// comparison down to where a later fork cannot show. It is asked for the same
// height and reports no block until it gets there. Only when no validator is
// healthy does the lowest reported height serve: two blocks still show a fork.
func referenceHeight(s Snapshot) int64 {
	var healthy, reported int64
	for _, t := range s.Fleet.Targets {
		if t.Role != "validator" {
			continue
		}
		o := s.Nodes[t.Name]
		h := o.Chain.PlatformHeight
		if h > 0 && (reported == 0 || h < reported) {
			reported = h
		}
		if h > 0 && (healthy == 0 || h < healthy) && o.Healthy(t) == nil {
			healthy = h
		}
	}
	if healthy > 0 {
		return healthy
	}
	return reported
}

// agreementHealth is the batch gate that asks for no new block: one sample for
// health and identity, then one that reads every validator's block at a height
// every healthy one has reached. A host reports a Platform block hash only for such a
// reference height, so a single unreferenced sample can never show agreement.
func (r Runner) agreementHealth(ctx context.Context, baseline Snapshot, p Plan, label string) Health {
	first := Observe(ctx, baseline.Fleet, r.Remote, 0)
	second := first
	if reference := referenceHeight(first); reference > 0 {
		second = Observe(ctx, baseline.Fleet, r.Remote, reference)
	}
	return assessHealth(baseline, first, second, &p, label, false)
}

// Poll from a fixed baseline, not a succession of short windows that each
// demand their own block. A slow block never becomes an arbitrary sleep floor.
func (r Runner) readinessHealth(ctx context.Context, p Plan) (Health, error) {
	ctx, cancel := context.WithTimeout(ctx, progressTimeout)
	defer cancel()
	baseline := p.Snapshot
	if p.Rollout != nil {
		baseline = r.rolloutSnapshot(p)
	}
	if p.Rollout != nil && len(r.batchTargets) > 0 {
		return r.agreementHealth(ctx, baseline, p, "target readiness"), ctx.Err()
	}
	r.report("managed health gate waiting: sampling selected targets for readiness and chain progress")
	first := Observe(ctx, baseline.Fleet, r.Remote, 0)
	first.Nodes = maps.Clone(first.Nodes)
	previous := first
	previous.Nodes = maps.Clone(first.Nodes)
	reference := referenceHeight(first)
	targets := map[string]Target{}
	validators := false
	for _, t := range baseline.Fleet.Targets {
		targets[t.Name] = t
		validators = validators || t.Role == "validator"
	}
	for {
		second := Observe(ctx, baseline.Fleet, r.Remote, reference)
		if reference == 0 && validators {
			// No validator had a Platform height in the baseline, so this
			// sweep asked for no block and proves nothing about agreement.
			// Adopt what it did observe and ask again at a real height.
			for name, t := range targets {
				if first.Nodes[name].Healthy(t) != nil && second.Nodes[name].Healthy(t) == nil {
					first.Nodes[name] = second.Nodes[name]
				}
				previous.Nodes[name] = second.Nodes[name]
			}
			reference = referenceHeight(second)
			if err := r.wait(ctx, readinessPoll); err != nil {
				return assessHealth(baseline, first, second, &p, "readiness", false), err
			}
			continue
		}
		// Detect regressions between polls even if still above the original sample.
		continuity := assessHealth(baseline, previous, second, &p, "readiness", false)
		// Two blocks at one height were seen, by whoever: the validator that
		// showed the second one may be unhealthy, and may be gone by the next
		// round. What was witnessed is not unseen by waiting.
		if fork := disagreement(continuity); fork != "" {
			return continuity, errors.New("readiness continuity failed: " + fork)
		}
		for _, problem := range continuity.Problems {
			if name, _, found := strings.Cut(problem, ": "); found {
				if t, known := targets[name]; known {
					o := second.Nodes[name]
					// A host that could not be observed this round, or only in
					// part, proves nothing about the chain: its empty answer is
					// not a changed identity or a stall. It stays unhealthy and
					// is sampled again.
					if o.Error != "" || len(o.Problems) > 0 {
						continue
					}
					// A host that answered in full and is unhealthy (catching
					// up, not READY) is its own stall, and waiting is the remedy.
					// An identity it reports in full is what it is.
					if o.Healthy(t) != nil && !strings.Contains(problem, "identity/configuration/protocol changed") {
						continue
					}
				}
			}
			if strings.Contains(problem, "identity/configuration/protocol changed") || strings.Contains(problem, "not advancing") {
				return continuity, errors.New("readiness continuity failed: " + problem)
			}
		}
		h := assessHealthProgress(baseline, first, second, &p, "readiness", true, !r.fleetPaused)
		if r.rolloutHealthy(h, p) {
			r.report("managed health gate passed: readiness and required chain progress verified")
			return h, nil
		}
		// Permanent faults do not become healthy merely because time passed.
		for _, t := range p.Snapshot.Fleet.Targets {
			if p.Selects(t) && (second.Nodes[t.Name].Chain.MasternodeState == "POSE_BANNED" || second.Nodes[t.Name].Chain.MasternodeState == "REMOVED") {
				return h, errors.New("masternode banned or removed")
			}
		}
		// A baseline that failed to observe a host carries that failure into
		// every later round and could never pass: start that host's baseline
		// from its first clean observation instead.
		for name, t := range targets {
			if first.Nodes[name].Healthy(t) != nil && second.Nodes[name].Healthy(t) == nil {
				first.Nodes[name] = second.Nodes[name]
			}
		}
		if reference == 0 {
			reference = referenceHeight(second)
		}
		// The regression check compares against each host's last usable
		// observation, so a failed probe cannot hide a height that fell.
		for name, t := range targets {
			if second.Nodes[name].Healthy(t) == nil || previous.Nodes[name].Healthy(t) != nil {
				previous.Nodes[name] = second.Nodes[name]
			}
		}
		if err := r.wait(ctx, readinessPoll); err != nil {
			return h, err
		}
	}
}

// A fresh pre-withdrawal safety sample need not demand yet another new block
// after a successful post-withdrawal progression proof. It still checks actual
// health, identities, common Platform history and current available quorum.
func (r Runner) withdrawalHealth(ctx context.Context, p Plan) (Health, error) {
	if p.Rollout == nil {
		return r.planHealth(ctx, p)
	}
	return r.agreementHealth(ctx, r.rolloutSnapshot(p), p, "batch readiness"), ctx.Err()
}

// A plan bound to a rollout polls from a fixed baseline; one applied a target
// at a time observes a whole window, as a doctor run does.
func (r Runner) planHealth(ctx context.Context, p Plan) (Health, error) {
	if p.Rollout != nil {
		return r.readinessHealth(ctx, p)
	}
	return doctorWithPlan(ctx, p.Snapshot, r.Remote, r.window(), r.wait, p.Targets, &p)
}
