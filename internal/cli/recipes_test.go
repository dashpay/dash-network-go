package cli_test

import (
	"testing"

	"github.com/dashpay/dash-network-go/internal/bootstrap"
	"github.com/dashpay/dash-network-go/internal/managed"
	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/seedtls"
)

// Every script this binary runs on a host, by the digest that plans, journals
// and running operations bind. A change that is meant to leave the recipes
// alone leaves this test alone.
//
// A constant changes here only with a deliberate recipe change, and that
// change owes a decision about the plans made under the previous digest:
// either they stay valid (node.RecipeCompatible, node.UpgradeRecipeCompatible,
// managed's recipeAccepted each admit one named predecessor, and that
// admission lapses with the next change) or they are knowingly retired. The
// bootstrap, join, mining and seed TLS recipes admit no predecessor at all.
func TestRecipeDigestsChangeOnlyOnPurpose(t *testing.T) {
	for name, pair := range map[string][2]string{
		"bootstrap (bootstrap/recipe.sh)":              {bootstrap.RecipeDigest(), "ddb0c6f5a2538b14ff8e11889897aef31b40843a96062b938342ae5df2054378"},
		"node (node/worker.py)":                        {node.RecipeDigest(), "dc1a2db706bf16f1889af77016c3f8169056f60a3481bef4a0eeae2223351ce4"},
		"observation (node/observer.py)":               {node.ObservationDigest(), "31ed07c52c73aa9242362d9d012f9937fbc9507a835a2324005112e6b41959af"},
		"upgrade (worker.py, observer.py, upgrade.py)": {node.UpgradeDigest(), "5c7633f35e7513437901246e8a852ed150c254340026496af9f10f654dc69794"},
		"mining (worker.py, observer.py, mining.py)":   {node.MiningDigest(), "8222c6edb2544950f97d15fca1d14220bcd31ea2c7dd13d19880b4e320e4281c"},
		"join (worker.py, join.py)":                    {node.JoinRecipeDigest(), "1ff9859e7c92cbaefb7c56868738bc0c225b007e044bd8af9e1aa8b26f4815dd"},
		"managed (managed/worker.py)":                  {managed.RecipeDigest(), "dd1ba27b4d6cd1492f631eb01d1bccb7896511d18fedc381c84543d92af91308"},
		"seed TLS (seedtls/worker.py, renew.py)":       {seedtls.RecipeDigest(), "f72d50f0351f9692b080faa6212cc010b26a5fc963784464c8f5a32b0823cddd"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s recipe is now %s, pinned %s", name, pair[0], pair[1])
		}
	}
}
