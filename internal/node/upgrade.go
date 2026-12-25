package node

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"reflect"
	"regexp"

	"github.com/dashpay/dash-network-go/internal/provision"
	"github.com/dashpay/dash-network-go/internal/spec"
	"github.com/google/go-containerregistry/pkg/name"
)

//go:embed upgrade.py
var upgradeRecipe string

func UpgradeDigest() string {
	s := sha256.Sum256([]byte(recipe + observer + upgradeRecipe))
	return hex.EncodeToString(s[:])
}

// UpgradeRecipeCompatible permits a plan of the preceding binary, so an
// upgrade it began or only reviewed is carried on by this one without
// rebinding the plan or relaxing its content hash. Both recipes journal the
// same steps in the same upgrade.json, and replace a node alike; with every
// dashmate release before Platform 5.2.0-dev.1 they render and fingerprint it
// alike too. This one differs in two ways. By the node recipe's two changes
// (RecipeCompatible): a release that only says when Compose may pull is no
// change to Core's configuration, and a started genesis may gain the
// `app_state` that names its own first protocol version. A plan of the
// preceding binary that takes a devnet onto such a release was refused on
// every node at staging; under this one it runs. And in one read (observer.py,
// platform_protocol): the Platform protocol version a validator reports is the
// latest block header's where Tenderdash reports that (2.1 and later), and no
// longer the number Tenderdash took at its start, which from Tenderdash 3.0 is
// what Drive wants to run. A plan of the preceding binary is checked against
// the version in force, as it was meant to be; on a Tenderdash before 2.1
// both recipes read the same field. Every other plan runs as it would have.
// Both recipes are pinned, so the admission ends by itself with the next
// change to either.
func UpgradeRecipeCompatible(digest string) bool {
	if digest == UpgradeDigest() {
		return true
	}
	return digest == "bcbaecaeaa1d1e0f75c4b0c36a734ae82e35e8cdc1ea465ec293dbf33debafc8" &&
		UpgradeDigest() == "52551fab46fa5d8236bca5353521f50e125e2701b2e9a8537ceb4e737fd176aa"
}

type ImageChange struct {
	ID         string                 `json:"id"`
	PreviousID string                 `json:"previousId,omitempty"`
	From       provision.ImageSet     `json:"from"`
	To         provision.ImageSet     `json:"to"`
	Preserve   provision.Preservation `json:"preserve"`
	// Scope "core": only Core (and the miner) change, on any node role.
	Scope string `json:"scope,omitempty"`
}

var changeID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (q Request) validateUpgrade() error {
	if q.Upgrade == nil || !changeID.MatchString(q.Upgrade.ID) || (q.Upgrade.PreviousID != "" && !changeID.MatchString(q.Upgrade.PreviousID)) {
		return errors.New("upgrade requires a reviewed change identity")
	}
	u := q.Upgrade
	components := spec.Components
	switch {
	case u.Scope == "core":
		components = spec.RoleComponents(q.Target.Role)
		if len(u.From) != len(components) || len(u.To) != len(components) {
			return errors.New("Core upgrade requires the node's complete image set")
		}
		for _, c := range components {
			if c != "core" && u.From[c] != u.To[c] {
				return errors.New("Core upgrade may change only Core")
			}
		}
	case u.Scope == "" && q.Target.Role == "validator":
		if len(u.From) != 6 || len(u.To) != 6 || u.From["core"] != u.To["core"] {
			return errors.New("upgrade requires complete image sets and unchanged Core")
		}
	case u.Scope == "" && q.Action == "upgrade-stage":
		// Other nodes only move to the rollout's dashmate helper; staging
		// renders them with it to prove Core's configuration unchanged.
		components = spec.RoleComponents(q.Target.Role)
		if len(u.From) != len(components) || len(u.To) != len(components) || u.From["core"] != u.To["core"] || u.From["helper"] == u.To["helper"] {
			return errors.New("a Platform rollout changes only the dashmate helper on other nodes")
		}
	default:
		return errors.New("Platform upgrades apply to validators only")
	}
	for _, component := range components {
		for _, pins := range []provision.ImageSet{u.From, u.To} {
			ref, err := name.NewDigest(pins[component], name.StrictValidation)
			if err != nil || len(ref.DigestStr()) != 71 || ref.DigestStr()[:7] != "sha256:" || !changeID.MatchString(ref.DigestStr()[7:]) {
				return errors.New("upgrade images must be SHA256 references for every component")
			}
		}
	}
	current := provision.ImageSet{}
	for _, image := range q.Target.Images {
		current[image.Component] = image.Pinned
	}
	if !reflect.DeepEqual(current, u.From) && !reflect.DeepEqual(current, u.To) {
		return errors.New("upgrade target is outside reviewed image sets")
	}
	if !changeID.MatchString(u.Preserve.CoreID) || !changeID.MatchString(u.Preserve.CoreConfig) || !changeID.MatchString(u.Preserve.CoreGenesis) || u.Preserve.CoreStarted == "" {
		return errors.New("upgrade lacks Core preservation evidence")
	}
	return nil
}
