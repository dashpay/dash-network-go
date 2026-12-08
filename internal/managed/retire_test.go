package managed

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/rollout"
)

// The recipe this one admits plans of (recipeAccepted).
const precedingRecipe = "9f4fe55976eb49a4bea5ab49968625c1547304c189a8d01522961bfa228e7a9d"

func retireCalls(b *backend) (calls []Request, firstRetire, lastApply int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	firstRetire, lastApply = -1, -1
	for i, q := range b.calls {
		switch q.Action {
		case "retire":
			calls = append(calls, q)
			if firstRetire < 0 {
				firstRetire = i
			}
		case "apply":
			lastApply = i
		}
	}
	return
}

func progress(r *Runner) func() []string {
	var mu sync.Mutex
	var lines []string
	r.Progress = func(line string) { mu.Lock(); lines = append(lines, line); mu.Unlock() }
	return func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(lines) }
}

// A completed upgrade has every host it replaced something on retire the
// images of earlier upgrades: once, after the last replacement, with the plan
// the host completed, and only once the journal says the operation is complete.
func TestCompletedUpgradeRetiresSupersededImages(t *testing.T) {
	for _, rolling := range []bool{false, true} {
		s, r, m, b := setup(t)
		enroll(t, s, r)
		lines := progress(&r)
		p, e := Build(s, "upgrade", "tenderdash", "", pins(s, "tenderdash", "b"), time.Now())
		if e != nil {
			t.Fatal(e)
		}
		if rolling {
			if e = p.WithRollout(rollout.Options{Concurrency: 3}); e != nil {
				t.Fatal(e)
			}
		}
		incomplete := ""
		b.after = func(q Request) error {
			if q.Action == "retire" && m.r.Phase != "complete" {
				incomplete = m.r.Phase
			}
			return nil
		}
		ctx, c := deadline()
		record, e := r.Execute(ctx, p)
		c()
		if e != nil || record.Phase != "complete" {
			t.Fatal("upgrade did not complete:", e, record.Phase)
		}
		calls, firstRetire, lastApply := retireCalls(b)
		if len(calls) != len(s.Fleet.Targets) || firstRetire < lastApply || incomplete != "" {
			t.Fatalf("rolling=%v: %d retire calls for %d targets, first at %d, last apply at %d, journal phase at a retire %q", rolling, len(calls), len(s.Fleet.Targets), firstRetire, lastApply, incomplete)
		}
		seen := map[string]bool{}
		for _, q := range calls {
			if seen[q.Target.Name] || q.OperationID != p.ID || q.Operation != "upgrade" || q.Expected != nil || !reflect.DeepEqual(q.Pins, p.Images[q.Target.Name]) {
				t.Fatalf("rolling=%v: retire request is not the completed plan's: %+v", rolling, q)
			}
			seen[q.Target.Name] = true
		}
		if !slices.Contains(lines(), "managed images validator-07: 2 removed, 1 left, about 3 MB freed") {
			t.Fatalf("rolling=%v: what a host removed is not reported: %q", rolling, lines())
		}
		// The same plan again finds the operation complete and removes nothing more.
		ctx, c = deadline()
		_, e = r.Execute(ctx, p)
		c()
		if again, _, _ := retireCalls(b); e != nil || len(again) != len(calls) {
			t.Fatal("a completed operation retired again:", e, len(again))
		}
	}
}

// A host that refuses has removed nothing, and its line says its images were
// left in place. One that could not be reached or did not answer may have
// started: its line says only that nothing was confirmed. The upgrade is
// complete either way.
func TestRetireFailureLeavesTheUpgradeComplete(t *testing.T) {
	s, r, m, b := setup(t)
	enroll(t, s, r)
	lines := progress(&r)
	p, e := Build(s, "upgrade", "tenderdash", "", pins(s, "tenderdash", "b"), time.Now())
	if e != nil {
		t.Fatal(e)
	}
	b.after = func(q Request) error {
		if q.Action != "retire" {
			return nil
		}
		switch q.Target.Name {
		case "validator-03":
			return &workerError{code: "host-busy", cause: errors.New("exit status 1")}
		case "validator-11":
			return errors.New("connection lost")
		}
		return nil
	}
	ctx, c := deadline()
	defer c()
	record, e := r.Execute(ctx, p)
	if e != nil || record.Phase != "complete" || m.r.Phase != "complete" || m.r.LastError != "" {
		t.Fatal("a host that kept its images failed the upgrade:", e, record.Phase, m.r.LastError)
	}
	var refused, unconfirmed, removed int
	for _, line := range lines() {
		switch {
		case strings.HasPrefix(line, "managed images validator-03: left in place: ") && strings.Contains(line, "host-busy"):
			refused++
		case strings.HasPrefix(line, "managed images validator-11: not confirmed: "):
			unconfirmed++
		case strings.HasPrefix(line, "managed images ") && strings.Contains(line, " removed, "):
			removed++
		}
	}
	if refused != 1 || unconfirmed != 1 || removed != len(s.Fleet.Targets)-2 {
		t.Fatalf("%d refusals, %d unconfirmed and %d removals reported: %q", refused, unconfirmed, removed, lines())
	}
}

