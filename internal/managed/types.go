// Package managed operates explicitly enrolled, existing Dash workloads. Import
// never rewrites identities, tags, configuration or containers.
package managed

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dashpay/dash-network-go/internal/bootstrap"
	"github.com/dashpay/dash-network-go/internal/node"
	"github.com/dashpay/dash-network-go/internal/rollout"
	"github.com/dashpay/dash-network-go/internal/spec"
	"github.com/google/go-containerregistry/pkg/name"
)

var digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
var slugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var idRE = regexp.MustCompile(`^i-([0-9a-f]{8}|[0-9a-f]{17})$`)
var containerRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
var accountRE = regexp.MustCompile(`^[0-9]{12}$`)
var regionRE = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
var tableRE = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,255}$`)
var Components = []string{"core", "drive", "tenderdash", "dapi", "gateway", "helper"}

type Fleet struct {
	APIVersion    string           `json:"apiVersion"`
	Kind          string           `json:"kind"`
	Metadata      spec.Metadata    `json:"metadata"`
	ChainType     string           `json:"chainType"`
	CoreNetwork   string           `json:"coreNetwork"`
	AccountID     string           `json:"accountId"`
	Region        string           `json:"region"`
	NetworkTagKey string           `json:"networkTagKey"`
	StateTable    string           `json:"stateTable"`
	Access        bootstrap.Access `json:"access"`
	Targets       []Target         `json:"targets"`
}
type Target struct {
	Name          string            `json:"name"`
	InstanceID    string            `json:"instanceId"`
	Address       string            `json:"address"`
	Architecture  string            `json:"architecture"`
	Role          string            `json:"role"`
	MiningService string            `json:"miningService,omitempty"`
	Containers    map[string]string `json:"containers"`
}

func hash(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
func (f Fleet) ID() string { return hash(f) }

// Authority identifies who owns a managed network independently of its current
// target list and display metadata. Journal records and host ownership markers
// bind to it, so a reviewed fleet can gain, lose or replace targets (a newly
// discovered seed, a replaced instance) without orphaning the enrollment.
// Snapshots and plans still bind the exact fleet through ID().
func (f Fleet) Authority() string {
	return hash(struct {
		APIVersion, Kind, Name, ChainType, CoreNetwork, AccountID, Region, NetworkTagKey, StateTable string
	}{f.APIVersion, f.Kind, f.Metadata.Name, f.ChainType, f.CoreNetwork, f.AccountID, f.Region, f.NetworkTagKey, f.StateTable})
}
func (f Fleet) Key() string { return f.AccountID + "/" + f.Region + "/" + f.Metadata.Name }
func (f Fleet) Validate() error {
	if f.APIVersion != spec.Version || f.Kind != "ExistingNetwork" || !slugRE.MatchString(f.Metadata.Name) || f.Metadata.DisplayName == "" || len(f.Metadata.Description) > 1000 || (f.Metadata.Visibility != "private" && f.Metadata.Visibility != "public") {
		return errors.New("explicit existing-network identity/visibility required")
	}
	if f.ChainType != "testnet" && f.ChainType != "devnet" {
		return errors.New("only managed testnet or devnet supported")
	}
	if (f.ChainType == "testnet" && f.CoreNetwork != "test") || (f.ChainType == "devnet" && (!strings.HasPrefix(f.CoreNetwork, "devnet-") || !slugRE.MatchString(f.CoreNetwork))) {
		return errors.New("explicit Core chain name required")
	}
	if !accountRE.MatchString(f.AccountID) || !regionRE.MatchString(f.Region) || !tableRE.MatchString(f.StateTable) || f.NetworkTagKey == "" || strings.ContainsAny(f.NetworkTagKey, "*\r\n\t") {
		return errors.New("explicit AWS account/region/tag/journal required")
	}
	if f.Access.User != "ubuntu" && f.Access.User != "root" {
		return errors.New("supported SSH user is ubuntu or root")
	}
	if f.Access.Port < 1 || f.Access.Port > 65535 || len(f.Targets) == 0 || len(f.Targets) > 200 {
		return errors.New("invalid SSH port or target count")
	}
	names, ids, addresses := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, t := range f.Targets {
		ip := net.ParseIP(t.Address)
		if !slugRE.MatchString(t.Name) || !idRE.MatchString(t.InstanceID) || names[t.Name] || ids[t.InstanceID] || addresses[t.Address] || ip == nil || ip.To4() == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
			return errors.New("targets require unique names/instances and usable IPv4 addresses")
		}
		names[t.Name] = true
		ids[t.InstanceID] = true
		addresses[t.Address] = true
		if t.Architecture != "amd64" && t.Architecture != "arm64" {
			return errors.New("invalid architecture")
		}
		if t.Role != "validator" && t.Role != "seed" && t.Role != "core" && t.Role != "masternode" {
			return errors.New("supported roles: validator, seed, core, masternode")
		}
		if t.MiningService != "" && (t.Role != "core" || t.MiningService != "dashd-generate-miner.service" || f.ChainType != "testnet") {
			return errors.New("only explicit testnet Core mining service supported")
		}
		containers := map[string]bool{}
		for c, n := range t.Containers {
			if !slices.Contains(Components, c) || !containerRE.MatchString(n) || containers[n] {
				return errors.New("invalid/duplicate component container")
			}
			containers[n] = true
		}
		if t.Role == "validator" {
			for _, c := range []string{"core", "drive", "tenderdash", "dapi", "gateway"} {
				if t.Containers[c] == "" {
					return fmt.Errorf("validator %s missing %s", t.Name, c)
				}
			}
		}
		if ((t.Role == "core" || t.Role == "masternode") && (len(t.Containers) != 1 || t.Containers["core"] == "")) || (t.Role == "seed" && t.Containers["tenderdash"] == "") {
			return errors.New("role lacks required workload")
		}
	}
	return nil
}

type Container struct {
	ID         string   `json:"id"`
	ImageID    string   `json:"imageId"`
	Image      string   `json:"image"`
	Digests    []string `json:"digests"`
	ConfigHash string   `json:"configHash"`
	Running    bool     `json:"running"`
	StartedAt  string   `json:"startedAt"`
	Restarts   int      `json:"restarts"`
}
type Chain struct {
	PosePenalty        int64            `json:"posePenalty,omitempty"`
	CoreNetwork        string           `json:"coreNetwork"`
	CoreGenesis        string           `json:"coreGenesis"`
	CoreCheckpointHash string           `json:"coreCheckpointHash,omitempty"`
	CoreHash           string           `json:"coreHash,omitempty"`
	CoreHeight         int64            `json:"coreHeight"`
	CoreSynced         bool             `json:"coreSynced"`
	ChainLockHeight    int64            `json:"chainLockHeight"`
	MasternodeState    string           `json:"masternodeState"`
	ProTxHash          string           `json:"proTxHash"`
	PlatformChainID    string           `json:"platformChainId"`
	PlatformHeight     int64            `json:"platformHeight"`
	PlatformHash       string           `json:"platformHash"`
	PlatformProtocol   uint32           `json:"platformProtocol"`
	PlatformNodeID     string           `json:"platformNodeId"`
	CatchingUp         bool             `json:"catchingUp"`
	VotingPower        map[string]int64 `json:"votingPower"`
	DAPIHeight         int64            `json:"dapiHeight"`
	DAPIHealthy        bool             `json:"dapiHealthy"`
}

// MigrationReceipt was a host's proof of the retired legacy testnet v5
// migration. No worker reports one any more and nothing reads it. The field
// stays in Observation so that snapshots and plans stored while hosts still
// reported one decode, and hash, as they did.
type MigrationReceipt struct {
	OperationID string `json:"operationId"`
	Before      string `json:"before"`
	After       string `json:"after"`
}

// Retired is what a host removed of the images earlier upgrades left on it:
// how many went, how many Docker would not let go of, and what the disk gained.
type Retired struct {
	Images     int   `json:"images"`
	Left       int   `json:"left"`
	FreedBytes int64 `json:"freedBytes"`
}
type Observation struct {
	Mining          *MiningReceipt       `json:"mining,omitempty"`
	Migration       *MigrationReceipt    `json:"migration,omitempty"`
	Retired         *Retired             `json:"retired,omitempty"`
	Join            *node.CoreJoin       `json:"join,omitempty"`
	InstanceID      string               `json:"instanceId"`
	At              time.Time            `json:"at"`
	Components      map[string]Container `json:"components"`
	Companions      map[string]Container `json:"companions"`
	NativeProcesses map[string]string    `json:"nativeProcesses"`
	FilesHash       string               `json:"filesHash"`
	Chain           Chain                `json:"chain"`
	Problems        []string             `json:"problems"`
	Error           string               `json:"error,omitempty"`
}
type Snapshot struct {
	APIVersion string                 `json:"apiVersion"`
	Kind       string                 `json:"kind"`
	ID         string                 `json:"id"`
	Fleet      Fleet                  `json:"fleet"`
	ObservedAt time.Time              `json:"observedAt"`
	Nodes      map[string]Observation `json:"nodes"`
}

func (s Snapshot) Validate() error {
	copy := s
	copy.ID = ""
	if s.APIVersion != spec.Version || s.Kind != "ExistingSnapshot" || s.ID != hash(copy) || s.ObservedAt.IsZero() {
		return errors.New("invalid/altered existing snapshot")
	}
	if err := s.Fleet.Validate(); err != nil {
		return err
	}
	if len(s.Nodes) != len(s.Fleet.Targets) {
		return errors.New("snapshot lost target")
	}
	for _, t := range s.Fleet.Targets {
		o, ok := s.Nodes[t.Name]
		if !ok || o.InstanceID != t.InstanceID {
			return errors.New("snapshot target identity mismatch")
		}
	}
	return nil
}
func (s Snapshot) Complete() error { return s.CompleteTargets(nil) }

func (s Snapshot) CompleteTargets(names []string) error {
	if err := s.Validate(); err != nil {
		return err
	}
	for _, name := range names {
		if !slices.ContainsFunc(s.Fleet.Targets, func(t Target) bool { return t.Name == name }) {
			return errors.New("selected node outside fleet")
		}
	}
	var genesis, chain string
	for _, t := range s.Fleet.Targets {
		if len(names) > 0 && !slices.Contains(names, t.Name) {
			continue
		}
		o := s.Nodes[t.Name]
		if o.Error != "" || len(o.Problems) > 0 || !digestRE.MatchString(o.FilesHash) || len(o.Components) != len(t.Containers) {
			return fmt.Errorf("%s: incomplete/unsupported observation", t.Name)
		}
		for c := range t.Containers {
			v, ok := o.Components[c]
			if !ok || !digestRE.MatchString(v.ID) || !digestRE.MatchString(v.ConfigHash) || !strings.HasPrefix(v.ImageID, "sha256:") {
				return errors.New("invalid workload fingerprint")
			}
		}
		if t.Containers["core"] != "" {
			if o.Chain.CoreNetwork != s.Fleet.CoreNetwork || !digestRE.MatchString(o.Chain.CoreGenesis) {
				return errors.New("Core identity not proved")
			}
			if genesis != "" && genesis != o.Chain.CoreGenesis {
				return errors.New("Core genesis differs across fleet")
			}
			genesis = o.Chain.CoreGenesis
		}
		if t.Role == "validator" {
			if o.Chain.PlatformChainID == "" || !digestRE.MatchString(o.Chain.ProTxHash) || o.Chain.PlatformNodeID == "" {
				return errors.New("validator identity not proved")
			}
			if chain != "" && chain != o.Chain.PlatformChainID {
				return errors.New("Platform chain differs across fleet")
			}
			chain = o.Chain.PlatformChainID
		}
	}
	return nil
}

// Images are already architecture-specific; discovery/resolution must finish
// before a reviewed plan. No mutable tag is accepted by an executor.
type Images map[string]map[string]string

func validPin(pin string) bool {
	d, e := name.NewDigest(pin, name.StrictValidation)
	return e == nil && strings.HasPrefix(d.DigestStr(), "sha256:") && digestRE.MatchString(strings.TrimPrefix(d.DigestStr(), "sha256:"))
}

// Migration is the wire shape of the miner lease policy (miningPolicy): kind,
// readinessDriven, miners and fleetMiningPause are what the host worker reads.
// As a plan's own field it was the legacy testnet v5 migration, which is
// retired: such a plan still decodes, with every field it was stored with, and
// Validate refuses it by name.
type Migration struct {
	Kind             string    `json:"kind"`
	EpochStart       time.Time `json:"epochStart"`
	ReadinessDriven  bool      `json:"readinessDriven,omitempty"`
	Miners           []string  `json:"miners,omitempty"`
	FleetMiningPause bool      `json:"fleetMiningPause,omitempty"`
	Canaries         []string  `json:"canaries,omitempty"`
}

type Plan struct {
	Rollout    *rollout.Options `json:"rollout,omitempty"`
	Migration  *Migration       `json:"migration,omitempty"`
	Targets    []string         `json:"targets,omitempty"`
	APIVersion string           `json:"apiVersion"`
	Kind       string           `json:"kind"`
	ID         string           `json:"id"`
	Snapshot   Snapshot         `json:"snapshot"`
	Operation  string           `json:"operation"`
	Scope      string           `json:"scope"`
	Images     Images           `json:"images"`
	PreviousID string           `json:"previousId,omitempty"`
	Recipe     string           `json:"recipe"`
	CreatedAt  time.Time        `json:"createdAt"`
}

func Selected(scope, component string) bool {
	if scope == "all" {
		return true
	}
	if scope == "platform" {
		return component != "core" && component != "helper"
	}
	parts := strings.Split(scope, ",")
	// Drive's ABCI connection must be drained and restored with Tenderdash.
	return slices.Contains(parts, component) || component == "tenderdash" && slices.Contains(parts, "drive")
}
func ValidScope(scope string) bool {
	if scope == "all" || scope == "platform" {
		return true
	}
	seen := map[string]bool{}
	for _, c := range strings.Split(scope, ",") {
		if !slices.Contains(Components, c) || seen[c] {
			return false
		}
		seen[c] = true
	}
	return true
}
func (p Plan) Selects(t Target) bool {
	return len(p.Targets) == 0 || slices.Contains(p.Targets, t.Name)
}
func BuildSelected(s Snapshot, operation, scope, previous string, images Images, targets []string, now time.Time) (Plan, error) {
	p := Plan{APIVersion: spec.Version, Kind: "ExistingOperation", Snapshot: s, Operation: operation, Scope: scope, PreviousID: previous, Images: images, Recipe: RecipeDigest(), CreatedAt: now.UTC(), Targets: targets}
	p.ID = hash(p)
	return p, p.Validate()
}
func Build(s Snapshot, operation, scope, previous string, images Images, now time.Time) (Plan, error) {
	p := Plan{APIVersion: spec.Version, Kind: "ExistingOperation", Snapshot: s, Operation: operation, Scope: scope, PreviousID: previous, Images: images, Recipe: RecipeDigest(), CreatedAt: now.UTC()}
	p.ID = hash(p)
	return p, p.Validate()
}

// A plan made by the previous executor stays valid under this one, so that
// plans reviewed before the engine was switched can still be run, and an
// operation interrupted before the switch resumes under the plan it journaled.
//
// For such a plan the two recipes do the same thing: enroll, stage, apply,
// retire and the mining calls are unchanged, so they send Docker the same
// requests and write the same records. This recipe differs in one read of
// observe (worker.py, platform_protocol): the Platform protocol version a
// validator reports is the latest block header's where Tenderdash reports that
// (2.1 and later), and no longer the number Tenderdash took at its start,
// which from Tenderdash 3.0 is what Drive wants to run, not what the chain
// runs. On a Tenderdash before 2.1 both recipes read the same field. A plan
// of the preceding recipe is carried through without the clean-up at its end:
// the runner retires only behind a plan made under this recipe (retire.go),
// and the next upgrade removes what that one left.
//
// Both digests are pinned, so the allowance ends with this recipe.
func recipeAccepted(digest string) bool {
	return digest == RecipeDigest() ||
		(digest == "e7fa379ca2b56242c13cde12c61b65b70c76021c578784207f94b857c7b45cc7" &&
			RecipeDigest() == "6fa54cfb0f4e9c433d410ec4904dd839854310d362113a5dbdc62dbcb7dfc0b8")
}

var errMigrationRetired = errors.New("this plan carries the legacy-testnet-v5 migration, which is retired: no engine can run or resume it; make a plan without it")

func (p Plan) Validate() error {
	// Said first and by name: such a plan otherwise fails on its recipe, which
	// reads as a plan someone altered.
	if p.Migration != nil {
		return errMigrationRetired
	}
	if err := p.validateRollout(); err != nil {
		return err
	}
	c := p
	c.ID = ""
	if p.APIVersion != spec.Version || p.Kind != "ExistingOperation" || p.ID != hash(c) || !recipeAccepted(p.Recipe) || p.CreatedAt.IsZero() {
		return errors.New("managed plan altered or executor recipe changed")
	}
	if err := p.Snapshot.CompleteTargets(p.Targets); err != nil {
		return err
	}
	if p.PreviousID != "" && !digestRE.MatchString(p.PreviousID) {
		return errors.New("invalid predecessor")
	}
	if p.Operation != "upgrade" && p.Operation != "deploy" {
		return errors.New("supported existing operations: deploy, upgrade")
	}
	if !ValidScope(p.Scope) {
		return errors.New("unsupported component scope")
	}
	seen := map[string]bool{}
	for _, name := range p.Targets {
		if seen[name] {
			return errors.New("duplicate selected target")
		}
		seen[name] = true
	}
	count := 0
	for _, t := range p.Snapshot.Fleet.Targets {
		pins := p.Images[t.Name]
		expected := 0
		for c := range t.Containers {
			if p.Selects(t) && Selected(p.Scope, c) {
				expected++
				if !validPin(pins[c]) {
					return fmt.Errorf("missing immutable image %s/%s", t.Name, c)
				}
			}
		}
		if len(pins) != expected {
			return errors.New("image selection exceeds scope")
		}
		if expected > 0 {
			count++
		}
	}
	if len(p.Images) != len(p.Snapshot.Fleet.Targets) || count == 0 {
		return errors.New("image selection lost target or selects nothing")
	}
	return nil
}
