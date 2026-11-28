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
		"node (node/worker.py)":                        {node.RecipeDigest(), "5a1cbdb8e33f2b0e246b520b778ea141d15557ec0eecdc2d2c845f552d31160b"},
		"observation (node/observer.py)":               {node.ObservationDigest(), "31ed07c52c73aa9242362d9d012f9937fbc9507a835a2324005112e6b41959af"},
		"upgrade (worker.py, observer.py, upgrade.py)": {node.UpgradeDigest(), "9f6cbce372d616d10150ecb06f7c255824eeef96e9639d55e3bef31446bdc380"},
		"mining (worker.py, observer.py, mining.py)":   {node.MiningDigest(), "ffab6e60b2c1ac34234e9076fc93e7234604635d4ba43cab3c95eadb09a0955b"},
		"join (worker.py, join.py)":                    {node.JoinRecipeDigest(), "ca2ef154be00e8109b9d7f7838962b9df42ff06ced3ba58813250e3478041c0e"},
		"managed (managed/worker.py)":                  {managed.RecipeDigest(), "9f4fe55976eb49a4bea5ab49968625c1547304c189a8d01522961bfa228e7a9d"},
		"seed TLS (seedtls/worker.py, renew.py)":       {seedtls.RecipeDigest(), "d7c68b0e8996ea480fa6f5b6dc2fe87a901f05ad24794778eb7de233fe2b68a9"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s recipe is now %s, pinned %s", name, pair[0], pair[1])
		}
	}
}
