package managed

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// LegacyTestnetV5 names the miner lease policy on the wire. The lease was
// written for the legacy testnet v5 migration and outlived it: the migration is
// retired, and the name is what the host worker checks before it touches a
// miner (mining_guard). It selects nothing else.
const LegacyTestnetV5 = "legacy-testnet-v5"

// Recovery is independently armed on each miner before generation is stopped.
// Expiry restores mining; it never grants permission for another withdrawal.
type MiningReceipt struct {
	ServiceHash string `json:"serviceHash"`
	Active      bool   `json:"active"`
	OperationID string `json:"operationId"`
	Paused      bool   `json:"paused"`
	ExpiresAt   int64  `json:"expiresAt"`
}

func miningTargets(p Plan) []Target {
	var out []Target
	if policy := p.miningPolicy(); policy != nil {
		for _, t := range p.Snapshot.Fleet.Targets {
			if slices.Contains(policy.Miners, t.Name) {
				out = append(out, t)
			}
		}
	}
	return out
}

func (r Runner) miningCall(ctx context.Context, p Plan, t Target, action string) (Observation, error) {
	q := request(p.Snapshot.Fleet, t, action)
	q.OperationID = p.ID
	q.Operation = p.Operation
	q.Migration = p.miningPolicy()
	before := p.Snapshot.Nodes[t.Name]
	q.Expected = &before
	return r.Remote.Call(ctx, q)
}

func (r Runner) resumeMining(p Plan) error {
	var result error
	for _, t := range miningTargets(p) {
		// Each miner has its own deadline: one unreachable host must not use
		// up the time in which the others are resumed.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		o, e := r.miningCall(ctx, p, t, "mining_resume")
		cancel()
		if e == nil && (o.Mining == nil || o.Mining.Paused || !o.Mining.Active) {
			e = errors.New("mining resume unverified")
		}
		if e != nil {
			result = errors.Join(result, fmt.Errorf("%s mining resume: %w", t.Name, e))
		}
	}
	return result
}
