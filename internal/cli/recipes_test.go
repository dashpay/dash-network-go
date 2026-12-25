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
		"observation (node/observer.py)":               {node.ObservationDigest(), "717e44082fc108e9b1fc149ff1c7487c684852ef3616132070c6c6e3e65c6f9a"},
		"upgrade (worker.py, observer.py, upgrade.py)": {node.UpgradeDigest(), "52551fab46fa5d8236bca5353521f50e125e2701b2e9a8537ceb4e737fd176aa"},
		"mining (worker.py, observer.py, mining.py)":   {node.MiningDigest(), "94927a5b77b53b00b8945c6855eac96e66fdd98a3b997b5c9c01be9d8b83670d"},
		"join (worker.py, join.py)":                    {node.JoinRecipeDigest(), "30aa2173795cc0cfa82e8556869ad2e472d420e7c29688fe6667af1ff0765c9e"},
		"managed (managed/worker.py)":                  {managed.RecipeDigest(), "6fa54cfb0f4e9c433d410ec4904dd839854310d362113a5dbdc62dbcb7dfc0b8"},
		"seed TLS (seedtls/worker.py, renew.py)":       {seedtls.RecipeDigest(), "d7c68b0e8996ea480fa6f5b6dc2fe87a901f05ad24794778eb7de233fe2b68a9"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s recipe is now %s, pinned %s", name, pair[0], pair[1])
		}
	}
}
