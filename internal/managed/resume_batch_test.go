package managed

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/rollout"
)

// resumeHosts counts the applies each target receives, can lose every apply
// before its host, and can leave one target's observations unanswered.
type resumeHosts struct {
	mu      sync.Mutex
	b       *fleetBackend
	lost    bool
	silent  string
	applies map[string]int
}

func (h *resumeHosts) Call(ctx context.Context, q Request) (Observation, error) {
	h.mu.Lock()
	lost, silent := h.lost, h.silent == q.Target.Name && q.Action == "observe"
	if q.Action == "apply" {
		h.applies[q.Target.Name]++
	}
	h.mu.Unlock()
	if silent {
		return Observation{}, errors.New("ssh: connection timed out")
	}
	if q.Action == "apply" && lost {
		return Observation{}, errors.New("lost before the host")
	}
	return h.b.Call(ctx, q)
}

func (h *resumeHosts) applied(name string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.applies[name]
}

func journaledPair(t *testing.T) (Plan, Runner, *resumeHosts, []string) {
	t.Helper()
	p, r, b := fleetFixture(t)
	p.Migration = nil
	if err := p.WithRollout(rollout.Options{Concurrency: 2}); err != nil {
		t.Fatal(err)
	}
	hosts := &resumeHosts{b: b, lost: true, applies: map[string]int{}}
	r.Remote = hosts
	// A gate that cannot pass must end the test, not spin until its deadline.
	var waits atomic.Int32
	r.Wait = func(ctx context.Context, _ time.Duration) error {
		if waits.Add(1) > 200 {
			return context.DeadlineExceeded
		}
		return ctx.Err()
	}
	ctx, c := deadline()
	defer c()
	record, err := r.Execute(ctx, p)
	if err == nil || len(record.PendingTargets) != 2 {
		t.Fatal("batch not journaled", err, record.PendingTargets)
	}
	hosts.lost, hosts.applies = false, map[string]int{}
	return p, r, hosts, slices.Clone(record.PendingTargets)
}

// fallBehind makes validators report that they are catching up: unhealthy, and no
// voting power the fleet can count on. The first named one recovers when it
// has been replaced.
func fallBehind(hosts *resumeHosts, names ...string) {
	previous := hosts.b.base.observe
	hosts.b.base.observe = func(q Request, o *Observation) {
		previous(q, o)
		o.Problems = nil
		o.Chain.CatchingUp = slices.Contains(names, q.Target.Name) && (q.Target.Name != names[0] || hosts.applied(names[0]) == 0)
	}
}

func TestManagedResumeFinishesTheDownMemberAndSparesTheOneNotReached(t *testing.T) {
	p, r, hosts, batch := journaledPair(t)
	down, spared := batch[0], batch[1]
	// One member is down, and three more validators of the quorum are behind.
	// The other member still serves on the containers the plan's snapshot
	// saw: taking it too would leave seven of twelve.
	fallBehind(hosts, down, "validator-03", "validator-04", "validator-05")
	ctx, c := deadline()
	defer c()
	record, err := r.Execute(ctx, p)
	if err == nil || hosts.applied(down) != 1 || hosts.applied(spared) != 0 {
		t.Fatal(err, hosts.applies)
	}
	if slices.Contains(record.PendingTargets, spared) || record.Completed[spared] || !record.Completed[down] {
		t.Fatal("the member not reached was not returned to the queue", err, record.PendingTargets, record.Completed[down])
	}
}