// One host that never answers costs its own two minutes, not the other hosts'
// turn: each call has a deadline of its own inside the window for all of them.
func TestRetireBoundsEachHostOnItsOwn(t *testing.T) {
	s, r, _, _ := setup(t)
	p, e := Build(s, "upgrade", "tenderdash", "", pins(s, "tenderdash", "b"), time.Now())
	if e != nil {
		t.Fatal(e)
	}
	var mu sync.Mutex
	var left []time.Duration
	r.Remote = backendFunc(func(ctx context.Context, q Request) (Observation, error) {
		at, ok := ctx.Deadline()
		if !ok {
			t.Error("a retire call without a deadline")
		}
		mu.Lock()
		left = append(left, time.Until(at))
		mu.Unlock()
		return Observation{InstanceID: q.Target.InstanceID, Retired: &Retired{}}, nil
	})
	ctx, c := context.WithTimeout(context.Background(), time.Hour)
	defer c()
	r.retire(ctx, p)
	if len(left) != len(s.Fleet.Targets) {
		t.Fatal("not every host was asked:", len(left))
	}
	for _, d := range left {
		if d > retireTimeout || d < retireTimeout-time.Minute {
			t.Fatal("a host's deadline is not its own two minutes:", d)
		}
	}
}

type backendFunc func(context.Context, Request) (Observation, error)

func (f backendFunc) Call(ctx context.Context, q Request) (Observation, error) { return f(ctx, q) }

// Nothing is retired behind a deployment (it replaces no image) or behind a
// plan reviewed under the preceding recipe (it was reviewed as removing nothing).
func TestRetireOnlyBehindAnUpgradeOfThisRecipe(t *testing.T) {
	s, r, _, b := setup(t)
	enroll(t, s, r)
	deploy, e := Build(s, "deploy", "platform", "", pins(s, "platform", "a"), time.Now())
	if e != nil {
		t.Fatal(e)
	}
	ctx, c := deadline()
	record, e := r.Execute(ctx, deploy)
	c()
	if calls, _, _ := retireCalls(b); e != nil || record.Phase != "complete" || len(calls) != 0 {
		t.Fatal("a deployment retired images:", e, record.Phase, len(calls))
	}

	s, r, _, b = setup(t)
	enroll(t, s, r)
	p, e := Build(s, "upgrade", "tenderdash", "", pins(s, "tenderdash", "b"), time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if !recipeAccepted(precedingRecipe) {
		t.Fatal("the preceding recipe's plans are no longer admitted: with the admission gone, this part of the test goes too")
	}
	p.Recipe, p.ID = precedingRecipe, ""
	p.ID = hash(p)
	ctx, c = deadline()
	record, e = r.Execute(ctx, p)
	c()
	if calls, _, _ := retireCalls(b); e != nil || record.Phase != "complete" || len(calls) != 0 {
		t.Fatal("a plan of the preceding recipe retired images:", e, record.Phase, len(calls))
	}
}

// The transport refuses a retire request that is not behind a reviewed upgrade
// naming its images, before anything is sent to a host.
func TestRemoteRefusesRetireWithoutACompletedUpgradesProof(t *testing.T) {
	s, _, _, _ := setup(t)
	target := s.Fleet.Targets[0]
	valid := request(s.Fleet, target, "retire")
	valid.Operation, valid.OperationID = "upgrade", strings.Repeat("a", 64)
	valid.Pins = map[string]string{"tenderdash": "docker.io/dashpay/tenderdash@sha256:" + strings.Repeat("b", 64)}
	sent := 0
	remote := Remote{SSH: sshFunc(func(_, _ string) ([]byte, error) {
		sent++
		return json.Marshal(Observation{InstanceID: target.InstanceID, Retired: &Retired{}})
	})}
	ctx, c := deadline()
	defer c()
	for name, change := range map[string]func(*Request){
		"a deployment":         func(q *Request) { q.Operation = "deploy" },
		"no operation":         func(q *Request) { q.OperationID = "" },
		"no images":            func(q *Request) { q.Pins = nil },
		"an unknown component": func(q *Request) { q.Pins = map[string]string{"other": q.Pins["tenderdash"]} },
		"an unpinned image":    func(q *Request) { q.Pins = map[string]string{"tenderdash": "dashpay/tenderdash:latest"} },
		"a mining policy":      func(q *Request) { q.Migration = &Migration{} },
	} {
		q := clone(valid)
		change(&q)
		if _, e := remote.Call(ctx, q); e == nil || sent != 0 {
			t.Fatalf("retire with %s was sent to the host (%d sent): %v", name, sent, e)
		}
	}
	if _, e := remote.Call(ctx, valid); sent != 1 {
		t.Fatal("a retire behind a reviewed upgrade was not sent:", e)
	}
}
