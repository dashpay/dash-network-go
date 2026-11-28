package provision

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func stale(t *testing.T, launch, allocation time.Duration) {
	t.Helper()
	l, a := StaleLaunchAfter, StaleAllocationAfter
	StaleLaunchAfter, StaleAllocationAfter = launch, allocation
	t.Cleanup(func() { StaleLaunchAfter, StaleAllocationAfter = l, a })
}

// The write that would record a launch intent fails, so no launch is requested.
// The interruption must not claim an attempt that was never made: the journal
// would then hold an intent that no resume may repeat for fifteen minutes.
func TestFailedLaunchIntentRecordsNoAttempt(t *testing.T) {
	for _, kind := range []string{"refused", "stored, acknowledgement lost"} {
		t.Run(kind, func(t *testing.T) {
			p, c, s := setup(t)
			failed := false
			once := func(r Record) error {
				if !failed && r.Nodes[p.Targets[0].Name].Phase == "launching" {
					failed = true
					return errors.New("journal unavailable")
				}
				return nil
			}
			if kind == "refused" {
				s.failSave = once
			} else {
				s.lostAck = once
			}
			if _, err := run(context.Background(), p, c, s, "runner-1"); err == nil || !failed {
				t.Fatal("expected the checkpoint failure", err)
			}
			if s.record.Phase != "interrupted" || !strings.Contains(s.record.LastError, "journal unavailable") || s.owner != "" {
				t.Fatalf("interruption lost: phase %q, error %q", s.record.Phase, s.record.LastError)
			}
			if len(c.Requests) != 0 || s.record.Nodes[p.Targets[0].Name].Phase != "pending" {
				t.Fatal("journal records a launch attempt that was never made")
			}
			r, err := run(context.Background(), p, c, s, "runner-2")
			if err != nil || r.Phase != "compute-ready" || len(c.Instances) != 2 {
				t.Fatal("resume after a failed checkpoint", err)
			}
		})
	}
}

func TestRejectedLaunchClearsIntentAndResumes(t *testing.T) {
	quickThrottle(t)
	for name, rejection := range map[string]error{
		"limit":        &smithy.GenericAPIError{Code: "VcpuLimitExceeded", Message: "quota"},
		"capacity":     &smithy.GenericAPIError{Code: "InsufficientInstanceCapacity", Message: "no capacity"},
		"client error": &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 400}}, Err: &smithy.GenericAPIError{Code: "SomeLaterRefusal"}},
	} {
		t.Run(name, func(t *testing.T) {
			p, c, s := setup(t)
			c.BeforeRun = func(*ec2.RunInstancesInput) error { return rejection }
			if _, err := run(context.Background(), p, c, s, "runner-1"); err == nil || !strings.Contains(err.Error(), "nothing launched") {
				t.Fatal("rejection not reported", err)
			}
			if n := s.record.Nodes[p.Targets[0].Name]; n.Phase != "pending" || !n.AttemptedAt.IsZero() || s.record.Phase != "interrupted" {
				t.Fatalf("refused launch left intent behind: %+v", n)
			}
			c.BeforeRun = nil
			r, err := run(context.Background(), p, c, s, "runner-2")
			if err != nil || r.Phase != "compute-ready" || len(c.Instances) != 2 {
				t.Fatal("refused launch could not be resumed", err)
			}
		})
	}
	// A fault that says nothing about the outcome keeps the intent.
	for name, unknown := range map[string]error{
		"server fault": &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 500}}, Err: &smithy.GenericAPIError{Code: "InternalError"}},
		"throttle":     &smithy.GenericAPIError{Code: "RequestLimitExceeded"},
		"transport":    errors.New("connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			p, c, s := setup(t)
			c.BeforeRun = func(*ec2.RunInstancesInput) error { return unknown }
			if _, err := run(context.Background(), p, c, s, "runner-1"); err == nil {
				t.Fatal("expected failure")
			}
			if s.record.Nodes[p.Targets[0].Name].Phase != "launching" {
				t.Fatal("uncertain launch treated as refused")
			}
		})
	}
}

