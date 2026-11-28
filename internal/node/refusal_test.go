package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/transport"
)

// testdata/refusals.json holds what the workers print when they refuse;
// testdata/test_refusals.py proves every line against a worker's own main().
// Here the same lines go through Call, as an SSH session that exited 1.
func TestCallNamesTheStageAndReasonOfAWorkerRefusal(t *testing.T) {
	raw, err := os.ReadFile("testdata/refusals.json")
	if err != nil {
		t.Fatal(err)
	}
	var printed map[string]string
	if err = json.Unmarshal(raw, &printed); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"host-busy":            {"preflight", "host-busy"},
		"upgrade-host-busy":    {"preflight", "host-busy"},
		"mining-host-busy":     {"preflight", "host-busy"},
		"mining-never-paused":  {"preflight", "mining-owner-or-drift"},
		"core-image-drift":     {"core-status", "running-image-drift"},
		"platform-image-drift": {"platform-status", "running-image-drift"},
		"core-stopped":         {"core-status", "core-not-running"},
		"platform-stopped":     {"platform-status", "platform-not-running"},
	}
	if len(printed) != len(want) {
		t.Fatal("recorded refusals and expectations differ", len(printed), len(want))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	q := Request{Target: target(), Action: "inspect", Context: Context{PlanID: strings.Repeat("a", 64)}}
	exit := errors.New("remote command exited 1")
	for name, parts := range want {
		r := Remote{SSH: fakeSSH{inspect: func(transport.Endpoint, string, string) ([]byte, error) {
			return []byte(printed[name] + "\n"), exit
		}}}
		_, err := r.Call(ctx, q)
		var refusal *Refusal
		if !errors.As(err, &refusal) || refusal.Stage != parts[0] || refusal.Reason != parts[1] {
			t.Fatal(name, err)
		}
		// The text journals and logs carry is unchanged, and the transport's
		// own error stays reachable.
		if err.Error() != "node "+parts[0]+":"+parts[1]+": remote command exited 1" || !errors.Is(err, exit) {
			t.Fatal(name, err)
		}
		if RefusalReason(fmt.Errorf("core-status validator-1: %w", err)) != parts[1] {
			t.Fatal("reason lost when a caller adds context", name)
		}
	}
	// A reason that itself holds a colon keeps it; only the stage is cut off.
	if RefusalReason(refused("registration-submit:rpc-protx:-5", exit)) != "rpc-protx:-5" {
		t.Fatal("reason truncated")
	}
	// Text that merely reads like a refusal is not one.
	if RefusalReason(errors.New("node preflight:host-busy: exit status 1")) != "" || RefusalReason(nil) != "" {
		t.Fatal("refusal inferred from text")
	}
}
