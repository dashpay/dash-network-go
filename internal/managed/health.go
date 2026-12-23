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

	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/spec"
)

func request(f Fleet, t Target, action string) Request {
	return Request{Fleet: f, FleetID: f.Authority(), Target: t, Action: action}
}
func Observe(ctx context.Context, f Fleet, remote Backend, reference int64) Snapshot {
	result := Snapshot{APIVersion: spec.Version, Kind: "ExistingSnapshot", Fleet: f, ObservedAt: time.Now().UTC(), Nodes: observeTargets(ctx, f, remote, reference, f.Targets)}
	result.ID = hash(result)
	return result
}
func observeTargets(ctx context.Context, f Fleet, remote Backend, reference int64, targets []Target) map[string]Observation {
	nodes := map[string]Observation{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for _, t := range targets {
		wg.Add(1)
		go func(t Target) {
			defer wg.Done()
			var o Observation
			var err error
			select {
			case limit <- struct{}{}:
				q := request(f, t, "observe")
				q.ReferenceHeight = reference
				o, err = remote.Call(ctx, q)
				<-limit
			case <-ctx.Done():
				err = ctx.Err()
			}
			if err != nil {
				o = Observation{InstanceID: t.InstanceID, At: time.Now().UTC(), Error: node.SafeError(err)}
			}
			mu.Lock()
			nodes[t.Name] = o
			mu.Unlock()
		}(t)
	}
	wg.Wait()
	return nodes
}

type NodeHealth struct {
	Healthy  bool     `json:"healthy"`
	Status   string   `json:"status"`
	Problems []string `json:"problems"`
}

type Health struct {
	Nodes      map[string]NodeHealth `json:"nodes,omitempty"`
	Healthy    bool                  `json:"healthy"`
	ObservedAt time.Time             `json:"observedAt"`
	Window     string                `json:"window"`
	Problems   []string              `json:"problems"`
	Snapshot   Snapshot              `json:"snapshot"`
}

func (o Observation) Healthy(t Target) error {
	if o.Error == "" {
		for _, p := range o.Problems {
			// dashd answers "in warmup" while it loads, migrates or verifies its
			// databases; the worker passes on dashd's own init message.
			if status, ok := strings.CutPrefix(p, "core-starting: "); ok {
				return errors.New("Core starting (" + status + ")")
			}
		}
	}
	if o.Error != "" || len(o.Problems) > 0 {
		return errors.New("observation incomplete")
	}
	if o.InstanceID != t.InstanceID || len(o.Components) != len(t.Containers) {
		return errors.New("missing workload observation")
	}
	for name := range t.Containers {
		c, ok := o.Components[name]
		if !ok {
			return errors.New("missing workload observation")
		}
		if !c.Running {
			return errors.New("service not running")
		}
	}
	if t.Containers["core"] != "" && (!o.Chain.CoreSynced || o.Chain.ChainLockHeight <= 0) {
		return errors.New("Core not synced/ChainLocked")
	}
	if t.Role == "masternode" && o.Chain.MasternodeState != "READY" {
		return errors.New("masternode not ready")
	}
	if t.Role == "validator" && (o.Chain.MasternodeState != "READY" || o.Chain.CatchingUp || !o.Chain.DAPIHealthy || o.Chain.PlatformHeight < 1 || o.Chain.DAPIHeight < 1) {
		return errors.New("validator/consensus/DAPI unhealthy")
	}
	return nil
}
func SameIdentity(old, new Observation, t Target) bool {
	if old.FilesHash != new.FilesHash {
		return false
	}
	if t.Containers["core"] != "" && (old.Chain.CoreGenesis != new.Chain.CoreGenesis || old.Chain.CoreNetwork != new.Chain.CoreNetwork) {
		return false
	}
	if t.Role == "validator" && (old.Chain.PlatformChainID != new.Chain.PlatformChainID || old.Chain.PlatformNodeID != new.Chain.PlatformNodeID || old.Chain.ProTxHash != new.Chain.ProTxHash || old.Chain.PlatformProtocol != new.Chain.PlatformProtocol) {
		return false
	}
	return true
}

// An operation does not set the Platform protocol version; the network does,
// at an epoch boundary. A host reports the version of its latest block header
// where Tenderdash reports that (2.1 and later: worker.py, platform_protocol),
// so an activation shows on every validator at the block that carries it,
// whatever the operation is doing. An older Tenderdash reports only the
// version it started with (node_info is fixed at start), and there an
// activation shows on each validator when its Tenderdash next restarts:
// usually when the operation replaces it, while the validators around it
// still report the version before. Either way an operation accepts, for each
// validator by itself, the one version after the one it was planned on; never
// a lower one, a second step, or a step back between two samples. A doctor
// run without a plan stays exact.
func samePlannedIdentity(base, first, current Observation, t Target, p *Plan) bool {
	if p == nil {
		return SameIdentity(base, current, t)
	}
	if planned, a, b := base.Chain.PlatformProtocol, first.Chain.PlatformProtocol, current.Chain.PlatformProtocol; t.Role == "validator" && planned > 0 && b > 0 {
		// A first sample that could not read Platform (0) says nothing.
		if a > b || (a > 0 && a < planned) {
			return false
		}
		if b == planned+1 {
			base.Chain.PlatformProtocol = b
		}
	}
	return SameIdentity(base, current, t)
}
func Doctor(ctx context.Context, s Snapshot, remote Backend, window time.Duration, wait func(context.Context, time.Duration) error) (Health, error) {
	return doctor(ctx, s, remote, window, wait, nil)
}

// doctor extends the window for the focus targets (all when empty) that have
// not advanced, so a gate on one node never waits on an unrelated stuck node.
func doctor(ctx context.Context, s Snapshot, remote Backend, window time.Duration, wait func(context.Context, time.Duration) error, focus []string) (Health, error) {
	return doctorWithPlan(ctx, s, remote, window, wait, focus, nil)
}
func doctorWithPlan(ctx context.Context, s Snapshot, remote Backend, window time.Duration, wait func(context.Context, time.Duration) error, focus []string, plan *Plan) (Health, error) {
	h := Health{Window: window.String(), Problems: []string{}, Nodes: map[string]NodeHealth{}}
	if err := s.Validate(); err != nil {
		return h, err
	}
	if window <= 0 {
		return h, errors.New("positive observation window required")
	}
	started := time.Now()
	first := Observe(ctx, s.Fleet, remote, 0)
	sweep := time.Since(started)
	reference := referenceHeight(first)
	if err := wait(ctx, window); err != nil {
		return h, err
	}
	second := Observe(ctx, s.Fleet, remote, reference)
	// A public network can go several minutes without a block, and a block that
	// lands mid-sweep reaches only the nodes sampled after it. A node that has
	// not advanced is sampled again (against its first sample) after another
	// window, a bounded number of times; a stalled chain or node still fails.
	for extra := 0; extra < idleExtensions; extra++ {
		lagging := laggingCore(s.Fleet, first, second, focus)
		if len(lagging) == 0 {
			break
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < window+sweep {
			break
		}
		if err := wait(ctx, window); err != nil {
			break
		}
		maps.Copy(second.Nodes, observeTargets(ctx, s.Fleet, remote, reference, lagging))
		second.ID = ""
		second.ID = hash(second)
	}
	return assessHealth(s, first, second, plan, window.String(), true), nil
}

func assessHealth(s, first, second Snapshot, plan *Plan, label string, progress bool) Health {
	return assessHealthProgress(s, first, second, plan, label, progress, progress)
}

func assessHealthProgress(s, first, second Snapshot, plan *Plan, label string, progress, coreProgress bool) Health {
	h := Health{Window: label, Problems: []string{}, Nodes: map[string]NodeHealth{}}
	h.Snapshot = second
	// Each distinct block, and the first validator seen to hold it.
	var blocks, holders []string
	for _, t := range s.Fleet.Targets {
		a, b := first.Nodes[t.Name], second.Nodes[t.Name]
		start := len(h.Problems)
		if a.Error != "" || b.Error != "" {
			h.Nodes[t.Name] = NodeHealth{Status: "unknown", Problems: []string{"Observation unavailable"}}
			h.Problems = append(h.Problems, t.Name+": observation unavailable")
			continue
		}
		if err := a.Healthy(t); err != nil {
			h.Problems = append(h.Problems, t.Name+": first "+err.Error())
		}
		if err := b.Healthy(t); err != nil {
			h.Problems = append(h.Problems, t.Name+": "+err.Error())
		}
		if baseline := s.Nodes[t.Name]; baseline.Error == "" && baseline.FilesHash != "" && !samePlannedIdentity(baseline, a, b, t, plan) {
			h.Problems = append(h.Problems, t.Name+": identity/configuration/protocol changed")
		}
		if t.Containers["core"] != "" && (b.Chain.CoreHeight < a.Chain.CoreHeight || (coreProgress && b.Chain.CoreHeight == a.Chain.CoreHeight) || b.Chain.ChainLockHeight < a.Chain.ChainLockHeight) {
			h.Problems = append(h.Problems, t.Name+": Core not advancing")
		}
		if t.Role == "validator" {
			if b.Chain.PlatformHeight < a.Chain.PlatformHeight || (progress && b.Chain.PlatformHeight == a.Chain.PlatformHeight) || b.Chain.DAPIHeight < a.Chain.DAPIHeight {
				h.Problems = append(h.Problems, t.Name+": Platform not advancing")
			} else if b.Chain.DAPIHeight > b.Chain.PlatformHeight+5 || b.Chain.DAPIHeight+5 < b.Chain.PlatformHeight {
				// Not ready, but not a regression: DAPI can still catch up.
				h.Problems = append(h.Problems, t.Name+": DAPI height apart from Platform")
			}
			// Only two blocks that differ at the same height show a fork, and
			// that puts every validator in doubt. A validator that reports no
			// block (its Platform is down or behind, or the sample asked for no
			// height) is unhealthy by itself: its silence says nothing about
			// the block the others hold.
			if !digestRE.MatchString(b.Chain.PlatformHash) {
				h.Problems = append(h.Problems, t.Name+": Platform block unavailable")
			} else if !slices.Contains(blocks, b.Chain.PlatformHash) {
				blocks, holders = append(blocks, b.Chain.PlatformHash), append(holders, t.Name)
			}
		}
		problems := slices.Clone(h.Problems[start:])
		status := "healthy"
		if len(problems) > 0 {
			status = "degraded"
		}
		h.Nodes[t.Name] = NodeHealth{Healthy: len(problems) == 0, Status: status, Problems: problems}
	}
	// A fork is a fact about the fleet, not about the validator that happened
	// to be listed after the first block: it is reported once, under no node's
	// name, so no rule about one node's own health can set it aside.
	if len(blocks) > 1 {
		h.Problems = append(h.Problems, disagreementProblem+": "+strings.Join(holders, " and ")+" hold different blocks at one height")
		for _, t := range s.Fleet.Targets {
			if t.Role == "validator" && h.Nodes[t.Name].Status != "unknown" {
				n := h.Nodes[t.Name]
				n.Healthy = false
				n.Status = "degraded"
				n.Problems = append(n.Problems, disagreementProblem)
				h.Nodes[t.Name] = n
			}
		}
	}
	h.Healthy = len(h.Problems) == 0
	h.ObservedAt = time.Now().UTC()
	return h
}

const disagreementProblem = "consensus block disagreement"

// disagreement returns the fork a health assessment witnessed, or "".
func disagreement(h Health) string {
	for _, p := range h.Problems {
		if strings.HasPrefix(p, disagreementProblem) {
			return p
		}
	}
	return ""
}

// idleExtensions bounds how many extra observation windows a node that has not
// advanced is given.
const idleExtensions = 3

func laggingCore(f Fleet, first, second Snapshot, focus []string) []Target {
	var out []Target
	for _, t := range f.Targets {
		if len(focus) > 0 && !slices.Contains(focus, t.Name) {
			continue
		}
		a, b := first.Nodes[t.Name], second.Nodes[t.Name]
		if t.Containers["core"] == "" || a.Error != "" || b.Error != "" || a.Chain.CoreHeight <= 0 || b.Chain.CoreHeight <= 0 {
			continue
		}
		if b.Chain.CoreHeight <= a.Chain.CoreHeight {
			out = append(out, t)
		}
	}
	return out
}

// Count only observed healthy owned validators, not guessed availability of
// unrelated public-testnet operators. Every observed quorum must retain >2/3.
//
// A validator that is itself unhealthy (its Platform is down or behind, or the
// host could not be reached) is not a witness, whether it reports no quorum
// or one it remembers from before it fell behind. It already counts as lost
// voting power in every quorum the others report; neither its silence nor its
// stale view may also stop every withdrawal for as long as it stays down.
func CanWithdraw(s Snapshot, target Target) error {
	if target.Role != "validator" {
		return nil
	}
	healthy := map[string]bool{}
	for _, t := range s.Fleet.Targets {
		if t.Role == "validator" && t.Name != target.Name && s.Nodes[t.Name].Healthy(t) == nil {
			healthy[strings.ToLower(s.Nodes[t.Name].Chain.ProTxHash)] = true
		}
	}
	witnesses := 0
	for _, t := range s.Fleet.Targets {
		if t.Role != "validator" {
			continue
		}
		if s.Nodes[t.Name].Healthy(t) != nil {
			continue
		}
		powers := s.Nodes[t.Name].Chain.VotingPower
		if len(powers) == 0 {
			return errors.New("quorum membership unavailable")
		}
		witnesses++
		total, remaining := int64(0), int64(0)
		for id, power := range powers {
			if !digestRE.MatchString(id) || power <= 0 || power > 1000000000 {
				return errors.New("invalid quorum power")
			}
			total += power
			if healthy[id] {
				remaining += power
			}
		}
		if remaining <= 2*total/3 {
			return fmt.Errorf("withdrawing %s lacks observed >2/3 voting power in quorum reported by %s", target.Name, t.Name)
		}
	}
	if witnesses == 0 {
		return errors.New("quorum membership unavailable")
	}
	return nil
}
func nativePreserved(base, current map[string]string, selected []string) bool {
	filter := func(v map[string]string) map[string]string {
		out := map[string]string{}
		for k, s := range v {
			if slices.Contains(selected, "core") && strings.HasPrefix(k, "dashd:") {
				continue
			}
			out[k] = s
		}
		return out
	}
	return hash(filter(base)) == hash(filter(current))
}

// Tenderdash exits when Core's RPC goes away and Docker restarts it, so a Core
// replacement moves Tenderdash's start time and restart count. It must be the
// same running container, image and configuration; no other service may restart.
func dependentRestart(component string, base, current Container, selected []string) bool {
	if component != "tenderdash" || !slices.Contains(selected, "core") || !current.Running || current.Restarts < base.Restarts {
		return false
	}
	current.StartedAt, current.Restarts = base.StartedAt, base.Restarts
	return hash(current) == hash(base)
}
func Preserved(base, current Observation, selected []string) error {
	if base.FilesHash != current.FilesHash || hash(base.Companions) != hash(current.Companions) || !nativePreserved(base.NativeProcesses, current.NativeProcesses, selected) {
		return errors.New("configuration/companion drift")
	}
	for c, b := range base.Components {
		a, ok := current.Components[c]
		if !ok || a.ConfigHash != b.ConfigHash {
			return errors.New("workload configuration drift")
		}
		if !slices.Contains(selected, c) && hash(a) != hash(b) && !dependentRestart(c, b, a, selected) {
			return fmt.Errorf("unselected %s changed", c)
		}
	}
	return nil
}
