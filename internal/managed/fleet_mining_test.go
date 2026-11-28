package managed

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/rollout"
)

// fleetBackend adds the miners' lease to the plain host backend.
type fleetBackend struct {
	mu      sync.Mutex
	base    *backend
	paused  map[string]bool
	calls   []Request
	failure string
	failed  bool
}

func (b *fleetBackend) Call(ctx context.Context, q Request) (Observation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, q)
	if q.Action == "mining_pause" {
		b.paused[q.Target.Name] = true
	}
	if !b.failed && q.Action == b.failure {
		b.failed = true
		return Observation{}, errors.New("ambiguous " + q.Action)
	}
	if q.Action == "mining_resume" {
		delete(b.paused, q.Target.Name)
	}
	if strings.HasPrefix(q.Action, "mining_") {
		o := clone(b.base.nodes[q.Target.Name])
		o.Mining = &MiningReceipt{ServiceHash: h64("miner-service"), OperationID: q.OperationID, Paused: b.paused[q.Target.Name], Active: !b.paused[q.Target.Name], ExpiresAt: time.Now().Add(15 * time.Minute).Unix()}
		o.Chain.CoreHeight = 2000
		o.Chain.CoreHash = h64("tip")
		return o, nil
	}
	o, e := b.base.Call(ctx, q)
	if q.CoreCheckpointHeight > 0 {
		o.Chain.CoreCheckpointHash = h64("tip")
	}
	return o, e
}

// testnetFixture is a testnet fleet and a reviewed upgrade of its Platform
// images, with every node's Core image as it runs.
func testnetFixture(t *testing.T) (Plan, Runner, *backend) {
	s, r, _, b := setup(t)
	s.Fleet.ChainType, s.Fleet.CoreNetwork = "testnet", "test"
	for n, o := range s.Nodes {
		o.Chain.CoreNetwork = "test"
		o.Chain.PlatformProtocol = 13
		s.Nodes[n] = o
		b.nodes[n] = o
	}
	s.ID = ""
	s.ID = hash(s)
	r.Cloud = &cloud{f: s.Fleet}
	images := pins(s, "core,drive,tenderdash,dapi", "b")
	for n := range images {
		images[n]["core"] = s.Nodes[n].Components["core"].Digests[0]
	}
	p, e := Build(s, "upgrade", "core,drive,tenderdash,dapi", "", images, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	return p, r, b
}

// readinessFixture binds that plan to a rollout: the kind of plan whose gates
// poll for readiness from a fixed baseline.
func readinessFixture(t *testing.T) (Plan, Runner, *backend) {
	p, r, b := testnetFixture(t)
	if e := p.WithRollout(rollout.Options{Concurrency: 1}); e != nil {
		t.Fatal(e)
	}
	return p, r, b
}

var fleetMiners = []string{"miner-1", "miner-2"}

// fleetFixture is the shape of Testnet: 29 validators, all selected, and two
// unselected miners. The plan binds no rollout yet.
func fleetFixture(t *testing.T) (Plan, Runner, *fleetBackend) {
	p, r, b := testnetFixture(t)
	for i := 14; i <= 29; i++ {
		target := clone(p.Snapshot.Fleet.Targets[0])
		target.Name = fmt.Sprintf("validator-%02d", i)
		target.InstanceID = fmt.Sprintf("i-%017x", i)
		target.Address = fmt.Sprintf("192.0.2.%d", i)
		o := clone(p.Snapshot.Nodes[p.Snapshot.Fleet.Targets[0].Name])
		o.InstanceID = target.InstanceID
		o.Chain.ProTxHash = h64(target.Name)
		o.Chain.PlatformNodeID = h64(target.Name)[:40]
		p.Snapshot.Fleet.Targets = append(p.Snapshot.Fleet.Targets, target)
		p.Snapshot.Nodes[target.Name] = o
		b.nodes[target.Name] = o
		p.Images[target.Name] = clone(p.Images[p.Snapshot.Fleet.Targets[0].Name])
	}
	p.Snapshot.Fleet.Targets[3].Architecture = "arm64"
	for _, target := range p.Snapshot.Fleet.Targets {
		p.Targets = append(p.Targets, target.Name)
	}
	for i, name := range fleetMiners {
		target := Target{Name: name, Role: "core", MiningService: "dashd-generate-miner.service", InstanceID: fmt.Sprintf("i-%017x", 101+i), Address: fmt.Sprintf("192.0.2.%d", 101+i), Architecture: "amd64", Containers: map[string]string{"core": "core"}}
		o := clone(p.Snapshot.Nodes[p.Targets[0]])
		o.InstanceID = target.InstanceID
		o.Components = map[string]Container{"core": o.Components["core"]}
		o.Mining = &MiningReceipt{ServiceHash: h64("miner-service"), Active: true}
		p.Images[target.Name] = map[string]string{}
		p.Snapshot.Fleet.Targets = append(p.Snapshot.Fleet.Targets, target)
		p.Snapshot.Nodes[target.Name] = o
		b.nodes[target.Name] = o
	}
	p.Snapshot.ID = ""
	p.Snapshot.ID = hash(p.Snapshot)
	p.ID = ""
	p.ID = hash(p)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	r.Cloud = &cloud{f: p.Snapshot.Fleet}
	remote := &fleetBackend{base: b, paused: map[string]bool{}}
	b.observe = func(q Request, o *Observation) {
		if len(remote.paused) > 0 {
			o.Chain.CoreHeight = 2000
			o.Chain.ChainLockHeight = 1999
		}
	}
	r.Remote = remote
	enroll(t, p.Snapshot, r)
	remote.calls = nil
	return p, r, remote
}

// pausingFixture binds the fleet's plan to a rollout that pauses both miners:
// the plan a mining lease belongs to.
func pausingFixture(t *testing.T) (Plan, Runner, *fleetBackend) {
	p, r, b := fleetFixture(t)
	if err := p.WithRollout(rollout.Options{Concurrency: 2, PauseMining: true, Miners: fleetMiners}); err != nil {
		t.Fatal(err)
	}
	return p, r, b
}

func TestPausedHealthStillRequiresPlatformProgress(t *testing.T) {
	p, r, b := pausingFixture(t)
	r.fleetPaused = true
	b.base.observe = func(q Request, o *Observation) {
		o.Chain.CoreHeight = 2000
		o.Chain.PlatformHeight = 2000
		o.Chain.DAPIHeight = 2000
	}
	r.Wait = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
	ctx, c := deadline()
	defer c()
	if _, err := r.planHealth(ctx, p); err == nil {
		t.Fatal("stalled Platform accepted")
	}
}

func TestFleetRenewerCancelsWorkOnFailure(t *testing.T) {
	p, r, b := pausingFixture(t)
	b.paused = map[string]bool{"miner-1": true, "miner-2": true}
	b.failure = "mining_renew"
	lease := &fleetLease{r: r, p: p}
	ctx, c := deadline()
	defer c()
	run, stop := lease.keep(ctx, time.Millisecond)
	select {
	case <-run.Done():
	case <-time.After(time.Second):
		t.Fatal("lease failure did not cancel rollout")
	}
	if err := stop(); err == nil || !strings.Contains(err.Error(), "renewal") {
		t.Fatal(err)
	}
}
