package node

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/bootstrap"
	"github.com/dashpay/dash-network-go/internal/transport"
)

type fakeSSH struct {
	inspect func(transport.Endpoint, string, string) ([]byte, error)
}

func (f fakeSSH) Run(_ context.Context, e transport.Endpoint, c, s string) ([]byte, error) {
	return f.inspect(e, c, s)
}
func target() Target {
	return Target{Name: "validator-1", Role: "validator", Architecture: "arm64", InstanceID: "i-12345678", SSHAddress: "10.0.0.2", PeerAddress: "10.0.0.2"}
}

func TestObservationEntryPointCannotExecuteMutation(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python worker contract runs in CI")
	}
	v := target()
	v.Images = []bootstrap.Image{}
	q := Request{Target: v, Action: "core-start", Context: Context{PlanID: strings.Repeat("a", 64), ComputePlanID: strings.Repeat("b", 64), Ports: DefaultPorts}}
	input, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(python, "-c", workerScript("platform-status"))
	command.Stdin = strings.NewReader(string(input))
	out, err := command.Output()
	if err == nil || !strings.Contains(string(out), "preflight:observation-only") {
		t.Fatal("observation adapter reached the original mutable entry point", string(out), err)
	}
	if workerScript("core-start") != recipe {
		t.Fatal("mutation recipe was altered by observation dispatch")
	}
}
func TestPrivateIdentityOnlyOnStdin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	q := Request{Target: target(), Action: "identity", Context: Context{PlanID: strings.Repeat("a", 64)}}
	r := Remote{Access: bootstrap.Access{User: "ubuntu", Port: 22}, Account: "123456789012", Region: "us-east-1", SSH: fakeSSH{inspect: func(e transport.Endpoint, command, stdin string) ([]byte, error) {
		var got Request
		if err := json.Unmarshal([]byte(stdin), &got); err != nil {
			t.Fatal(err)
		}
		raw, err := base64.StdEncoding.DecodeString(got.NodePrivateKey)
		if err != nil || len(raw) != ed25519.PrivateKeySize {
			t.Fatal("invalid node key")
		}
		if !strings.HasPrefix(command, "sudo -n -- ") || strings.Contains(command, got.NodePrivateKey) || strings.Contains(command, got.TLSPrivateKey) {
			t.Fatal("private material in command")
		}
		if e.HostAlias != "i-12345678.us-east-1.123456789012.dashnet" {
			t.Fatal("lost instance host trust")
		}
		certBlock, _ := pem.Decode([]byte(got.TLSCertificate))
		cert, err := x509.ParseCertificate(certBlock.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if err = cert.VerifyHostname("127.0.0.1"); err != nil {
			t.Fatal(err)
		}
		if err = cert.VerifyHostname("10.0.0.2"); err != nil {
			t.Fatal(err)
		}
		pk, _ := pem.Decode([]byte(got.TLSPrivateKey))
		if _, err = x509.ParsePKCS8PrivateKey(pk.Bytes); err != nil {
			t.Fatal(err)
		}
		id := sha256.Sum256(raw[32:])
		return json.Marshal(Observation{InstanceID: q.Target.InstanceID, PlanID: q.Context.PlanID, Action: q.Action, PlatformNodeID: hex.EncodeToString(id[:20])})
	}}}
	if _, err := r.Call(ctx, q); err != nil {
		t.Fatal(err)
	}
}
func TestRemoteRejectsIdentityMismatchAndRawErrorOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	q := Request{Target: target(), Action: "inspect", Context: Context{PlanID: strings.Repeat("a", 64)}}
	for _, raw := range []string{`{"privateKey":"DO-NOT-PRINT"}`, `{"instanceId":"i-99999999","planId":"wrong","action":"inspect"}`, `{"error":"DO-NOT-PRINT-secret"}`, `{} {}`} {
		r := Remote{SSH: fakeSSH{inspect: func(transport.Endpoint, string, string) ([]byte, error) { return []byte(raw), nil }}}
		_, err := r.Call(ctx, q)
		if err == nil || strings.Contains(err.Error(), "DO-NOT-PRINT") {
			t.Fatal("raw remote output escaped", err)
		}
	}
	r := Remote{SSH: fakeSSH{inspect: func(transport.Endpoint, string, string) ([]byte, error) {
		return []byte(`{"error":"registration-submit:rpc-protx:-5"}`), errors.New("SSH exit 1")
	}}}
	_, err := r.Call(ctx, q)
	if err == nil || !strings.Contains(err.Error(), "registration-submit") {
		t.Fatal("sanitized stage lost")
	}
	for _, ip := range []string{"127.0.0.1", "169.254.169.254", "0.0.0.0", "::1"} {
		v := target()
		v.SSHAddress = ip
		if v.Validate() == nil {
			t.Fatal("unsafe address accepted", net.ParseIP(ip))
		}
	}
}

