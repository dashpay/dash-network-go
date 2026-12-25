package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/provision"
	"github.com/dashpay/dash-network-go/internal/rollout"
	"github.com/dashpay/dash-network-go/internal/testutil"
	"github.com/google/go-containerregistry/pkg/name"
)

type upgradeFixture struct {
	plan      Plan
	runner    Runner
	store     *memoryStore
	remote    *fakeRemote
	installed provision.FleetImages
	hook      func(node.Request, *node.Observation) error
}

func upgradeSetup(t *testing.T) *upgradeFixture {
	t.Helper()
	return upgradeSetupFrom(t, setup)
}
func upgradeSetupFrom(t *testing.T, build func(*testing.T) (Plan, Runner, *memoryStore, *fakeRemote)) *upgradeFixture {
	t.Helper()
	p, r, s, f := build(t)
	installed, err := effectiveImages(p, s.record)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &upgradeFixture{plan: p, runner: r, store: s, remote: f, installed: installed}
	// As the host worker refuses to report a service on another image.
	drift := refusal(t, "platform-image-drift")
	f.after = func(q node.Request, o *node.Observation) error {
		if o.Core != nil {
			o.Core.StartedAt = "2026-09-24T10:00:00Z"
		}
		if q.Action == "upgrade-apply" {
			fixture.installed[q.Target.Name] = maps.Clone(q.Upgrade.To)
		}
		if q.Action == "upgrade-stage" || q.Action == "upgrade-apply" {
			b := q.Upgrade.Preserve
			o.Core = &node.Core{ContainerID: b.CoreID, StartedAt: b.CoreStarted, ConfigSHA256: b.CoreConfig, Genesis: b.CoreGenesis}
			if q.Upgrade.Scope != "core" {
				o.Render = &node.Render{Version: "4.2.0-beta.3", Sidecars: sidecarRequests(q.Target.Role), Changes: stagedChanges(q.Upgrade)}
			}
		}
		if o.Platform != nil {
			o.Platform.Protocol = 14
			for _, t := range p.Validators()[:12] {
				o.Platform.Validators = append(o.Platform.Validators, digest("protx"+t.Name))
			}
			o.Platform.Restarts = map[string]int{}
			for _, image := range q.Target.Images {
				if image.Component == "core" || image.Component == "helper" {
					continue
				}
				if fixture.installed[q.Target.Name][image.Component] != image.Pinned {
					return drift
				}
				o.Platform.Containers[image.Component] = digest(q.Target.Name + image.Component + image.Pinned)
				o.Platform.Restarts[image.Component] = 0
			}
		}
		if fixture.hook != nil {
			return fixture.hook(q, o)
		}
		return nil
	}
	if _, err := execute(t, p, r); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// stagedChanges are the services a worker reports for an image-only rollout:
// each whose image changes, in dashmate's start order.
func stagedChanges(u *node.ImageChange) []string {
	var out []string
	for _, service := range provision.PlatformServices {
		for component, name := range componentServices {
			if name == service && u.From[component] != u.To[component] {
				out = append(out, service)
			}
		}
	}
	return out
}

func (f *upgradeFixture) change(t *testing.T, scope, letter string) UpgradePlan {
	t.Helper()
	candidate := f.plan.Bootstrap.Compute.Network
	candidate.Images = maps.Clone(candidate.Images)
	for component, ref := range candidate.Images {
		parsed, err := name.ParseReference(ref)
		if err != nil {
			t.Fatal(err)
		}
		candidate.Images[component] = parsed.Context().Tag("upgrade-" + letter).Name()
	}
	lock := testutil.Lock(t, candidate)
	for i := range lock.Images {
		image := &lock.Images[i]
		ref, _ := name.NewDigest(image.Pinned)
		pin := "sha256:" + strings.Repeat(letter, 64)
		image.Pinned = ref.Context().Digest(pin).Name()
		for j := range image.Platforms {
			image.Platforms[j].Digest = pin
		}
	}
	u, err := BuildUpgrade(f.plan, f.store.record, candidate, lock, scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return u
}
func (f *upgradeFixture) run(t *testing.T, u UpgradePlan) (provision.Record, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return f.runner.Upgrade(ctx, u)
}
func callsFor(f *fakeRemote, action string) int {
	n := 0
	for _, q := range f.calls {
		if q.Action == action {
			n++
		}
	}
	return n
}

func TestUpgradeMissingObservationRetainsSafeFailureReason(t *testing.T) {
	f := upgradeSetup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	observed := f.runner.sample(ctx, f.plan, f.store.record, 0)
	target := f.plan.Validators()[4].Name
	s := observed[target]
	s.platform = nil
	s.problems = []string{"Platform: node platform-status:dapi-unavailable; raw output withheld"}
	observed[target] = s
	_, err := upgradeEvidence(f.plan, f.store.record, observed, "")
	if err == nil || !strings.Contains(err.Error(), target) || !strings.Contains(err.Error(), s.problems[0]) {
		t.Fatalf("missing useful sanitized preflight cause: %v", err)
	}
	// The exact unfinished target is still recoverable; a missing observation
	// on an unrelated node must not receive the same exception.
	if _, err := upgradeEvidence(f.plan, f.store.record, observed, target); err != nil {
		t.Fatal("pending target cannot be reconciled", err)
	}
	if _, err := upgradeEvidence(f.plan, f.store.record, observed, f.plan.Validators()[0].Name); err == nil {
		t.Fatal("unrelated missing target was ignored")
	}
}

func TestUpgradeOneValidatorAtATimeAndRetainedRuntime(t *testing.T) {
	for _, scope := range []string{"platform", "tenderdash"} {
		t.Run(scope, func(t *testing.T) {
			f := upgradeSetup(t)
			u := f.change(t, scope, "b")
			f.remote.calls = nil
			last := ""
			f.hook = func(q node.Request, o *node.Observation) error {
				if q.Action == "upgrade-apply" {
					if last != "" && !f.store.record.Upgrade.Completed[last] {
						t.Error("withdrew another node before previous health gate")
					}
					if f.store.record.Upgrade.CurrentNode != q.Target.Name || f.store.record.Runtime.Images[q.Target.Name]["tenderdash"] != u.To[q.Target.Name]["tenderdash"] {
						t.Error("remote action preceded durable intent")
					}
					last = q.Target.Name
				}
				return nil
			}
			result, err := f.run(t, u)
			if err != nil {
				t.Fatal(err)
			}
			if result.Upgrade.Phase != "complete" || len(result.Upgrade.Completed) != 13 || f.store.owner != "" {
				t.Fatal("incomplete rollout", result.Upgrade)
			}
			// A Platform rollout also stages the wallet, whose helper moves.
			stages := map[string]int{"platform": 14, "tenderdash": 13}[scope]
			if callsFor(f.remote, "upgrade-stage") != stages || callsFor(f.remote, "upgrade-apply") != 13 {
				t.Fatal("lost intended validator")
			}
			for _, q := range f.remote.calls {
				if q.Action != "upgrade-stage" && q.Action != "upgrade-apply" && q.Action != "core-status" && q.Action != "platform-status" {
					t.Fatal("upgrade used lifecycle mutation", q.Action)
				}
				for _, image := range q.Target.Images {
					if image.Component == "core" && image.Pinned != u.From[q.Target.Name]["core"] {
						t.Fatal("Core pin changed")
					}
				}
			}
			for node, images := range result.Runtime.Images {
				for component, pin := range images {
					if component == "core" || (scope == "tenderdash" && component != "tenderdash") {
						if pin != u.From[node][component] {
							t.Fatal("unselected image changed")
						}
					}
				}
			}
			f.hook = nil
			f.remote.calls = nil
			if _, err := f.run(t, u); err != nil {
				t.Fatal("completed replay", err)
			}
			if callsFor(f.remote, "upgrade-apply") != 0 {
				t.Fatal("completed replay mutated")
			}
			// Ordinary restart/recovery must use the recorded new images, not creation pins.
			if _, err := execute(t, f.plan, f.runner); err != nil {
				t.Fatal("upgraded deployment cannot be verified", err)
			}
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
			if _, err := f.runner.Execute(stopCtx, f.plan, true); err != nil {
				t.Fatal("stop after upgrade", err)
			}
			stopCancel()
			f.remote.calls = nil
			if _, err := execute(t, f.plan, f.runner); err != nil {
				t.Fatal("resume after upgrade", err)
			}
			starts := 0
			for _, q := range f.remote.calls {
				if q.Action != "platform-start" {
					continue
				}
				starts++
				for _, image := range q.Target.Images {
					if image.Pinned != u.To[q.Target.Name][image.Component] {
						t.Fatal("resume reverted creation-time image", q.Target.Name, image.Component)
					}
				}
			}
			if starts != 13 {
				t.Fatal("resume lost an upgraded validator", starts)
			}
			next := f.change(t, scope, "c")
			if _, err := f.run(t, next); err != nil {
				t.Fatal("second rollout", err)
			}
			count := callsFor(f.remote, "upgrade-apply")
			if _, err := f.run(t, u); err == nil {
				t.Fatal("old plan accepted after another rollout")
			}
			if callsFor(f.remote, "upgrade-apply") != count {
				t.Fatal("stale plan changed services")
			}
		})
	}
}

func TestUpgradeLostSSHResponseResumesOnlyPendingNodeFirst(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	f.remote.calls = nil
	first := f.plan.Validators()[0].Name
	lost := false
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Action == "upgrade-apply" && !lost {
			lost = true
			return errors.New("accepted remotely; response lost")
		}
		return nil
	}
	result, err := f.run(t, u)
	if err == nil || result.Upgrade.CurrentNode != first || result.Upgrade.Phase != "interrupted" || callsFor(f.remote, "upgrade-apply") != 1 || f.store.owner != "" {
		t.Fatal("lost response not checkpointed", result.Upgrade, err)
	}
	if _, err := execute(t, f.plan, f.runner); err == nil {
		t.Fatal("deployment bypassed unfinished rollout")
	}
	f.hook = nil
	f.remote.calls = nil
	result, err = f.run(t, u)
	if err != nil || result.Upgrade.Phase != "complete" || result.LastError != "" {
		t.Fatal("resume failed", err)
	}
	for _, q := range f.remote.calls {
		if q.Action == "upgrade-apply" {
			if q.Target.Name != first {
				t.Fatal("another node changed before reconciliation")
			}
			break
		}
	}
}

func TestUpgradeAcceptsPreviousProtocolDuringForwardTransition(t *testing.T) {
	f := upgradeSetup(t)
	observed := f.runner.sample(context.Background(), f.plan, f.store.record, 0)
	p := f.plan
	p.InitialProtocolVersion = 15
	if _, err := upgradeEvidence(p, f.store.record, observed, ""); err != nil {
		t.Fatal("PV14 live chain was rejected for PV15 forward plan", err)
	}
}

func TestUpgradeAcceptsNextProtocolAfterBootstrap(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	f.hook = func(q node.Request, o *node.Observation) error {
		if o.Platform != nil {
			o.Platform.Protocol = f.plan.InitialProtocolVersion + 1
		}
		return nil
	}
	if _, err := f.run(t, u); err != nil {
		t.Fatal("forward protocol activation blocked image upgrade", err)
	}
}

func TestUpgradeNeverProceedsPastCoreRestartOrUnhealthyFleet(t *testing.T) {
	for _, failure := range []string{"unreachable", "foreign-member", "protocol", "core-restart"} {
		t.Run(failure, func(t *testing.T) {
			f := upgradeSetup(t)
			u := f.change(t, "platform", "b")
			f.remote.calls = nil
			applied := false
			f.hook = func(q node.Request, o *node.Observation) error {
				if q.Action == "upgrade-apply" {
					applied = true
				}
				if failure == "unreachable" && q.Target.Name == f.plan.Targets[0].Name {
					return errors.New("host unreachable")
				}
				if o.Platform != nil && failure == "foreign-member" {
					o.Platform.Validators[0] = digest("foreign")
				}
				if o.Platform != nil && failure == "protocol" {
					// A forward one-step activation (PV14 -> PV15) is valid;
					// this test represents an unsupported jump.
					o.Platform.Protocol = 16
				}
				if o.Core != nil && failure == "core-restart" && applied {
					o.Core.StartedAt = "2026-09-24T11:00:00Z"
				}
				return nil
			}
			_, err := f.run(t, u)
			if err == nil {
				t.Fatal("failure accepted")
			}
			want := 0
			if failure == "core-restart" {
				want = 1
			}
			if got := callsFor(f.remote, "upgrade-apply"); got != want {
				t.Fatal("unsafe further withdrawals", got, want)
			}
		})
	}
}

func TestUpgradePlanCannotChangeScopeIdentityOrProtocol(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	for _, alter := range []func(*UpgradePlan){
		func(u *UpgradePlan) { u.Scope = "core" },
		func(u *UpgradePlan) { u.Candidate.Metadata.Name = "devnet-foreign" },
		func(u *UpgradePlan) {
			u.To[f.plan.Targets[0].Name]["core"] = "docker.io/dashpay/dashd@sha256:" + strings.Repeat("f", 64)
		},
		func(u *UpgradePlan) { delete(u.From, f.plan.Targets[0].Name) },
	} {
		copy := u
		copy.From = cloneImages(u.From)
		copy.To = cloneImages(u.To)
		alter(&copy)
		copy.ID = ""
		copy.ID = hash(copy)
		if err := copy.Validate(); err == nil {
			t.Fatal("altered plan accepted")
		}
	}
	f.store.owner = "other-runner"
	f.remote.calls = nil
	if _, err := f.run(t, u); err == nil || len(f.remote.calls) != 0 {
		t.Fatal("competing runner reached hosts", err)
	}
}

func TestUpgradeIntentSavedBeforeUnobservedApplyAndStagingFailure(t *testing.T) {
	for _, failure := range []string{"before-apply", "staging"} {
		t.Run(failure, func(t *testing.T) {
			f := upgradeSetup(t)
			u := f.change(t, "platform", "b")
			f.remote.calls = nil
			failed := false
			f.remote.before = func(q node.Request) error {
				action := "upgrade-apply"
				if failure == "staging" {
					action = "upgrade-stage"
				}
				if q.Action == action && !failed {
					failed = true
					return errors.New("connection lost before command reached host")
				}
				return nil
			}
			result, err := f.run(t, u)
			if err == nil {
				t.Fatal("expected interruption")
			}
			if failure == "staging" && callsFor(f.remote, "upgrade-apply") != 0 {
				t.Fatal("staging failure withdrew a service")
			}
			if failure == "before-apply" && result.Upgrade.CurrentNode == "" {
				t.Fatal("unobserved apply lost intent")
			}
			if f.store.owner != "" {
				t.Fatal("claim not released")
			}
			f.remote.before = nil
			if _, err := f.run(t, u); err != nil {
				t.Fatal("cannot reconcile unobserved request", err)
			}
		})
	}
}

func TestUpgradeKeepsTheACMEClientOutOfImageSets(t *testing.T) {
	f := upgradeSetupFrom(t, func(t *testing.T) (Plan, Runner, *memoryStore, *fakeRemote) {
		return setupOptions(t, true, "letsencrypt")
	})
	u := f.change(t, "platform", "b")
	for name, set := range u.To {
		if _, ok := set["acme"]; ok || len(set) != len(u.From[name]) {
			t.Fatal("upgrade image set gained the optional ACME client", name, set)
		}
	}
	if _, err := f.run(t, u); err != nil {
		t.Fatal(err)
	}
}

func TestCoreUpgradeReplacesOnlyCoreOnEveryNodeMiningNodeLast(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "core", "b")
	for _, x := range f.plan.Targets {
		for component, pin := range u.From[x.Name] {
			if component == "core" && pin == u.To[x.Name]["core"] {
				t.Fatal("Core not changed on", x.Name)
			}
			if component != "core" && pin != u.To[x.Name][component] {
				t.Fatal("Core upgrade changed", component, "on", x.Name)
			}
		}
	}
	result, err := f.run(t, u)
	if err != nil {
		t.Fatal(err)
	}
	if result.Upgrade.Phase != "complete" || result.Upgrade.Scope != "core" || len(result.Upgrade.Completed) != len(f.plan.Targets) {
		t.Fatal("Core upgrade incomplete", result.Upgrade.Phase, result.Upgrade.Scope, len(result.Upgrade.Completed))
	}
	var order []string
	for _, q := range f.remote.calls {
		if q.Action == "upgrade-apply" {
			if q.Upgrade.Scope != "core" {
				t.Fatal("apply request lacks the Core scope")
			}
			order = append(order, q.Target.Name)
		}
	}
	if len(order) != len(f.plan.Targets) || order[len(order)-1] != f.plan.Miner().Name || !strings.HasPrefix(order[0], "validators-") {
		t.Fatal("unexpected Core upgrade order", order)
	}
	for _, x := range f.plan.Targets {
		if result.Runtime.Images[x.Name]["core"] != u.To[x.Name]["core"] {
			t.Fatal("runtime Core not recorded", x.Name)
		}
	}
	// A later Platform upgrade starts from the upgraded Core and keeps it.
	f.store.record = result
	next := f.change(t, "platform", "c")
	for _, x := range f.plan.Targets {
		if next.To[x.Name]["core"] != u.To[x.Name]["core"] {
			t.Fatal("Platform upgrade after a Core upgrade changed Core", x.Name)
		}
	}
	if _, err := f.run(t, next); err != nil {
		t.Fatal(err)
	}
}

