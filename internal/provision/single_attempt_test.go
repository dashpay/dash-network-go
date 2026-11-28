package provision

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/smithy-go"
)

// quickThrottle shortens the pause between the repeats of a throttled launch.
func quickThrottle(t *testing.T) {
	t.Helper()
	wait := launchThrottleWait
	launchThrottleWait = time.Millisecond
	t.Cleanup(func() { launchThrottleWait = wait })
}

// A refusal is read as "nothing was launched" and the intent is withdrawn. That
// reading is sound only for the answer to the one request that was sent: every
// launch therefore turns the SDK's own retries off. A throttle is repeated
// here, because EC2 turned that very request away.
func TestLaunchIsSentOnceAndOnlyAThrottleIsRepeated(t *testing.T) {
	quickThrottle(t)
	throttle := &smithy.GenericAPIError{Code: "RequestLimitExceeded", Message: "slow down"}
	once := func(t *testing.T, limits []int, calls int) {
		t.Helper()
		if len(limits) != calls {
			t.Fatalf("%d launch requests, expected %d", len(limits), calls)
		}
		for _, limit := range limits {
			if limit != 1 {
				t.Fatalf("launch request left to the SDK's own retries (limit %d)", limit)
			}
		}
	}
	t.Run("a throttle that passes", func(t *testing.T) {
		p, c, s := setup(t)
		calls := 0
		c.BeforeRun = func(*ec2.RunInstancesInput) error {
			if calls++; calls == 1 {
				return throttle
			}
			return nil
		}
		r, err := run(context.Background(), p, c, s, "runner-1")
		if err != nil || r.Phase != "compute-ready" || len(c.Instances) != len(p.Targets) {
			t.Fatal("a throttled launch was not repeated", err, r.Phase)
		}
		once(t, c.RunAttempts, len(p.Targets)+1)
	})
	t.Run("a throttle that lasts", func(t *testing.T) {
		p, c, s := setup(t)
		c.BeforeRun = func(*ec2.RunInstancesInput) error { return throttle }
		if _, err := run(context.Background(), p, c, s, "runner-1"); err == nil {
			t.Fatal("expected failure")
		}
		once(t, c.RunAttempts, launchAttempts)
		// It says nothing about an earlier request: the intent stays.
		if s.record.Nodes[p.Targets[0].Name].Phase != "launching" {
			t.Fatal("a throttle was taken for a refusal")
		}
	})
	t.Run("no other answer is repeated", func(t *testing.T) {
		p, c, s := setup(t)
		c.BeforeRun = func(*ec2.RunInstancesInput) error { return errors.New("connection reset") }
		if _, err := run(context.Background(), p, c, s, "runner-1"); err == nil {
			t.Fatal("expected failure")
		}
		once(t, c.RunAttempts, 1)
	})
}

// The journal can call a target pending while an instance with its tags runs:
// a refusal that answered a launch which had started one. Cleanup does not take
// the journal at its word. Nothing is retired beside that instance, and once it
// is terminated it is journaled like any other before the name is given up.
func TestReleaseAsksForATargetTheJournalCallsPending(t *testing.T) {
	p, c, s := ipamSetup(t)
	// The fake starts the instance, then answers with a refusal.
	c.AfterRun = func() error { return &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "token expired"} }
	if _, err := ipamRun(p, c, s); err == nil {
		t.Fatal("expected the launch failure")
	}
	c.AfterRun = nil
	for _, target := range p.Targets {
		if s.record.Nodes[target.Name].Phase != "pending" {
			t.Fatal("refused launch not constructed", s.record.Nodes[target.Name].Phase)
		}
	}
	if len(c.Instances) != 1 {
		t.Fatal("running instance not constructed", len(c.Instances))
	}
	if _, err := ipamRelease(p, c, s); err == nil || s.record.Phase == "addresses-released" {
		t.Fatal("released beside a running instance the journal does not know", err)
	}
	terminateFixture(c)
	r, err := ipamRelease(p, c, s)
	if err != nil || r.Phase != "addresses-released" || c.releases != 0 {
		t.Fatal("fleet could not be retired once its instance was terminated", err)
	}
	journaled := 0
	for _, target := range p.Targets {
		n := r.Nodes[target.Name]
		if (n.Phase == "present") != (n.InstanceID != "") {
			t.Fatalf("target left unresolved: %+v", n)
		}
		if n.InstanceID != "" {
			if n.InstanceID != aws.ToString(c.Instances[0].InstanceId) {
				t.Fatal("journaled another instance", n.InstanceID)
			}
			journaled++
		}
	}
	if journaled != 1 {
		t.Fatalf("one instance exists, %d are journaled", journaled)
	}
	if err = r.Retired(); err != nil {
		t.Fatal(err)
	}
}