func TestManagedResumeDoesNotWithdrawAMemberThatMayBeServing(t *testing.T) {
	for _, doubt := range []string{"observation unanswered", "healthy part-way through its replacement"} {
		t.Run(doubt, func(t *testing.T) {
			p, r, hosts, batch := journaledPair(t)
			down, doubtful := batch[0], batch[1]
			fallBehind(hosts, down, "validator-03", "validator-04")
			if doubt == "observation unanswered" {
				hosts.silent = doubtful
			} else {
				// The lost apply had replaced one service before it died, and
				// the validator serves all the same.
				o := hosts.b.base.nodes[doubtful]
				pin := p.Images[doubtful]["dapi"]
				o.Components["dapi"] = Container{ID: h64(doubtful + "dapi" + pin), ImageID: "sha256:" + h64(pin), Image: pin, Digests: []string{pin}, ConfigHash: o.Components["dapi"].ConfigHash, Running: true, StartedAt: o.Components["dapi"].StartedAt}
			}
			ctx, c := deadline()
			defer c()
			// With one member down and two more validators behind, its quorum
			// cannot spare it: the member that is down is finished, then the
			// run stops, the batch still journaled.
			record, err := r.Execute(ctx, p)
			if err == nil || !strings.Contains(err.Error(), "journaled batch not resumed") || !strings.Contains(err.Error(), doubtful) || hosts.applied(down) != 1 || hosts.applied(doubtful) != 0 {
				t.Fatal(err, hosts.applies)
			}
			if !slices.Equal(record.PendingTargets, batch) {
				t.Fatal("held member left the journal", record.PendingTargets)
			}
			// With the fleet whole again every quorum keeps its two thirds
			// without it, as when the batch was first admitted.
			fallBehind(hosts, down)
			hosts.silent = ""
			record, err = r.Execute(ctx, p)
			if err != nil || record.Phase != "complete" || hosts.applied(doubtful) != 1 {
				t.Fatal(err, record.Phase, hosts.applies)
			}
		})
	}
}