// A launch whose outcome was lost is not repeated while it may still appear.
// Long after, it is repeated under the same client token, which cannot start a
// second instance.
func TestStaleLaunchIsRepeatedUnderItsToken(t *testing.T) {
	for _, kind := range []string{"never started", "started, answer lost, not listed"} {
		t.Run(kind, func(t *testing.T) {
			p, c, s := setup(t)
			if kind == "never started" {
				c.BeforeRun = func(*ec2.RunInstancesInput) error { return errors.New("transport unavailable") }
			} else {
				c.AfterRun = func() error { return errors.New("response lost") }
			}
			if _, err := run(context.Background(), p, c, s, "runner-1"); err == nil {
				t.Fatal("expected failure")
			}
			c.BeforeRun, c.AfterRun = nil, nil
			hidden := true
			c.Describe = func(*ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error) {
				if hidden {
					return &ec2.DescribeInstancesOutput{}, nil
				}
				return &ec2.DescribeInstancesOutput{Reservations: []types.Reservation{{OwnerId: aws.String(p.Network.AWS.AccountID), Instances: c.Instances}}}, nil
			}
			requests := len(c.Requests)
			if _, err := run(context.Background(), p, c, s, "runner-2"); err == nil || !strings.Contains(err.Error(), "no automatic relaunch") || len(c.Requests) != requests {
				t.Fatal("recent uncertain launch was repeated", err)
			}
			stale(t, 0, StaleAllocationAfter)
			c.BeforeRun = func(*ec2.RunInstancesInput) error { hidden = false; return nil }
			r, err := run(context.Background(), p, c, s, "runner-3")
			if err != nil || r.Phase != "compute-ready" {
				t.Fatal("stale launch intent not recovered", err)
			}
			tokens := map[string]bool{}
			for _, i := range c.Instances {
				tokens[aws.ToString(i.ClientToken)] = true
			}
			if len(c.Instances) != 2 || len(tokens) != 2 {
				t.Fatalf("recovery left %d instances for 2 targets", len(c.Instances))
			}
			for _, target := range p.Targets {
				if r.Nodes[target.Name].Phase != "present" || r.Nodes[target.Name].InstanceID == "" {
					t.Fatal("target unresolved", target.Name)
				}
			}
		})
	}
}

