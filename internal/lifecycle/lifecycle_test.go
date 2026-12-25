package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/dashpay/dash-network-go/internal/bootstrap"
	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/provision"
	"github.com/dashpay/dash-network-go/internal/release"
	"github.com/dashpay/dash-network-go/internal/spec"
	"github.com/dashpay/dash-network-go/internal/testutil"
	"github.com/google/go-containerregistry/pkg/name"
)

func digest(s string) string { v := sha256.Sum256([]byte(s)); return hex.EncodeToString(v[:]) }

type fakeRemote struct {
	mu            sync.Mutex
	calls         []node.Request
	counts        map[string]int
	registrations map[string]string
	before        func(node.Request) error
	after         func(node.Request, *node.Observation) error
}

func (f *fakeRemote) Call(ctx context.Context, q node.Request) (node.Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := node.Observation{InstanceID: q.Target.InstanceID, PlanID: q.Context.PlanID, Action: q.Action}
	if err := ctx.Err(); err != nil {
		return o, err
	}
	f.calls = append(f.calls, q)
	if f.before != nil {
		if err := f.before(q); err != nil {
			return o, err
		}
	}
	id := digest(q.Target.Name)
	if q.Action != "mine-pause" && q.Action != "mine-start" {
		f.counts[q.Target.Name]++ // pausing or resuming the miner mines no block
	}
	height := int64(500 + f.counts[q.Target.Name])
	switch q.Action {
	case "render":
		o.Render = &node.Render{Version: "4.2.0-beta.3", Sidecars: sidecarRequests(q.Target.Role)}
	case "core-start", "core-finalize", "core-status", "fast-forward":
		o.Core = &node.Core{Mining: &node.Mining{Running: true, ContainerID: digest("miner")}, Genesis: digest("genesis"), Synced: true, Height: height, Headers: height, Peers: 13, ContainerID: digest("core" + q.Target.Name), ConfigSHA256: digest("config"), MasternodeState: "READY", ProTxHash: digest("protx" + q.Target.Name), ChainLockHeight: height - 1, Quorums: map[string]int{"llmq_devnet": 4, "llmq_devnet_dip0024": 2, "llmq_devnet_platform": 4}}
	case "wallet":
		o.PayoutAddress = "y" + strings.Repeat("1", 33)
		o.SporkAddress = "y" + strings.Repeat("2", 33)
	case "identity":
		o.OperatorPublicKey = id + id[:32]
		o.PlatformNodeID = id[:40]
	case "register":
		o.ProTxHash = digest("protx" + q.Registration.Name)
		o.Confirmations = 1
		f.registrations[q.Registration.Name] = o.ProTxHash
	case "platform-status":
		o.Platform = &node.Platform{Height: height, BlockAge: 2, DAPIHeight: height, ChainID: q.Context.PlatformChainID, NodeID: id[:40], ProTxHash: digest("protx" + q.Target.Name), DriveVersion: "4.2.0", ReferenceBlockHash: digest("block"), Containers: map[string]string{"drive": digest("drive"), "tenderdash": digest("td"), "dapi": digest("dapi"), "gateway": digest("gateway")}}
	}
	if f.after != nil {
		if err := f.after(q, &o); err != nil {
			return node.Observation{}, err
		}
	}
	return o, nil
}

// The sidecar images dashmate 4.2 requests: Tor on every node, the gateway
// rate limiter and its Redis on validators.
func sidecarRequests(role string) map[string]string {
	out := map[string]string{"core_tor": "osminogin/tor-simple:0.4.9.11@sha256:" + digest("tor")}
	if role == "validator" {
		out["gateway_rate_limiter"] = "envoyproxy/ratelimit:3fcc3609"
		out["gateway_rate_limiter_redis"] = "redis:alpine"
	}
	return out
}

// fakeRegistry pins any reference; a requested digest is kept.
type fakeRegistry struct{ calls *int }

