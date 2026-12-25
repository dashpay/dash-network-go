package node

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"reflect"
	"regexp"
	"slices"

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
// same steps in the same upgrade.json, and render, fingerprint and replace a
// node alike. This one differs in one refusal it no longer makes
// (Worker.holds): Core whose recorded fingerprint counts `pull_policy`, as on
// a devnet created on Platform 5.2 by an earlier binary, is unchanged Core. A
// plan of the preceding binary for such a devnet was refused at staging; under
// this one it runs. Every other plan runs as it would have. Both recipes are
// pinned, so the admission ends by itself with the next change to either.
func UpgradeRecipeCompatible(digest string) bool {
	return digest == UpgradeDigest() || slices.Contains(AcceptedUpgradeRecipes(), digest)
}

// AcceptedUpgradeRecipes lists the earlier upgrade recipes
// UpgradeRecipeCompatible admits. `dashnet recipes` prints them.
func AcceptedUpgradeRecipes() []string {
	if UpgradeDigest() != "3cd7c98bfcd83f17b8af4789e26ce5c1123a99737567aa7049967df0f203872e" {
		return nil
	}
	return []string{"52551fab46fa5d8236bca5353521f50e125e2701b2e9a8537ceb4e737fd176aa"}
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