func TestCoreUpgradeRefusesChangedConfiguration(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "core", "b")
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Action == "upgrade-apply" {
			o.Core.ConfigSHA256 = digest("rewritten")
		}
		return nil
	}
	if _, err := f.run(t, u); err == nil || !strings.Contains(err.Error(), "configuration/genesis") {
		t.Fatal("Core upgrade accepted a changed configuration", err)
	}
}

func TestCoreUpgradeKeepsCoreRepository(t *testing.T) {
	f := upgradeSetup(t)
	candidate := f.plan.Bootstrap.Compute.Network
	candidate.Images = maps.Clone(candidate.Images)
	candidate.Images["core"] = "docker.io/dashpay/dashd-develop:upgrade-b"
	lock := testutil.Lock(t, candidate)
	if _, err := BuildUpgrade(f.plan, f.store.record, candidate, lock, "core", time.Now()); err == nil || !strings.Contains(err.Error(), "repository") {
		t.Fatal("Core repository change accepted", err)
	}
}

func TestCoreUpgradeResumesWhileTheCurrentNodeIsMidReplacement(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "core", "b")
	first := ""
	busy, drift := refusal(t, "upgrade-host-busy"), refusal(t, "core-image-drift")
	f.remote.before = func(q node.Request) error {
		if q.Action == "upgrade-apply" && first == "" {
			first = q.Target.Name
			return busy
		}
		// Until its apply resumes, the interrupted node's Core answers on
		// neither image (stopped mid-replacement).
		if q.Action == "core-status" && q.Target.Name == first && callsFor(f.remote, "upgrade-apply") < 2 {
			return drift
		}
		return nil
	}
	if _, err := f.run(t, u); err == nil {
		t.Fatal("expected the first apply to fail")
	}
	result, err := f.run(t, u)
	if err != nil {
		t.Fatal("resume blocked by the mid-replacement node:", err)
	}
	if result.Upgrade.Phase != "complete" {
		t.Fatal("resumed Core upgrade incomplete", result.Upgrade.Phase)
	}
}