// A fleet whose launches were refused, or never answered, must still be
// deletable, and its name must pass to a successor.
func TestReleaseAcceptsTargetsThatNeverLaunched(t *testing.T) {
	for _, kind := range []string{"first refused", "second refused", "outcome unknown", "second outcome unknown", "started, answer lost"} {
		t.Run(kind, func(t *testing.T) {
			p, c, s := ipamSetup(t)
			launches := 0
			switch kind {
			case "first refused", "second refused":
				c.BeforeRun = func(*ec2.RunInstancesInput) error {
					if launches++; kind == "first refused" || launches == 2 {
						return &smithy.GenericAPIError{Code: "InsufficientInstanceCapacity", Message: "no capacity"}
					}
					return nil
				}
			case "outcome unknown", "second outcome unknown":
				c.BeforeRun = func(*ec2.RunInstancesInput) error {
					if launches++; kind == "outcome unknown" || launches == 2 {
						return errors.New("transport unavailable")
					}
					return nil
				}
			default:
				c.AfterRun = func() error { return errors.New("response lost") }
			}
			if _, err := ipamRun(p, c, s); err == nil {
				t.Fatal("expected the launch failure")
			}
			c.BeforeRun, c.AfterRun = nil, nil
			if kind == "started, answer lost" {
				// The unjournaled instance is still running: nothing may be retired.
				if _, err := ipamRelease(p, c, s); err == nil || s.record.Phase == "addresses-released" {
					t.Fatal("released beside a running instance", err)
				}
			}
			terminateFixture(c)
			if strings.HasSuffix(kind, "outcome unknown") {
				if _, err := ipamRelease(p, c, s); err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
					t.Fatal("a recent launch attempt was taken as never started", err)
				}
				stale(t, 0, StaleAllocationAfter)
			}
			r, err := ipamRelease(p, c, s)
			if err != nil || r.Phase != "addresses-released" || c.releases != 0 || s.owner != "" {
				t.Fatal("unlaunched fleet could not be retired", err)
			}
			journaled := 0
			for _, target := range p.Targets {
				n := r.Nodes[target.Name]
				if n.Phase == "launching" || (n.Phase == "present") != (n.InstanceID != "") {
					t.Fatalf("launch intent left unresolved: %+v", n)
				}
				if n.InstanceID != "" {
					journaled++
				}
			}
			if journaled != len(c.Instances) {
				t.Fatalf("%d instances exist, %d are journaled", len(c.Instances), journaled)
			}
			if err = r.Retired(); err != nil {
				t.Fatal(err)
			}
			next, err := p.Successor(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			successor, err := NewSuccessor(next, copyRecord(r))
			if err != nil || len(successor.Predecessor.Instances) != journaled {
				t.Fatal("name of an unlaunched fleet not handed over", err)
			}
			// The successor's journal survives a round trip with no instance at all.
			if err = copyRecord(successor).Validate(next); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An allocation intent with no tagged address long after the attempt never
// allocated: there is nothing to release, and the fleet can be retired.
func TestReleaseWithdrawsAStaleAllocationIntent(t *testing.T) {
	for _, kind := range []string{"never allocated", "allocated, answer lost"} {
		t.Run(kind, func(t *testing.T) {
			p, c, s := ipamSetup(t)
			if kind == "never allocated" {
				c.allocateBefore = func() error { return errors.New("transport failure") }
			} else {
				c.allocateAfter = func() error { return errors.New("reply lost") }
			}
			if _, err := ipamRun(p, c, s); err == nil || s.record.Nodes[p.Targets[0].Name].Address.Phase != "allocating" {
				t.Fatal("expected an allocation of unknown outcome", err)
			}
			terminateFixture(c)
			if kind == "never allocated" {
				if _, err := ipamRelease(p, c, s); err == nil || !strings.Contains(err.Error(), "no release inferred") {
					t.Fatal("a recent allocation attempt was taken as never made", err)
				}
				stale(t, StaleLaunchAfter, 0)
			}
			r, err := ipamRelease(p, c, s)
			if err != nil || r.Phase != "addresses-released" || len(c.addresses) != 0 {
				t.Fatal("stale allocation intent blocked cleanup", err)
			}
			a := r.Nodes[p.Targets[0].Name].Address
			if kind == "never allocated" && (a != nil || c.releases != 0) {
				t.Fatal("released or kept an address that never existed")
			}
			if kind != "never allocated" && (a == nil || a.Phase != "released" || c.releases != 1) {
				t.Fatal("the address that did exist was not released by its identity")
			}
			if err = r.Retired(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAssociationRecoversFromRejectionAndLostAnswers(t *testing.T) {
	t.Run("rejected", func(t *testing.T) {
		p, c, s := ipamSetup(t)
		c.associateBefore = func() error {
			return &smithy.GenericAPIError{Code: "IncorrectInstanceState", Message: "not running"}
		}
		if _, err := ipamRun(p, c, s); err == nil || !strings.Contains(err.Error(), "nothing associated") {
			t.Fatal("rejection not reported", err)
		}
		if a := s.record.Nodes[p.Targets[0].Name].Address; a == nil || a.Phase != "allocated" {
			t.Fatalf("refused association left intent behind: %+v", a)
		}
		c.associateBefore = nil
		if r, err := ipamRun(p, c, s); err != nil || r.Phase != "compute-ready" || c.allocations != 2 {
			t.Fatal("refused association could not be resumed", err)
		}
	})
	t.Run("outcome unknown", func(t *testing.T) {
		p, c, s := ipamSetup(t)
		c.associateBefore = func() error { return errors.New("transport failure") }
		if _, err := ipamRun(p, c, s); err == nil || s.record.Nodes[p.Targets[0].Name].Address.Phase != "associating" {
			t.Fatal("expected an association of unknown outcome", err)
		}
		c.associateBefore = nil
		attempts := c.associations
		if _, err := ipamRun(p, c, s); err == nil || !strings.Contains(err.Error(), "association outcome unknown") || c.associations != attempts {
			t.Fatal("recent uncertain association was repeated", err)
		}
		stale(t, StaleLaunchAfter, 0)
		r, err := ipamRun(p, c, s)
		if err != nil || r.Phase != "compute-ready" || c.allocations != 2 {
			t.Fatal("stale association intent not recovered", err)
		}
		for _, a := range c.addresses {
			if aws.ToString(a.AssociationId) == "" {
				t.Fatal("address left detached")
			}
		}
	})
	t.Run("failed checkpoint", func(t *testing.T) {
		// The write that would record the intent fails: no request follows, and
		// the journal must not say one was made.
		p, c, s := ipamSetup(t)
		s.failSave = func(r Record) error {
			if a := r.Nodes[p.Targets[0].Name].Address; a != nil && (a.Phase == "associating" || (a.Phase == "allocating" && c.allocations == 0)) {
				return errors.New("journal unavailable")
			}
			return nil
		}
		if _, err := ipamRun(p, c, s); err == nil || c.allocations != 0 || s.record.Nodes[p.Targets[0].Name].Address != nil {
			t.Fatal("journal records an allocation attempt that was never made", err)
		}
		s.failSave = func(r Record) error {
			if a := r.Nodes[p.Targets[0].Name].Address; a != nil && a.Phase == "associating" {
				return errors.New("journal unavailable")
			}
			return nil
		}
		if _, err := ipamRun(p, c, s); err == nil || c.associations != 0 || s.record.Nodes[p.Targets[0].Name].Address.Phase != "allocated" {
			t.Fatal("journal records an association attempt that was never made", err)
		}
		s.failSave = nil
		if r, err := ipamRun(p, c, s); err != nil || r.Phase != "compute-ready" || c.allocations != 2 || c.associations != 2 {
			t.Fatal("resume after failed checkpoints", err)
		}
	})
}

func TestRefusedClassification(t *testing.T) {
	status := func(code int, name string) error {
		return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}}, Err: &smithy.GenericAPIError{Code: name}}
	}
	for _, err := range []error{status(400, "Whatever"), status(403, "UnauthorizedOperation"), &smithy.GenericAPIError{Code: "InsufficientInstanceCapacity"}, &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"}} {
		if !refused(err) {
			t.Fatal("definite refusal treated as unknown", err)
		}
	}
	// An earlier request under the token succeeded: an instance may exist. A
	// request the server timed out on, or turned away for its rate, is a
	// client error by its status and still says nothing about the outcome.
	for _, err := range []error{status(500, "InternalError"), status(503, "Unavailable"), status(400, "IdempotentParameterMismatch"), status(400, "Throttling"), &smithy.GenericAPIError{Code: "RequestLimitExceeded"}, status(408, "RequestTimeout"), status(408, "SomeLaterTimeout"), status(429, "TooManyRequestsException"), status(429, "SomeLaterThrottle"), errors.New("timeout"), context.DeadlineExceeded, nil} {
		if refused(err) {
			t.Fatal("unknown outcome treated as a refusal", err)
		}
	}
}
