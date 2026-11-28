package managed

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestReadinessWaitsForEvidenceNotFourMinuteFloor(t *testing.T) {
	p, r, b := readinessFixture(t)
	waits := 0
	b.observe = func(q Request, o *Observation) {
		if waits < 5 {
			o.Chain.CoreHeight = 200
			o.Chain.ChainLockHeight = 200
			o.Chain.PlatformHeight = 200
			o.Chain.DAPIHeight = 200
		}
	}
	r.Wait = func(ctx context.Context, d time.Duration) error {
		if d != 15*time.Second {
			t.Fatalf("fixed wait %s", d)
		}
		waits++
		if waits > 6 {
			return errors.New("too many waits")
		}
		return nil
	}
	ctx, c := deadline()
	defer c()
	h, e := r.planHealth(ctx, p)
	if e != nil || !h.Healthy || waits != 5 {
		t.Fatalf("slow block rejected or unnecessary waits: %v %d %v", e, waits, h.Problems)
	}
}

func TestReadinessImmediateEvidenceDoesNotSleep(t *testing.T) {
	p, r, _ := readinessFixture(t)
	r.Wait = func(context.Context, time.Duration) error { t.Fatal("sleep after evidence available"); return nil }
	ctx, c := deadline()
	defer c()
	h, e := r.planHealth(ctx, p)
	if e != nil || !h.Healthy {
		t.Fatal(e, h.Problems)
	}
}

func TestReadinessDeadlineAndIdentityRemainHardGates(t *testing.T) {
	for _, drift := range []bool{false, true} {
		p, r, b := readinessFixture(t)
		b.observe = func(q Request, o *Observation) {
			o.Chain.CoreHeight = 200
			o.Chain.PlatformHeight = 200
			o.Chain.DAPIHeight = 200
			if drift {
				o.Chain.ProTxHash = h64("foreign")
			}
		}
		r.Wait = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
		ctx, c := deadline()
		h, e := r.planHealth(ctx, p)
		c()
		if e == nil || h.Healthy {
			t.Fatal("unsafe progress accepted", drift)
		}
	}
}

func TestReadinessFreshWithdrawalDoesNotRequireANewBlock(t *testing.T) {
	p, r, b := readinessFixture(t)
	b.observe = func(q Request, o *Observation) {
		o.Chain.CoreHeight = 200
		o.Chain.PlatformHeight = 200
		o.Chain.DAPIHeight = 200
	}
	r.Wait = func(context.Context, time.Duration) error { t.Fatal("withdrawal fixed wait"); return nil }
	ctx, c := deadline()
	defer c()
	h, e := r.withdrawalHealth(ctx, p)
	if e != nil || !h.Healthy {
		t.Fatal(e, h.Problems)
	}
}