func TestCoreUpgradePausesMiningAroundEachValidatorAtAQuietHeight(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "core", "b")
	if _, err := f.run(t, u); err != nil {
		t.Fatal(err)
	}
	var seq []string
	started := false
	for _, q := range f.remote.calls {
		started = started || q.Action == "upgrade-stage"
		if !started {
			continue // the original deployment's own mining start
		}
		switch q.Action {
		case "mine-pause", "mine-start":
			seq = append(seq, q.Action)
		case "upgrade-apply":
			seq = append(seq, q.Action+":"+q.Target.Role)
		}
	}
	// Every validator's apply is bracketed by a pause and a resume; the
	// wallet/mining node (last) needs no network-wide pause.
	want := []string{}
	for range f.plan.Validators() {
		want = append(want, "mine-pause", "upgrade-apply:validator", "mine-start")
	}
	want = append(want, "upgrade-apply:wallet")
	// A pause that lands past the quiet window resumes and retries: drop
	// those pairs, which bracket no replacement.
	joined := strings.Join(seq, ",")
	for strings.Contains(joined, "mine-pause,mine-start,") {
		joined = strings.Replace(joined, "mine-pause,mine-start,", "", 1)
	}
	if joined != strings.Join(want, ",") {
		t.Fatal("mining not paused around validator Core replacements:", seq)
	}
	for _, q := range f.remote.calls {
		if q.Action == "mine-start" && q.PayoutAddress == "" {
			t.Fatal("mining resumed without the payout address")
		}
	}
}

