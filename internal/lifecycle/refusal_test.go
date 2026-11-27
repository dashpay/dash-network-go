package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/rollout"
	"github.com/dashpay/dash-network-go/internal/transport"
)

type printingHost string

func (p printingHost) Run(context.Context, transport.Endpoint, string, string) ([]byte, error) {
	return []byte(string(p) + "\n"), errors.New("remote command exited 1")
}

// refusal is the error node.Remote.Call returns for what a real worker prints
// in the named case of internal/node/testdata/refusals.json. That directory's
// test_refusals.py proves each line against the worker's own main(), so a fake
// host built from these cannot refuse in words no host uses. Call it on the
// test's own goroutine, before any hook.
func refusal(t testing.TB, name string) error {
	t.Helper()
	raw, err := os.ReadFile("../node/testdata/refusals.json")
	if err != nil {
		t.Fatal(err)
	}
	var printed map[string]string
	if err = json.Unmarshal(raw, &printed); err != nil || printed[name] == "" {
		t.Fatal("no recorded worker refusal", name, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	target := node.Target{Name: "validator-1", Role: "validator", Architecture: "arm64", InstanceID: "i-12345678", SSHAddress: "10.0.0.2", PeerAddress: "10.0.0.2"}
	_, err = node.Remote{SSH: printingHost(printed[name])}.Call(ctx, node.Request{Target: target, Action: "inspect", Context: node.Context{PlanID: strings.Repeat("a", 64)}})
	if node.RefusalReason(err) == "" {
		t.Fatal("recorded line is not a worker refusal", name, err)
	}
	return err
}

func TestRunnerRecognisesRefusalsAsTheWorkersPrintThem(t *testing.T) {
	var s samples
	s.failed("Core", refusal(t, "core-image-drift"))
	if !untouched(s) {
		t.Fatal("a node still on its previous Core image is not recognised")
	}
	s.failed("Platform", refusal(t, "platform-image-drift"))
	if !untouched(s) {
		t.Fatal("a node still on its previous Platform images is not recognised")
	}
	// Any other problem beside it means the node is not simply serving.
	s.failed("Platform", errors.New("connection reset"))
	if untouched(s) || untouched(samples{}) || untouched(samples{problems: []string{"observation deadline"}}) {
		t.Fatal("an unreachable or unobserved node passes for an untouched one")
	}
	for _, name := range []string{"host-busy", "upgrade-host-busy", "mining-host-busy"} {
		if !hostBusy(fmt.Errorf("rollout-mining-status wallet-1: %w", refusal(t, name))) {
			t.Fatal("busy host not recognised:", name)
		}
	}
	// The matchers this replaces compared text, without the stage every worker prints.
	if hostBusy(refusal(t, "core-image-drift")) || hostBusy(errors.New("node host-busy: exit status 1")) || hostBusy(nil) {
		t.Fatal("refusal for another reason, or mere text, taken for a busy host")
	}
}

func TestNativeJournaledPauseThatNeverReachedTheHostIsCleared(t *testing.T) {
	never := refusal(t, "mining-never-paused")
	for _, journaled := range []string{"pausing", "paused"} {
		f := upgradeSetup(t)
		u := f.change(t, "core", "b")
		if e := u.WithRollout(rollout.Options{Concurrency: 2, PauseMining: true}); e != nil {
			t.Fatal(e)
		}
		paused, lost, resumes := false, true, 0
		f.hook = func(q node.Request, o *node.Observation) error {
			if q.Action == "rollout-mining-resume" {
				if lost {
					return errors.New("connection lost")
				}
				// The host holds no lease of this operation.
				resumes++
				return never
			}
			leased(u, &paused, q, o)
			if o.Core != nil && q.Action == "core-status" && q.Target.Name == f.plan.Miner().Name {
				if phase := f.store.record.Upgrade; phase != nil && (phase.MiningPhase == "pausing" || paused) {
					o.Core.Height, o.Core.Headers = 517, 517
				}
			}
			return nil
		}
		// Every validator is done and only the miner remains when the
		// controller is lost. The journal is then put where a controller that
		// died right after journaling its pause, before the host heard of it,
		// leaves it; or, for comparison, at a pause the host had confirmed.
		if _, e := f.run(t, u); e == nil || f.store.record.Upgrade.Completed[f.plan.Miner().Name] {
			t.Fatal("interruption not constructed", e)
		}
		f.store.record.Upgrade.MiningPhase = journaled
		paused, lost = false, false
		result, e := f.run(t, u)
		if journaled == "pausing" {
			if e != nil || result.Upgrade.Phase != "complete" || result.Upgrade.MiningPhase != "resumed" || resumes != 1 {
				t.Fatal(e, result.Upgrade.MiningPhase, resumes)
			}
		} else if node.RefusalReason(e) != "mining-owner-or-drift" {
			// Only a pause that was never confirmed may be written off.
			t.Fatal("a confirmed pause the host no longer knows was written off", e)
		}
	}
}
