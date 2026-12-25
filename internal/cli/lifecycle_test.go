package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/dashpay/dash-network-go/internal/bootstrap"
	"github.com/dashpay/dash-network-go/internal/cli"
	"github.com/dashpay/dash-network-go/internal/node"
)

func TestLifecycleCLIRequiresCompleteExplicitIntent(t *testing.T) {
	for _, command := range []string{"deployment-plan", "deploy", "doctor", "stop", "upgrade-plan", "upgrade"} {
		if err := cli.Run(context.Background(), []string{command}, &bytes.Buffer{}, &bytes.Buffer{}, "test"); err == nil {
			t.Fatal("accepted incomplete intent", command)
		}
		if err := cli.Run(context.Background(), []string{command, "--help"}, &bytes.Buffer{}, &bytes.Buffer{}, "test"); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"deployment-plan", "--protocol", "0"}, {"deployment-plan", "--protocol", "999"}, {"deploy", "--timeout", "0s"}, {"stop", "unexpected"}} {
		if cli.Run(context.Background(), args, &bytes.Buffer{}, &bytes.Buffer{}, "test") == nil {
			t.Fatal("accepted", args)
		}
	}
}

func TestObservationWindowRejectedBeforeAnyCloudOrHostAccess(t *testing.T) {
	for _, args := range [][]string{
		{"doctor", "--observation-window", "0s"},
		{"deploy", "--observation-window", "-1s"},
		{"doctor", "--observation-window", "2m", "--timeout", "1m"},
	} {
		err := cli.Run(context.Background(), args, &bytes.Buffer{}, &bytes.Buffer{}, "test")
		if err == nil || !strings.Contains(err.Error(), "--observation-window") {
			t.Fatal("invalid observation policy not rejected", args, err)
		}
	}
}

func TestBlockTimeRangeRejectedBeforeReadingPlans(t *testing.T) {
	for _, seconds := range []string{"4", "601"} {
		err := cli.Run(context.Background(), []string{"deployment-plan", "--bootstrap-plan", "missing.json", "--protocol", "14", "--block-time", seconds}, &bytes.Buffer{}, &bytes.Buffer{}, "test")
		if err == nil || !strings.Contains(err.Error(), "--block-time") {
			t.Fatal("unsupported block time accepted", seconds, err)
		}
	}
}

func TestEpochTimeRangeRejectedBeforeReadingPlans(t *testing.T) {
	for _, seconds := range []string{"59", "2592001"} {
		err := cli.Run(context.Background(), []string{"deployment-plan", "--bootstrap-plan", "missing.json", "--protocol", "14", "--epoch-time", seconds}, &bytes.Buffer{}, &bytes.Buffer{}, "test")
		if err == nil || !strings.Contains(err.Error(), "--epoch-time") {
			t.Fatal("unsupported epoch length accepted", seconds, err)
		}
	}
}

func TestRecipesPrintsTheDigestsPlansBind(t *testing.T) {
	var out bytes.Buffer
	if err := cli.Run(context.Background(), []string{"recipes"}, &out, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["node"] != node.RecipeDigest() || got["upgrade"] != node.UpgradeDigest() || got["bootstrap"] != bootstrap.RecipeDigest() || len(got["join"]) != 64 || len(got["managed"]) != 64 {
		t.Fatal("unexpected recipe digests", got)
	}
	// What the build prints as accepted is what its plans accept, and the
	// console moves a devnet only to a build that lists the devnet's recipe.
	for field, accepted := range map[string]func(string) bool{"nodeAccepts": node.RecipeCompatible, "upgradeAccepts": node.UpgradeRecipeCompatible} {
		if got[field] == "" {
			t.Fatal("no accepted recipes in", field)
		}
		for _, digest := range strings.Split(got[field], ",") {
			if len(digest) != 64 || !accepted(digest) {
				t.Fatal(field, "lists a recipe the build refuses:", digest)
			}
		}
	}
	for _, digest := range []string{"79f69fec33bfe3908997cd6352caddc10e28475f8522e9115e511a88c9d76a01", "5a1cbdb8e33f2b0e246b520b778ea141d15557ec0eecdc2d2c845f552d31160b"} {
		if !strings.Contains(got["nodeAccepts"], digest) {
			t.Fatal("a recipe live devnets were made with is not listed", digest)
		}
	}
}

func TestPrivateAddressesRefusedBeforeReadingPlans(t *testing.T) {
	err := cli.Run(context.Background(), []string{"deployment-plan", "--bootstrap-plan", "missing.json", "--protocol", "14", "--advertise", "private"}, &bytes.Buffer{}, &bytes.Buffer{}, "test")
	if err == nil || !strings.Contains(err.Error(), "allowprivatenet=0") {
		t.Fatal("private service addresses accepted", err)
	}
}