func TestUpgradeAcceptsAPlatformQuorumAboveTheMinimum(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "core", "b")
	f.hook = func(q node.Request, o *node.Observation) error {
		if o.Platform != nil {
			o.Platform.Validators = o.Platform.Validators[:11] // one member missed a DKG
		}
		return nil
	}
	if _, err := f.run(t, u); err != nil {
		t.Fatal("an 11-member Platform quorum stopped the upgrade:", err)
	}
}

func TestCoreUpgradeRefusesFleetsWithLargerQuorumTypes(t *testing.T) {
	f := upgradeSetup(t)
	big := f.plan
	big.Targets = nil
	for i := range coreScopeValidatorLimit {
		v := f.plan.Validators()[0]
		v.Name = fmt.Sprintf("validators-%03d", i+1)
		big.Targets = append(big.Targets, v)
	}
	candidate := f.plan.Bootstrap.Compute.Network
	if _, err := upgradeTargets(big, candidate, testutil.Lock(t, candidate), nil, "core"); err == nil || !strings.Contains(err.Error(), "under 40 validators") {
		t.Fatal("core scope accepted for a fleet that forms llmq_50_60 and larger", err)
	}
}

// An upgrade the preceding binary planned or began is carried on by this one:
// its plan, and the mining control a rollout binds, still validate.
func TestPrecedingUpgradeRecipeCompatibility(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	u.RecipeSHA256 = "52551fab46fa5d8236bca5353521f50e125e2701b2e9a8537ceb4e737fd176aa"
	u.ID = ""
	u.ID = hash(u)
	if err := u.Validate(); err != nil {
		t.Fatal(err)
	}
	altered := u
	altered.ID = strings.Repeat("0", 64)
	if altered.Validate() == nil {
		t.Fatal("altered plan hash accepted")
	}
	// The recipe before the preceding one, and any other, are not admitted.
	for _, digest := range []string{"bcbaecaeaa1d1e0f75c4b0c36a734ae82e35e8cdc1ea465ec293dbf33debafc8", "9f6cbce372d616d10150ecb06f7c255824eeef96e9639d55e3bef31446bdc380", "5c7633f35e7513437901246e8a852ed150c254340026496af9f10f654dc69794", "2244f28e6ae19aec2c88afec6decf657db6bf0fd66adafc7edd12b46f6a46dc5", strings.Repeat("0", 64)} {
		u.RecipeSHA256 = digest
		u.ID = ""
		u.ID = hash(u)
		if u.Validate() == nil {
			t.Fatal("unknown recipe accepted")
		}
	}
	core := f.change(t, "core", "b")
	core.RecipeSHA256 = "52551fab46fa5d8236bca5353521f50e125e2701b2e9a8537ceb4e737fd176aa"
	if err := core.WithRollout(rollout.Options{Concurrency: 2}); err != nil {
		t.Fatal(err)
	}
	if core.Rollout.MiningRecipe != node.MiningDigest() {
		t.Fatal("a new rollout binds this binary's mining control")
	}
	core.Rollout.MiningRecipe = "94927a5b77b53b00b8945c6855eac96e66fdd98a3b997b5c9c01be9d8b83670d"
	core.ID = ""
	core.ID = hash(core)
	if err := core.Validate(); err != nil {
		t.Fatal("rollout of the preceding binary refused: ", err)
	}
	core.Rollout.MiningRecipe = strings.Repeat("0", 64)
	core.ID = ""
	core.ID = hash(core)
	if core.Validate() == nil {
		t.Fatal("unknown mining control recipe accepted")
	}
}