func (f fakeRegistry) Inspect(ctx context.Context, ref string, arches []string) (release.Image, error) {
	if f.calls != nil {
		*f.calls++
	}
	parsed, err := name.ParseReference(ref, name.StrictValidation)
	if err != nil {
		return release.Image{}, err // the real registry parses strictly too
	}
	pin := "sha256:" + digest(ref)
	if d, ok := parsed.(name.Digest); ok {
		pin = d.DigestStr()
	}
	image := release.Image{Requested: ref, Pinned: parsed.Context().Digest(pin).Name()}
	for _, arch := range arches {
		image.Platforms = append(image.Platforms, release.Platform{OS: "linux", Architecture: arch, Digest: "sha256:" + digest(ref+arch)})
	}
	return image, nil
}

func setup(t *testing.T) (Plan, Runner, *memoryStore, *fakeRemote) {
	t.Helper()
	return setupAddresses(t, true)
}
func setupAddresses(t *testing.T, public bool) (Plan, Runner, *memoryStore, *fakeRemote) {
	t.Helper()
	return setupOptions(t, public, "")
}
func setupOptions(t *testing.T, public bool, acmeIssuer string) (Plan, Runner, *memoryStore, *fakeRemote) {
	t.Helper()
	n := testutil.ProvisionNetwork(t)
	if acmeIssuer != "" {
		n.Images["acme"] = "docker.io/goacme/lego:v5.5.2"
	}
	n.Nodes[0].Count = 13
	n.Nodes = append(n.Nodes, spec.NodeGroup{Name: "wallet", Role: "wallet", Count: 1, Architecture: n.Nodes[0].Architecture, InstanceType: n.Nodes[0].InstanceType})
	c := &testutil.Cloud{Network: n}
	s := &memoryStore{}
	p, err := provision.Prepare(context.Background(), n, testutil.Identity{Account: n.AWS.AccountID}, c)
	if err != nil {
		t.Fatal(err)
	}
	_, err = provision.Execute(context.Background(), p, testutil.Identity{Account: n.AWS.AccountID}, c, s, "compute", "test", time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range c.Instances {
		c.Instances[i].PrivateIpAddress = aws.String(fmt.Sprintf("10.0.0.%d", i+10))
		c.Instances[i].PublicIpAddress = aws.String(fmt.Sprintf("198.51.100.%d", i+10))
	}
	b, err := bootstrap.Build(p, testutil.Lock(t, n), bootstrap.Access{User: "ubuntu", Port: 22, Address: "private"})
	if err != nil {
		t.Fatal(err)
	}
	s.record.Bootstrap = &provision.BootstrapProgress{PlanID: b.ID, Phase: "hosts-ready", Nodes: map[string]provision.BootstrapNode{}}
	for _, x := range b.Targets {
		s.record.Bootstrap.Nodes[x.Name] = provision.BootstrapNode{Phase: "ready", ObservedAt: time.Now(), DockerVersion: "28.2.2", ComposeVersion: "2.37.1"}
	}
	live, err := provision.RunningTargets(context.Background(), p, s.record, c)
	if err != nil {
		t.Fatal(err)
	}
	var addresses map[string]string
	if public {
		addresses = map[string]string{}
		for name, v := range live {
			addresses[name] = aws.ToString(v.PublicIpAddress)
		}
	}
	plan, err := BuildWith(b, live, Options{Public: addresses, ACMEIssuer: acmeIssuer, ACMEEmail: "ops@example.org"}, 14, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRemote{counts: map[string]int{}, registrations: map[string]string{}}
	r := Runner{Identity: testutil.Identity{Account: n.AWS.AccountID}, Cloud: c, Store: s, Remote: f, Owner: "deploy", Version: "test", Wait: func(ctx context.Context) error { return ctx.Err() }, Registry: fakeRegistry{}}
	return plan, r, s, f
}
func execute(t *testing.T, p Plan, r Runner) (provision.Record, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.Execute(ctx, p, false)
}
func TestCompleteLifecycleResumeDoctorAndStop(t *testing.T) {
	p, r, s, f := setup(t)
	a, err := execute(t, p, r)
	if err != nil {
		t.Fatal(err)
	}
	if a.Deployment.Phase != "network-ready" || len(a.Deployment.Nodes) != 14 || s.owner != "" {
		t.Fatal("incomplete readiness")
	}
	// Rotation cycles are mined only after every registration and before DKG is enabled.
	last := func(action string) int {
		at := -1
		for i, q := range f.calls {
			if q.Action == action {
				at = i
			}
		}
		return at
	}
	if ff := last("fast-forward"); ff < 0 || ff < last("register") || ff > last("activate") || f.calls[ff].Target.Role != "wallet" {
		t.Fatal("fast-forward out of order")
	}
	height := a.Deployment.GenesisCoreHeight
	b, err := execute(t, p, r)
	if err != nil {
		t.Fatal(err)
	}
	if b.Deployment.GenesisCoreHeight != height || len(f.registrations) != 13 {
		t.Fatal("resume changed genesis or registrations")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := len(f.calls)
	h, err := r.Doctor(ctx, p, b)
	if err != nil || !h.Healthy {
		t.Fatal(h, err)
	}
	for _, q := range f.calls[start:] {
		if q.Action != "core-status" && q.Action != "platform-status" {
			t.Fatal("doctor mutated", q.Action)
		}
	}
	stopped, err := r.Execute(ctx, p, true)
	if err != nil || stopped.Deployment.Phase != "stopped" {
		t.Fatal(err)
	}
	if stopped.Deployment.Nodes[p.Validators()[0].Name].ProTxHash == "" {
		t.Fatal("stop lost identity")
	}
}
func TestAllTargetsPreflightBeforeMutation(t *testing.T) {
	p, r, s, f := setup(t)
	f.before = func(q node.Request) error {
		if q.Target.Name == p.Targets[3].Name {
			return errors.New("host key mismatch")
		}
		return nil
	}
	_, err := execute(t, p, r)
	if err == nil {
		t.Fatal("accepted unreachable host")
	}
	if len(f.calls) != 14 {
		t.Fatal("silently dropped targets", len(f.calls))
	}
	for _, q := range f.calls {
		if q.Action != "inspect" {
			t.Fatal("mutated before fleet preflight")
		}
	}
	if s.record.Deployment.Phase != "interrupted" || s.record.LastError == "" {
		t.Fatal("lost interruption")
	}
}

func TestHealthyFinalStageResumeUsesFreshReadOnlyProof(t *testing.T) {
	for _, stage := range []string{"health", "ready"} {
		t.Run(stage, func(t *testing.T) {
			p, r, s, f := setup(t)
			if _, err := execute(t, p, r); err != nil {
				t.Fatal(err)
			}
			s.record.Deployment.Stage = stage
			s.record.Deployment.Phase = "interrupted"
			start := len(f.calls)
			got, err := execute(t, p, r)
			if err != nil || got.Deployment.Phase != "network-ready" {
				t.Fatal("fresh resume verification failed", err)
			}
			reads := map[string]int{}
			for _, q := range f.calls[start:] {
				if q.Action != "inspect" && q.Action != "core-status" && q.Action != "platform-status" {
					t.Fatal("healthy resume repeated a mutation", q.Action)
				}
				if q.Action == "core-status" {
					reads[q.Target.Name]++
				}
			}
			for _, target := range p.Targets {
				if reads[target.Name] != 2 {
					t.Fatal("resume trusted cached readiness", target.Name, reads[target.Name])
				}
			}
		})
	}
}

func TestStaleReadyMarkerDoesNotSkipRequiredReconciliation(t *testing.T) {
	p, r, _, f := setup(t)
	if _, err := execute(t, p, r); err != nil {
		t.Fatal(err)
	}
	stopped, restarted := true, false
	f.before = func(q node.Request) error {
		if q.Action == "mine-start" {
			stopped, restarted = false, true
		}
		return nil
	}
	f.after = func(q node.Request, o *node.Observation) error {
		if q.Action == "core-status" && q.Target.Name == p.Miner().Name && stopped {
			o.Core.Mining.Running = false
		}
		return nil
	}
	got, err := execute(t, p, r)
	if err != nil || !restarted || got.Deployment.Phase != "network-ready" {
		t.Fatal("trusted a stale ready marker instead of repairing the stopped miner", err)
	}
}

func TestStopFreezesMiningBeforeWithdrawingValidators(t *testing.T) {
	for _, minerFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(minerFailure), func(t *testing.T) {
			p, r, _, f := setup(t)
			if _, err := execute(t, p, r); err != nil {
				t.Fatal(err)
			}
			minerStopped, othersStopped := false, 0
			f.before = func(q node.Request) error {
				if q.Action != "stop" {
					return nil
				}
				if q.Target.Name == p.Miner().Name {
					if minerFailure {
						return errors.New("miner unreachable")
					}
					minerStopped = true
					return nil
				}
				if !minerStopped {
					t.Error("validator stopped while miner could still advance DKG")
				}
				othersStopped++
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := r.Execute(ctx, p, true)
			if minerFailure {
				if err == nil || othersStopped != 0 {
					t.Fatal("continued shutdown after unverified miner stop", err)
				}
			} else if err != nil || !minerStopped || othersStopped != len(p.Targets)-1 {
				t.Fatal("incomplete ordered stop", err)
			}
		})
	}
}

func TestQuorumWaitExplainsBlockingNode(t *testing.T) {
	p, r, _, f := setup(t)
	name := p.Validators()[3].Name
	missing := false
	mining := false
	f.before = func(q node.Request) error {
		if q.Action == "mine-start" {
			mining = true
		}
		return nil
	}
	f.after = func(q node.Request, o *node.Observation) error {
		if q.Action == "core-status" && q.Target.Name == name && mining && !missing {
			missing = true
			delete(o.Core.Quorums, "llmq_devnet_platform")
		}
		return nil
	}
	var progress []string
	r.Progress = func(s string) { progress = append(progress, s) }
	if _, err := execute(t, p, r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(progress, "\n"), name+": missing llmq_devnet_platform (Core height ") {
		t.Fatal("quorum wait omitted the actual blocking node and reason", progress)
	}
}
func TestLostRegistrationAndPlatformResponseResume(t *testing.T) {
	for _, action := range []string{"register", "platform-start"} {
		t.Run(action, func(t *testing.T) {
			p, r, s, f := setup(t)
			once := false
			f.after = func(q node.Request, o *node.Observation) error {
				if q.Action == action && !once {
					once = true
					return errors.New("response lost")
				}
				return nil
			}
			_, err := execute(t, p, r)
			if err == nil {
				t.Fatal("lost response accepted")
			}
			initial := s.record.Deployment.GenesisCoreHeight
			f.after = nil
			got, err := execute(t, p, r)
			if err != nil {
				t.Fatal(err)
			}
			if initial != 0 && initial != got.Deployment.GenesisCoreHeight {
				t.Fatal("genesis rewritten")
			}
			if len(f.registrations) != 13 {
				t.Fatal("registrations missing")
			}
		})
	}
}
func TestChangedHostAndPlanRefused(t *testing.T) {
	p, r, _, f := setup(t)
	p.Targets[0].PeerAddress = "10.5.5.5"
	p.ID = ""
	p.ID = hash(p)
	_, err := execute(t, p, r)
	if err == nil || len(f.calls) > 0 {
		t.Fatal("address drift accepted")
	}
	p.RecipeSHA256 = strings.Repeat("0", 64)
	p.ID = ""
	p.ID = hash(p)
	if p.Validate() == nil {
		t.Fatal("unknown recipe accepted")
	}
	// The recipes existing networks were deployed with stay operable.
	for _, digest := range []string{
		"79f69fec33bfe3908997cd6352caddc10e28475f8522e9115e511a88c9d76a01",
		"5a1cbdb8e33f2b0e246b520b778ea141d15557ec0eecdc2d2c845f552d31160b",
		"dc1a2db706bf16f1889af77016c3f8169056f60a3481bef4a0eeae2223351ce4",
		"ec93dc9fb2e5a105eed96de54aedf2336488839501a2545fba3090c6ad1190e2",
	} {
		p2, _, _, _ := setup(t)
		p2.RecipeSHA256 = digest
		p2.ID = ""
		p2.ID = hash(p2)
		if p2.Validate() != nil {
			t.Fatal("known predecessor recipe refused: " + digest)
		}
	}
}
func TestDoctorNeverHidesUnreachableOrDivergentNode(t *testing.T) {
	for _, kind := range []string{"unreachable", "stalled", "fork", "wrong-identity", "restarting"} {
		t.Run(kind, func(t *testing.T) {
			p, r, s, f := setup(t)
			if _, err := execute(t, p, r); err != nil {
				t.Fatal(err)
			}
			name := p.Validators()[3].Name
			f.after = func(q node.Request, o *node.Observation) error {
				if q.Target.Name == name && q.Action == "platform-status" {
					switch kind {
					case "unreachable":
						return errors.New("SSH lost")
					case "stalled":
						// Not advancing, and the last block is older than an idle chain's.
						o.Platform.Height, o.Platform.BlockAge = 1, 300
					case "fork":
						o.Platform.ReferenceBlockHash = digest("fork")
					case "wrong-identity":
						o.Platform.NodeID = strings.Repeat("0", 40)
					case "restarting":
						o.Platform.Restarts = map[string]int{"drive": f.counts[q.Target.Name]}
					}
				}
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			h, err := r.Doctor(ctx, p, s.record)
			if err != nil || h.Healthy || len(h.Nodes) != 14 || h.Nodes[name].Healthy {
				t.Fatal("bad health projection", h, err)
			}
		})
	}
}
func TestBusyClaimAndDeadlineStopBeforeRemote(t *testing.T) {
	p, r, s, f := setup(t)
	s.owner = "other"
	if _, err := execute(t, p, r); err == nil {
		t.Fatal("stole claim")
	}
	if len(f.calls) != 0 {
		t.Fatal("remote work before claim")
	}
	s.owner = ""
	if _, err := r.Execute(context.Background(), p, false); err == nil {
		t.Fatal("no deadline accepted")
	}
}

func TestDoctorRequiresFreshChainLockAndPersistentMiner(t *testing.T) {
	for _, kind := range []string{"stale-chainlock", "miner-stopped"} {
		t.Run(kind, func(t *testing.T) {
			p, r, s, f := setup(t)
			if _, err := execute(t, p, r); err != nil {
				t.Fatal(err)
			}
			name := p.Miner().Name
			f.after = func(q node.Request, o *node.Observation) error {
				if q.Target.Name == name && q.Action == "core-status" {
					if kind == "stale-chainlock" {
						o.Core.ChainLockHeight = 1
					} else {
						o.Core.Mining.Running = false
					}
				}
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			h, err := r.Doctor(ctx, p, s.record)
			if err != nil || h.Healthy || h.Nodes[name].Healthy {
				t.Fatal("unhealthy Core/miner hidden", h, err)
			}
		})
	}
}
func TestLostCheckpointCancelsWorkAndRetainsRecoveryState(t *testing.T) {
	p, r, s, f := setup(t)
	s.failSave = func(v provision.Record) error {
		if v.Deployment != nil && v.Deployment.Stage == "core-start" {
			return errors.New("database unavailable")
		}
		return nil
	}
	_, err := execute(t, p, r)
	if err == nil {
		t.Fatal("lost journal accepted")
	}
	for _, q := range f.calls {
		// A render stages dashmate's files; it starts nothing.
		if q.Action != "inspect" && q.Action != "render" {
			t.Fatal("mutation after missing stage checkpoint")
		}
	}
	s.failSave = nil
	if _, err = execute(t, p, r); err != nil {
		t.Fatal("cannot recover original plan", err)
	}
}

func TestDoctorObservationWindowAndCancellation(t *testing.T) {
	p, r, s, f := setup(t)
	if _, err := execute(t, p, r); err != nil {
		t.Fatal(err)
	}
	r.Wait = nil
	r.ObservationWindow = 20 * time.Millisecond
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	health, err := r.Doctor(ctx, p, s.record)
	if err != nil || !health.Healthy || time.Since(start) < r.ObservationWindow || health.ObservationWindow != "20ms" {
		t.Fatal("observation interval not honored", health, err)
	}
	r.ObservationWindow = time.Minute
	f.calls = nil
	short, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	health, err = r.Doctor(short, p, s.record)
	if !errors.Is(err, context.DeadlineExceeded) || health.Healthy {
		t.Fatal("cancelled observation became healthy", health, err)
	}
	for _, q := range f.calls {
		if q.Action != "core-status" && q.Action != "platform-status" {
			t.Fatal("doctor mutated", q.Action)
		}
	}
}

func TestQuietMasternodeSyncBeforeStartingMining(t *testing.T) {
	p, r, _, f := setup(t)
	paused, started := false, false
	f.before = func(q node.Request) error {
		if q.Action == "mine-pause" {
			paused = true
		}
		if q.Action == "mine-start" {
			if !paused {
				return errors.New("mined before the quiet sync interval")
			}
			started = true
		}
		return nil
	}
	f.after = func(q node.Request, o *node.Observation) error {
		if q.Action == "core-status" && !paused {
			o.Core.Synced = false
		}
		return nil
	}
	if _, err := execute(t, p, r); err != nil {
		t.Fatal(err)
	}
	if !paused || !started {
		t.Fatal("quiet interval did not complete before mining")
	}
	for _, q := range f.calls {
		if q.Action == "stop" {
			t.Fatal("quiet sync stopped Core")
		}
	}
}

func TestPublicAdvertisingBindsJournaledElasticIPs(t *testing.T) {
	p, _, _, _ := setupAddresses(t, true)
	if p.Advertise != "public" {
		t.Fatal("public mode not recorded", p.Advertise)
	}
	for _, x := range p.Targets {
		if !strings.HasPrefix(x.PeerAddress, "198.51.100.") || !strings.HasPrefix(x.PrivateAddress, "10.0.0.") || VPCAddress(x) != x.PrivateAddress {
			t.Fatal("peer must be the Elastic IP and the VPC address kept", x)
		}
	}
	for _, peer := range p.PeerAddresses() {
		if !strings.HasPrefix(peer, "198.51.100.") {
			t.Fatal("Core peers must be public", peer)
		}
	}
	if q := p.Request(p.Targets[0], "inspect"); q.Context.Advertise != "public" {
		t.Fatal("worker context lacks the address mode")
	}
	// A private or altered peer address is refused, and so is a plan without the VPC address.
	for _, change := range []func(*Plan){
		func(x *Plan) { x.Targets[0].PeerAddress = "10.9.9.9" },
		func(x *Plan) { x.Targets[0].PrivateAddress = "" },
		func(x *Plan) { x.Advertise = "everywhere" },
	} {
		q := p
		q.Targets = append([]node.Target(nil), p.Targets...)
		change(&q)
		q.ID = ""
		q.ID = hash(q)
		if q.Validate() == nil {
			t.Fatal("invalid public plan accepted", q.Targets[0], q.Advertise)
		}
	}
	// dashmate's Core never connects to private addresses: no private plan.
	_, r, s, _ := setupAddresses(t, true)
	live, err := provision.RunningTargets(context.Background(), p.Bootstrap.Compute, s.record, r.Cloud)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BuildWith(p.Bootstrap, live, Options{}, 14, time.Now()); err == nil || !strings.Contains(err.Error(), "public addresses") {
		t.Fatal("private-address plan accepted", err)
	}
	q := p
	q.Advertise, q.Targets = "", privateTargets(p.Targets)
	q.ID = ""
	q.ID = hash(q)
	if q.Validate() == nil {
		t.Fatal("private-address plan validated")
	}
}

func TestPublicAdvertisingRefusesForeignElasticIP(t *testing.T) {
	p, r, s, _ := setupAddresses(t, true)
	c := r.Cloud.(*testutil.Cloud)
	c.Instances[0].PublicIpAddress = aws.String("203.0.113.7")
	if err := liveScope(context.Background(), p, s.record, c); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatal("changed Elastic IP not detected", err)
	}
}

func TestPublicAdvertisingDeploysEndToEnd(t *testing.T) {
	p, r, _, _ := setupAddresses(t, true)
	a, err := execute(t, p, r)
	if err != nil {
		t.Fatal(err)
	}
	if a.Deployment.Phase != "network-ready" {
		t.Fatal("public-address deployment incomplete", a.Deployment.Phase)
	}
}

func TestTrustedGatewayCertificatesPinTheLockedACMEClient(t *testing.T) {
	p, _, _, _ := setupOptions(t, true, "letsencrypt")
	if p.GatewayTLS == nil || p.GatewayTLS.Issuer != "letsencrypt" || len(p.GatewayTLS.Images) != 1 {
		t.Fatal("gateway TLS not pinned", p.GatewayTLS)
	}
	for _, image := range p.GatewayTLS.Images {
		if !strings.HasPrefix(image, "index.docker.io/goacme/lego@sha256:") {
			t.Fatal("ACME client not pinned by digest", image)
		}
	}
	for _, x := range p.Targets {
		for _, image := range x.Images {
			if image.Component == "acme" {
				t.Fatal("optional ACME client leaked into the upgradable target image set")
			}
		}
	}
	if q := p.Request(p.Targets[0], "inspect"); q.Context.GatewayTLS == nil {
		t.Fatal("worker context lacks gateway TLS")
	}
	for _, change := range []func(*Plan){
		func(x *Plan) { x.Advertise = ""; x.Targets = privateTargets(x.Targets) },
		func(x *Plan) { tls := *x.GatewayTLS; tls.Email = "nobody"; x.GatewayTLS = &tls },
		func(x *Plan) {
			tls := *x.GatewayTLS
			tls.Images = map[string]string{"arm64": "index.docker.io/goacme/lego@sha256:" + strings.Repeat("0", 64)}
			x.GatewayTLS = &tls
		},
	} {
		q := p
		q.Targets = append([]node.Target(nil), p.Targets...)
		change(&q)
		q.ID = ""
		q.ID = hash(q)
		if q.Validate() == nil {
			t.Fatal("invalid gateway TLS plan accepted")
		}
	}
	// No acme image in the network: trusted certificates cannot be planned.
	plain, _, _, _ := setupAddresses(t, true)
	if _, err := gatewayTLS(plain.Bootstrap, "letsencrypt", "ops@example.org"); err == nil || !strings.Contains(err.Error(), "acme image") {
		t.Fatal("trusted certificates planned without an ACME client", err)
	}
}

func privateTargets(in []node.Target) []node.Target {
	out := append([]node.Target(nil), in...)
	for i := range out {
		out[i].PeerAddress, out[i].PrivateAddress = out[i].PrivateAddress, ""
	}
	return out
}

func TestCoreOnlyDeployStopsBeforePlatformAndResumes(t *testing.T) {
	p, r, _, f := setup(t)
	r.CoreOnly = true
	a, err := execute(t, p, r)
	if err != nil {
		t.Fatal(err)
	}
	if a.Deployment.Phase != "deploying" || a.Deployment.Stage != "quorums" {
		t.Fatal("core-only deploy did not stop at the quorum wait", a.Deployment.Phase, a.Deployment.Stage)
	}
	mining := false
	for _, q := range f.calls {
		mining = mining || q.Action == "mine-start"
		if q.Action == "platform-start" {
			t.Fatal("Platform started by a core-only deploy")
		}
	}
	if !mining {
		t.Fatal("core-only deploy left Core without a miner")
	}
	r.CoreOnly = false
	start := len(f.calls)
	b, err := execute(t, p, r)
	if err != nil || b.Deployment.Phase != "network-ready" {
		t.Fatal("deploy did not resume to Platform", err)
	}
	for _, q := range f.calls[start:] {
		if q.Action == "fund" {
			t.Fatal("registered validators were funded again")
		}
	}
}

func TestPlatformEpochIsAPlanParameter(t *testing.T) {
	p, _, _, _ := setup(t)
	if p.PlatformEpochSeconds != DefaultEpochSeconds || p.Request(p.Targets[0], "platform").Context.PlatformEpochSeconds != 3600 {
		t.Fatal("default Platform epoch is not one hour", p.PlatformEpochSeconds)
	}
	rehash := func(q Plan) Plan { q.ID = ""; q.ID = hash(q); return q }
	for _, seconds := range []int{MinEpochSeconds - 1, MaxEpochSeconds + 1} {
		q := p
		q.PlatformEpochSeconds = seconds
		if rehash(q).Validate() == nil {
			t.Fatal("unsupported Platform epoch accepted", seconds)
		}
	}
	short := p
	short.PlatformEpochSeconds = 600
	short = rehash(short)
	if err := short.Validate(); err != nil {
		t.Fatal(err)
	}
	if q := short.Request(short.Targets[0], "platform"); q.Context.PlatformEpochSeconds != 600 {
		t.Fatal("Platform epoch not sent to nodes")
	}
	// Plans made before the option existed omit it; nodes then run 3600.
	older := p
	older.PlatformEpochSeconds = 0
	if err := rehash(older).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestBlockTimeIsAPlanParameter(t *testing.T) {
	p, r, s, _ := setup(t)
	if p.MiningIntervalSeconds != DefaultBlockSeconds {
		t.Fatal("default block time changed", p.MiningIntervalSeconds)
	}
	rehash := func(q Plan) Plan { q.ID = ""; q.ID = hash(q); return q }
	for _, seconds := range []int{MinBlockSeconds - 1, MaxBlockSeconds + 1} {
		q := p
		q.MiningIntervalSeconds = seconds
		if rehash(q).Validate() == nil {
			t.Fatal("unsupported block time accepted", seconds)
		}
	}
	slow := p
	slow.MiningIntervalSeconds = 150
	slow = rehash(slow)
	if err := slow.Validate(); err != nil {
		t.Fatal(err)
	}
	if q := slow.Request(slow.Targets[0], "core-status"); q.Context.MiningIntervalSeconds != 150 {
		t.Fatal("block time not sent to nodes")
	}
	if _, err := execute(t, slow, r); err != nil {
		t.Fatal(err)
	}
	// Two samples 20ms apart cannot both see a new 150-second block.
	r.ObservationWindow = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	health, _ := r.Doctor(ctx, slow, s.record)
	if health.ObservationWindow != "6m15s" {
		t.Fatal("observation window not stretched for a slow chain", health.ObservationWindow)
	}
}

func TestChainIsNamedAfterTheDevnet(t *testing.T) {
	p, _, _, _ := setup(t)
	name := strings.TrimPrefix(p.Bootstrap.Compute.Network.Metadata.Name, "devnet-")
	if p.Bootstrap.Compute.Network.Chain.Generation != 1 || p.CoreNetwork != name || p.PlatformChainID != "dash-devnet-"+name {
		t.Fatal("a first-generation chain is not named after the devnet", p.CoreNetwork, p.PlatformChainID)
	}
	if ChainName("devnet-x", 1) != "x" || ChainName("devnet-x", 2) != "x-g2" {
		t.Fatal("a reset chain must get a new name", ChainName("devnet-x", 2))
	}
	rehash := func(q Plan) Plan { q.ID = ""; q.ID = hash(q); return q }
	// Plans made while generation 1 carried its suffix stay valid.
	legacy := p
	legacy.CoreNetwork, legacy.PlatformChainID = name+"-g1", "dash-devnet-"+name+"-g1"
	if err := rehash(legacy).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, core := range []string{name + "-g2", "other", name + "-g1x"} {
		q := p
		q.CoreNetwork, q.PlatformChainID = core, "dash-devnet-"+core
		if rehash(q).Validate() == nil {
			t.Fatal("foreign chain identity accepted", core)
		}
	}
	mismatch := p
	mismatch.PlatformChainID = "dash-devnet-" + name + "-g1"
	if rehash(mismatch).Validate() == nil {
		t.Fatal("Platform chain ID must follow the Core chain")
	}
}
