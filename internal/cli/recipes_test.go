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
// node.MiningRecipeCompatible and managed's recipeAccepted each admit named
// predecessors, and that admission lapses with the next change) or they are
// knowingly retired. The bootstrap, join and seed TLS recipes admit no
// predecessor at all.
func TestRecipeDigestsChangeOnlyOnPurpose(t *testing.T) {
	for name, pair := range map[string][2]string{
		"bootstrap (bootstrap/recipe.sh)":              {bootstrap.RecipeDigest(), "ddb0c6f5a2538b14ff8e11889897aef31b40843a96062b938342ae5df2054378"},
		"node (node/worker.py)":                        {node.RecipeDigest(), "79f69fec33bfe3908997cd6352caddc10e28475f8522e9115e511a88c9d76a01"},
		"observation (node/observer.py)":               {node.ObservationDigest(), "31ed07c52c73aa9242362d9d012f9937fbc9507a835a2324005112e6b41959af"},
		"upgrade (worker.py, observer.py, upgrade.py)": {node.UpgradeDigest(), "1cd0d2368957dd9026ae77f5365bdeda18b659aa76048c021c351f98cf497a9b"},
		"mining (worker.py, observer.py, mining.py)":   {node.MiningDigest(), "8ed97aaea4ebd44ebe42bd8f6caf28940e1f498fc0c644f70099861955178065"},
		"join (worker.py, join.py)":                    {node.JoinRecipeDigest(), "30aa2173795cc0cfa82e8556869ad2e472d420e7c29688fe6667af1ff0765c9e"},
		"managed (managed/worker.py)":                  {managed.RecipeDigest(), "e7fa379ca2b56242c13cde12c61b65b70c76021c578784207f94b857c7b45cc7"},
		"seed TLS (seedtls/worker.py, renew.py)":       {seedtls.RecipeDigest(), "d7c68b0e8996ea480fa6f5b6dc2fe87a901f05ad24794778eb7de233fe2b68a9"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s recipe is now %s, pinned %s", name, pair[0], pair[1])
		}
	}
}