// hostMarkers refuses an upgrade the way a validator host does: a different
// operation is accepted only when it follows the one the host last applied.
func hostMarkers(f *upgradeFixture) map[string]string {
	markers := map[string]string{}
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Upgrade == nil || q.Target.Role != "validator" || markers[q.Target.Name] == q.Upgrade.ID {
			return nil
		}
		if markers[q.Target.Name] != q.Upgrade.PreviousID {
			return errors.New("node upgrade-previous-operation: exit status 1")
		}
		if q.Action == "upgrade-apply" {
			markers[q.Target.Name] = q.Upgrade.ID
		}
		return nil
	}
	return markers
}

func TestInterruptedUpgradeWithoutProgressIsSupersededFromTheLastAppliedUpgrade(t *testing.T) {
	f := upgradeSetup(t)
	markers := hostMarkers(f)
	applied := f.change(t, "platform", "b")
	if _, err := f.run(t, applied); err != nil {
		t.Fatal(err)
	}
	stalled := f.change(t, "platform", "c")
	accept := f.hook
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Action == "upgrade-stage" {
			return errors.New("registry unavailable")
		}
		return accept(q, o)
	}
	if _, err := f.run(t, stalled); err == nil || !recoverableInterruptedUpgrade(f.store.record) {
		t.Fatal("zero-progress interruption not constructed", err)
	}
	f.hook = accept
	// The stalled upgrade reached no host: every marker still names the one
	// before it, and so must its successor.
	next := f.change(t, "platform", "d")
	if next.PreviousID != applied.ID {
		t.Fatal("successor chained to an upgrade no host has seen")
	}
	result, err := f.run(t, next)
	if err != nil || result.Upgrade.Phase != "complete" {
		t.Fatal(err)
	}
	for _, v := range f.plan.Validators() {
		if markers[v.Name] != next.ID {
			t.Fatal("validator not upgraded", v.Name)
		}
	}
	// The stalled plan no longer follows the fleet and stays refused.
	if _, err = f.run(t, stalled); err == nil {
		t.Fatal("superseded plan accepted")
	}
}