func TestSerialResumeGatesACurrentTargetThatStillServes(t *testing.T) {
	s, r, m, b := setup(t)
	p, err := Build(s, "upgrade", "platform", "", pins(s, "platform", "b"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	enroll(t, s, r)
	b.fail, b.failOnce = "apply", true // the request is lost before the host
	ctx, c := deadline()
	defer c()
	if _, err = r.Execute(ctx, p); err == nil || m.r.Current == "" {
		t.Fatal("serial withdrawal not journaled", err, m.r.Current)
	}
	current := m.r.Current
	// The journaled target still serves on its previous images, and three
	// other validators have fallen off the chain since it was admitted.
	fallen := []string{"validator-10", "validator-11", "validator-12"}
	b.observe = func(q Request, o *Observation) {
		o.Chain.CatchingUp = slices.Contains(fallen, q.Target.Name) && q.Target.Name != current
	}
	b.calls = nil
	var waits atomic.Int32
	r.Wait = func(ctx context.Context, _ time.Duration) error {
		if waits.Add(1) > 200 {
			return context.DeadlineExceeded
		}
		return ctx.Err()
	}
	if _, err = r.Execute(ctx, p); err == nil {
		t.Fatal("resumed without the quorum gate")
	}
	for _, q := range b.calls {
		if q.Action == "apply" {
			t.Fatal("journaled target withdrawn from a fleet that cannot spare it:", err)
		}
	}
	fallen = nil
	record, err := r.Execute(ctx, p)
	if err != nil || record.Phase != "complete" {
		t.Fatal(err, record.Phase)
	}
}

func TestFleetLeaseStopAnswersOnce(t *testing.T) {
	p, r, _ := fleetFixture(t)
	ctx, c := deadline()
	defer c()
	run, stop := (&fleetLease{r: r, p: p}).keep(ctx, time.Hour)
	// The lease was never lost. A second stop (a deferred one) reports the
	// same, not the cancellation the first one made.
	if first, second := stop(), stop(); first != nil || second != nil || run.Err() == nil {
		t.Fatal(first, second, run.Err())
	}
}

func TestRolloutSeedWithoutCoreCompletesUnderAPause(t *testing.T) {
	p, r, b := fleetFixture(t)
	s := p.Snapshot
	seed := Target{Name: "seed-1", Role: "seed", InstanceID: "i-000000000000000c8", Address: "192.0.2.200", Architecture: "amd64", Containers: map[string]string{"tenderdash": "seed-1-tenderdash"}}
	first := s.Nodes[s.Fleet.Targets[0].Name]
	o := Observation{InstanceID: seed.InstanceID, At: first.At, Components: map[string]Container{"tenderdash": first.Components["tenderdash"]}, Companions: map[string]Container{}, FilesHash: first.FilesHash, Problems: []string{}}
	s.Fleet.Targets = append(slices.Clone(s.Fleet.Targets), seed)
	s.Nodes = clone(s.Nodes)
	s.Nodes[seed.Name] = o
	b.base.nodes[seed.Name] = o
	s.ID = ""
	s.ID = hash(s)
	images := Images{}
	for _, target := range s.Fleet.Targets {
		images[target.Name] = map[string]string{}
	}
	images[seed.Name]["tenderdash"] = "docker.io/dashpay/tenderdash@sha256:" + strings.Repeat("c", 64)
	p, err := BuildSelected(s, "upgrade", "tenderdash", "", images, []string{seed.Name}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err = p.WithRollout(rollout.Options{Concurrency: 1, PauseMining: true, Miners: []string{"miner-1", "miner-2"}}); err != nil {
		t.Fatal(err)
	}
	r.Cloud = &cloud{f: s.Fleet}
	// As the host worker: a target without a Core container reports no Core
	// tip, whatever checkpoint it is asked about.
	r.Remote = stagingBackend(func(ctx context.Context, q Request) (Observation, error) {
		o, e := b.Call(ctx, q)
		if q.Target.Containers["core"] == "" {
			o.Chain.CoreHeight, o.Chain.CoreHash, o.Chain.CoreCheckpointHash, o.Chain.ChainLockHeight = 0, "", "", 0
		}
		return o, e
	})
	enroll(t, s, r)
	ctx, c := deadline()
	defer c()
	record, err := r.Execute(ctx, p)
	if err != nil || record.Phase != "complete" || record.MiningPhase != "resumed" || len(b.paused) != 0 {
		t.Fatal(err, record.Phase, record.MiningPhase, b.paused)
	}
}

func TestRolloutPauseThatExpiredIsNotAdoptedSilently(t *testing.T) {
	p, r, b := coreRollout(t, "validator-25", "validator-26")
	// The controller is lost with the miners held: neither the apply nor the
	// resume that follows reaches a host.
	lost := true
	r.Remote = stagingBackend(func(ctx context.Context, q Request) (Observation, error) {
		if lost && (q.Action == "apply" || q.Action == "mining_resume") {
			return Observation{}, errors.New("connection lost")
		}
		return b.Call(ctx, q)
	})
	ctx, c := deadline()
	defer c()
	record, err := r.Execute(ctx, p)
	if err == nil || len(b.paused) != 2 {
		t.Fatal("interruption not constructed", err, b.paused, record.MiningPhase)
	}
	// The journal is left where a controller that died outright leaves it.
	// Fifteen minutes on, each host's watchdog has restored its miner.
	store := r.Store.(*memory)
	store.r.MiningPhase = "paused"
	lost = false
	b.paused = map[string]bool{}
	b.calls = nil
	record, err = r.Execute(ctx, p)
	if err == nil || !strings.Contains(err.Error(), "mining pause expired") || record.MiningPhase != "resumed" {
		t.Fatal("an expired pause was taken up again without a word:", err, record.MiningPhase)
	}
	for _, q := range b.calls {
		if q.Action == "mining_pause" || q.Action == "apply" {
			t.Fatal("rollout went on after its pause had expired:", q.Action)
		}
	}
	record, err = r.Execute(ctx, p)
	if err != nil || record.Phase != "complete" || record.MiningPhase != "resumed" || len(b.paused) != 0 {
		t.Fatal(err, record.Phase, record.MiningPhase, b.paused)
	}
}
