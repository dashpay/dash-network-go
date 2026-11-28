package managed

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// The lease a rollout holds on its paused miners (executeRollout). It
// serializes miner control calls with the renewer. Validator observations and
// restarts never hold this mutex; renewal continues during slow database
// startup. Every renewal failure cancels admission/apply immediately.
type fleetLease struct {
	r  Runner
	p  Plan
	mu sync.Mutex
}

var errMinerTips = errors.New("paused miners disagree on Core tip")

// Held miners keep following the public chain, and they are asked one after
// another: a block that arrives between two answers is not a disagreement.
// Ask again before giving up a lease that still has minutes to run.
func (l *fleetLease) check(ctx context.Context, renew bool) (int64, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if renew {
		// The renewal's time starts here, not while it waited for the lock
		// behind an admission check: that wait is not a lost lease.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
	}
	for attempt := 1; ; attempt++ {
		tip, hash, err := l.sweep(ctx, renew)
		if !errors.Is(err, errMinerTips) || attempt == 3 {
			return tip, hash, err
		}
	}
}
func (l *fleetLease) sweep(ctx context.Context, renew bool) (int64, string, error) {
	var tip, expiry int64
	var hash string
	for _, t := range miningTargets(l.p) {
		action := "mining_status"
		if renew {
			action = "mining_renew"
		}
		o, e := l.r.miningCall(ctx, l.p, t, action)
		if e != nil {
			return 0, "", e
		}
		original := l.p.Snapshot.Nodes[t.Name]
		if !SameIdentity(original, o, t) || Preserved(original, o, nil) != nil || o.Healthy(t) != nil {
			return 0, "", errors.New("managed miner identity or workload changed")
		}
		m := o.Mining
		baseline := l.p.Snapshot.Nodes[t.Name].Mining
		if m == nil || baseline == nil || !m.Paused || m.Active || m.OperationID != l.p.ID || m.ServiceHash != baseline.ServiceHash || m.ExpiresAt < time.Now().Add(2*time.Minute).Unix() {
			return 0, "", errors.New("fleet mining lease lost; no further withdrawal")
		}
		if o.Chain.CoreHeight < 1 || !digestRE.MatchString(o.Chain.CoreHash) {
			return 0, "", errors.New("paused Core checkpoint missing")
		}
		if tip != 0 && (o.Chain.CoreHeight != tip || o.Chain.CoreHash != hash) {
			return 0, "", errMinerTips
		}
		tip, hash = o.Chain.CoreHeight, o.Chain.CoreHash
		if expiry == 0 || m.ExpiresAt < expiry {
			expiry = m.ExpiresAt
		}
	}
	if tip < 1 || !digestRE.MatchString(hash) {
		return 0, "", errors.New("paused Core checkpoint missing")
	}
	// Each lease was checked when its miner answered. A slow later answer
	// must not outlast an earlier one: all of them hold at the same moment.
	if expiry < time.Now().Add(2*time.Minute).Unix() {
		return 0, "", errors.New("fleet mining lease lost; no further withdrawal")
	}
	return tip, hash, nil
}

func (l *fleetLease) keep(ctx context.Context, interval time.Duration) (context.Context, func() error) {
	run, cancel := context.WithCancelCause(ctx)
	done, stopped := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var result error
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-run.Done():
				return
			case <-ticker.C:
				// Both channels can be ready; stop must not wait on a renewal
				// that starts after it asked for shutdown.
				select {
				case <-done:
					return
				default:
				}
				_, _, err := l.check(run, true)
				if err != nil {
					cancel(fmt.Errorf("fleet mining renewal: %w", err))
					return
				}
			}
		}
	}()
	// The first call's answer is the lease's: a second call (a deferred one,
	// after a stop that reported a lost renewal) must not turn the
	// cancellation the first one made into another failure, or into none.
	return run, func() error {
		once.Do(func() {
			close(done)
			<-stopped
			result = context.Cause(run)
			cancel(context.Canceled)
		})
		return result
	}
}