func TestInterruptedUpgradeIsSupersededOnlyWithoutProgressOrHeldMining(t *testing.T) {
	f := upgradeSetup(t)
	u := f.change(t, "platform", "b")
	f.hook = func(q node.Request, o *node.Observation) error {
		if q.Action == "upgrade-stage" {
			return errors.New("registry unavailable")
		}
		return nil
	}
	if _, err := f.run(t, u); err == nil || !recoverableInterruptedUpgrade(f.store.record) {
		t.Fatal("zero-progress interruption not constructed", err)
	}
	first := f.plan.Validators()[0].Name
	for name, change := range map[string]func(*provision.UpgradeProgress){
		"current node":  func(p *provision.UpgradeProgress) { p.CurrentNode = first },
		"pending batch": func(p *provision.UpgradeProgress) { p.PendingNodes = []string{first} },
		"completed":     func(p *provision.UpgradeProgress) { p.Completed = map[string]bool{first: true} },
		"pausing":       func(p *provision.UpgradeProgress) { p.MiningPhase = "pausing" },
		"paused":        func(p *provision.UpgradeProgress) { p.MiningPhase = "paused" },
		"resuming":      func(p *provision.UpgradeProgress) { p.MiningPhase = "resuming" },
		"running":       func(p *provision.UpgradeProgress) { p.Phase = "applying" },
	} {
		record := f.store.record
		progress := *record.Upgrade
		change(&progress)
		record.Upgrade = &progress
		if recoverableInterruptedUpgrade(record) {
			t.Fatal("superseding would abandon", name)
		}
	}
}
