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
		"observation (node/observer.py)":               {node.ObservationDigest(), "717e44082fc108e9b1fc149ff1c7487c684852ef3616132070c6c6e3e65c6f9a"},
		"upgrade (worker.py, observer.py, upgrade.py)": {node.UpgradeDigest(), "efb60ad74831613e674843a94f311acc4259d0a727465dada7334f4eade389fb"},
		"mining (worker.py, observer.py, mining.py)":   {node.MiningDigest(), "18cfcb7ad527ec67b9e6ac5778fa204cee2d7db961d7d658275f7b1aff2e6430"},
		"join (worker.py, join.py)":                    {node.JoinRecipeDigest(), "ca2ef154be00e8109b9d7f7838962b9df42ff06ced3ba58813250e3478041c0e"},
		"managed (managed/worker.py)":                  {managed.RecipeDigest(), "6fa54cfb0f4e9c433d410ec4904dd839854310d362113a5dbdc62dbcb7dfc0b8"},
		"seed TLS (seedtls/worker.py, renew.py)":       {seedtls.RecipeDigest(), "d7c68b0e8996ea480fa6f5b6dc2fe87a901f05ad24794778eb7de233fe2b68a9"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s recipe is now %s, pinned %s", name, pair[0], pair[1])
		}
	}
}