func TestUpgradeEntryPointCannotExecuteLifecycleMutation(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python contract runs in CI")
	}
	v := target()
	v.Images = []bootstrap.Image{}
	q := Request{Target: v, Action: "stop", Context: Context{PlanID: strings.Repeat("a", 64), ComputePlanID: strings.Repeat("b", 64), Ports: DefaultPorts}}
	input, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(python, "-c", workerScript("upgrade-apply"))
	command.Stdin = strings.NewReader(string(input))
	out, err := command.Output()
	if err == nil || !strings.Contains(string(out), "preflight:upgrade-action-refused") {
		t.Fatal("upgrade adapter reached arbitrary lifecycle entry point", string(out), err)
	}
}

// The admissions name the exact recipes they were reviewed for. A change to
// any recipe fails here first: decide again what the new one may operate, and
// write down what it differs by, before any existing plan is refused or admitted.
func TestPrecedingRecipesAreAdmittedUnderExactlyTheseRecipes(t *testing.T) {
	unknown := strings.Repeat("0", 64)
	if RecipeDigest() != "771c32b4e777ef525d0e6effbdc5aa1ce648f1e8cc2b027f8d378f9b6e749f79" ||
		UpgradeDigest() != "3cd7c98bfcd83f17b8af4789e26ce5c1123a99737567aa7049967df0f203872e" ||
		MiningDigest() != "a37f4c7a1521a3d6fb13e76226663a56a8846d55edd18291dfd821b5ca4e53a9" {
		t.Fatal("a node recipe changed: review RecipeCompatible, UpgradeRecipeCompatible and MiningRecipeCompatible", RecipeDigest(), UpgradeDigest(), MiningDigest())
	}
	for _, digest := range []string{RecipeDigest(), "79f69fec33bfe3908997cd6352caddc10e28475f8522e9115e511a88c9d76a01", "5a1cbdb8e33f2b0e246b520b778ea141d15557ec0eecdc2d2c845f552d31160b", "dc1a2db706bf16f1889af77016c3f8169056f60a3481bef4a0eeae2223351ce4", "ec93dc9fb2e5a105eed96de54aedf2336488839501a2545fba3090c6ad1190e2"} {
		if !RecipeCompatible(digest) {
			t.Fatal("deployment recipe of an existing network refused", digest)
		}
	}
	if !UpgradeRecipeCompatible(UpgradeDigest()) || !UpgradeRecipeCompatible("52551fab46fa5d8236bca5353521f50e125e2701b2e9a8537ceb4e737fd176aa") ||
		!MiningRecipeCompatible(MiningDigest()) || !MiningRecipeCompatible("94927a5b77b53b00b8945c6855eac96e66fdd98a3b997b5c9c01be9d8b83670d") {
		t.Fatal("operation of the preceding binary refused")
	}
	if RecipeCompatible(unknown) || UpgradeRecipeCompatible(unknown) || MiningRecipeCompatible(unknown) ||
		UpgradeRecipeCompatible("bcbaecaeaa1d1e0f75c4b0c36a734ae82e35e8cdc1ea465ec293dbf33debafc8") || MiningRecipeCompatible("ffab6e60b2c1ac34234e9076fc93e7234604635d4ba43cab3c95eadb09a0955b") {
		t.Fatal("unknown recipe admitted")
	}
	// The recipes before the preceding ones are no longer admitted.
	if UpgradeRecipeCompatible("bcbaecaeaa1d1e0f75c4b0c36a734ae82e35e8cdc1ea465ec293dbf33debafc8") || MiningRecipeCompatible("ffab6e60b2c1ac34234e9076fc93e7234604635d4ba43cab3c95eadb09a0955b") {
		t.Fatal("a recipe before the preceding one admitted")
	}
	q := Request{Target: Target{Name: "wallet-1", Role: "wallet"}, Context: Context{MiningNodeName: "wallet-1"},
		MiningControl: &MiningControl{OperationID: strings.Repeat("a", 64), ContainerID: strings.Repeat("b", 64), RecipeSHA256: "94927a5b77b53b00b8945c6855eac96e66fdd98a3b997b5c9c01be9d8b83670d"}}
	if err := q.validateMining(); err != nil {
		t.Fatal("mining control of the preceding binary refused", err)
	}
	q.MiningControl.RecipeSHA256 = unknown
	if q.validateMining() == nil {
		t.Fatal("unknown mining control recipe accepted")
	}
}

func TestRenderObservationIsStrict(t *testing.T) {
	good := &Render{Version: "4.2.0-beta.3", Sidecars: map[string]string{
		"core_tor":                   "osminogin/tor-simple:0.4.9.11@sha256:" + strings.Repeat("a", 64),
		"gateway_rate_limiter_redis": "redis:alpine",
	}, Changes: []string{"drive_abci", "gateway"}, Deferred: []string{"core", "core_tor"}}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	var none *Render
	if err := none.validate(); err != nil {
		t.Fatal("actions without a render", err)
	}
	for _, change := range []func(*Render){
		func(r *Render) { r.Version = "latest" },
		func(r *Render) { r.Sidecars = map[string]string{"quorum_list": "dashpay/quorum-list-server:latest"} },
		func(r *Render) { r.Sidecars = map[string]string{"core_tor": "Not A Reference"} },
		func(r *Render) { r.Changes = []string{"dashmate_helper"} },
	} {
		bad := *good
		change(&bad)
		if bad.validate() == nil {
			t.Fatal("invalid render accepted", bad)
		}
	}
}
