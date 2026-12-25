package node

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"slices"
)

// The optional control recipe is separate from the historical node/upgrade
// recipes: old deployment artifacts retain their exact recipe identities.
//
//go:embed mining.py
var miningRecipe string

func MiningDigest() string {
	s := sha256.Sum256([]byte(recipe + observer + miningRecipe))
	return hex.EncodeToString(s[:])
}

// MiningRecipeCompatible permits the control recipe of the preceding binary:
// a rollout that journaled a pause under it can only be resumed, and its
// miner restored, by a plan that still validates. The lease file, its
// ownership checks, the host's own watchdog and every mining action are
// unchanged. This recipe differs by the node recipe's changes
// (RecipeCompatible) and by the observer it is bound with, which reads the
// Platform protocol version in force (UpgradeRecipeCompatible); no mining
// action reads it. Pinned like the other two.
func MiningRecipeCompatible(digest string) bool {
	return digest == MiningDigest() ||
		(digest == "ffab6e60b2c1ac34234e9076fc93e7234604635d4ba43cab3c95eadb09a0955b" &&
			MiningDigest() == "94927a5b77b53b00b8945c6855eac96e66fdd98a3b997b5c9c01be9d8b83670d")
}

type MiningControl struct {
	OperationID  string `json:"operationId"`
	ContainerID  string `json:"containerId"`
	RecipeSHA256 string `json:"recipeSha256"`
}
type MiningPause struct {
	OperationID string `json:"operationId"`
	ContainerID string `json:"containerId"`
	Paused      bool   `json:"paused"`
	ExpiresAt   int64  `json:"expiresAt"`
}

func miningAction(action string) bool {
	return slices.Contains([]string{"rollout-mining-pause", "rollout-mining-status", "rollout-mining-renew", "rollout-mining-resume"}, action)
}
func (q Request) validateMining() error {
	m := q.MiningControl
	if m == nil || !changeID.MatchString(m.OperationID) || !changeID.MatchString(m.ContainerID) || !MiningRecipeCompatible(m.RecipeSHA256) || q.Target.Name != q.Context.MiningNodeName || (q.Target.Role != "miner" && q.Target.Role != "wallet") {
		return errors.New("plan-bound owned miner control required")
	}
	return nil
}
