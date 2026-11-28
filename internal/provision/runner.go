package provision

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"time"

	"github.com/dashpay/dash-network-go/internal/checkpoint"
	"github.com/dashpay/dash-network-go/internal/inventory"
)

type NodeProgress struct {
	Phase       string           `json:"phase"` // pending, launching, present
	AttemptedAt time.Time        `json:"attemptedAt,omitempty"`
	InstanceID  string           `json:"instanceId,omitempty"`
	EC2State    string           `json:"ec2State"`
	ObservedAt  time.Time        `json:"observedAt,omitempty"`
	Address     *AddressProgress `json:"address,omitempty"`
}

type Record struct {
	Join              *JoinProgress           `json:"join,omitempty"`
	APIVersion        string                  `json:"apiVersion"`
	Kind              string                  `json:"kind"`
	Revision          int64                   `json:"revision"`
	Plan              Plan                    `json:"plan"`
	Phase             string                  `json:"phase"`
	ApplicationHealth string                  `json:"applicationHealth"`
	CreatedAt         time.Time               `json:"createdAt"`
	UpdatedAt         time.Time               `json:"updatedAt"`
	LastRunner        string                  `json:"lastRunner"`
	CLIVersion        string                  `json:"cliVersion"`
	LastError         string                  `json:"lastError,omitempty"`
	Nodes             map[string]NodeProgress `json:"nodes"`
	Bootstrap         *BootstrapProgress      `json:"bootstrap,omitempty"`
	Deployment        *DeploymentProgress     `json:"deployment,omitempty"`
	Runtime           *RuntimeState           `json:"runtime,omitempty"`
	Upgrade           *UpgradeProgress        `json:"upgrade,omitempty"`
	Predecessor       *Predecessor            `json:"predecessor,omitempty"`
}

// Predecessor is what an operation keeps of the retired one it replaced under
// the same network key: where that journal is archived, and the instances it
// had, so they are recognised for as long as EC2 still lists them terminated.
type Predecessor struct {
	PlanID    string   `json:"planId"`
	Revision  int64    `json:"revision"`
	Archive   string   `json:"archive"`
	Instances []string `json:"instances"`
}

func (d *Predecessor) validate(p Plan) error {
	if d == nil {
		if p.Succeeds != "" {
			return errors.New("successor operation lost its predecessor")
		}
		return nil
	}
	// The list must be there, but may be empty ("instances": []): a predecessor
	// none of whose launches was accepted had no instance.
	if p.Succeeds == "" || d.PlanID != p.Succeeds || d.Revision < 1 || d.Archive != p.Key()+"#retired#"+d.PlanID+"#"+strconv.FormatInt(d.Revision, 10) || d.Instances == nil || len(d.Instances) > 100 || !sort.StringsAreSorted(d.Instances) {
		return errors.New("invalid predecessor in operation journal")
	}
	for i, id := range d.Instances {
		if id == "" || (i > 0 && id == d.Instances[i-1]) {
			return errors.New("invalid predecessor instance in operation journal")
		}
	}
	return nil
}

// Retired reports nil only when this record, read on its own terms, proves its
// network is gone: address retirement finished, which ReleaseAddresses reaches
// only after it has seen every journaled instance terminated (or purged) under
// this plan's ownership and every address absent by its exact ID. Nothing
// weaker counts, so a plan without IPAM addresses can never be retired. A
// target left "pending" by address retirement was never launched: retirement
// resolves every launch intent to an instance or to none before it finishes.
func (r Record) Retired() error {
	if err := r.ValidateAddressCleanup(r.Plan); err != nil {
		return err
	}
	if r.Phase != "addresses-released" || !r.Plan.Network.AWS.Provision.PublicIPv4 || r.Plan.Network.AWS.Provision.IPAMPoolID == "" {
		return errors.New("operation is not retired: its addresses were not released")
	}
	for _, t := range r.Plan.Targets {
		n := r.Nodes[t.Name]
		if n.Phase == "pending" && n.InstanceID == "" && n.Address == nil {
			continue
		}
		if n.Phase != "present" || n.InstanceID == "" || (n.Address != nil && n.Address.Phase != "released") {
			return fmt.Errorf("operation is not retired: %s is unresolved", t.Name)
		}
	}
	return nil
}

// NewSuccessor is the fresh operation of a plan that succeeds a retired one.
// Nothing of the old operation is carried over except its identity.
func NewSuccessor(p Plan, retired Record) (Record, error) {
	if err := p.Validate(); err != nil {
		return Record{}, err
	}
	if p.Succeeds == "" || retired.Plan.ID != p.Succeeds || retired.Plan.Key() != p.Key() {
		return Record{}, errors.New("plan does not succeed this operation")
	}
	if err := retired.Retired(); err != nil {
		return Record{}, err
	}
	r := NewRecord(p)
	d := &Predecessor{PlanID: retired.Plan.ID, Revision: retired.Revision, Archive: retired.Plan.ArchiveKey(retired.Revision), Instances: []string{}}
	for _, n := range retired.Nodes {
		if n.InstanceID != "" {
			d.Instances = append(d.Instances, n.InstanceID)
		}
	}
	sort.Strings(d.Instances)
	r.Predecessor = d
	return r, r.validateCompute(p)
}

func NewRecord(p Plan) Record {
	now := time.Now().UTC()
	r := Record{APIVersion: p.APIVersion, Kind: "EC2ProvisionOperation", Plan: p, Phase: "pending", ApplicationHealth: "unknown", CreatedAt: now, UpdatedAt: now, Nodes: map[string]NodeProgress{}}
	for _, t := range p.Targets {
		r.Nodes[t.Name] = NodeProgress{Phase: "pending", EC2State: "unknown"}
	}
	return r
}

func (r Record) Validate(p Plan) error {
	if err := r.validateCompute(p); err != nil {
		return err
	}
	if err := r.validateBootstrap(p); err != nil {
		return err
	}
	if err := r.validateDeployment(p); err != nil {
		return err
	}
	if err := r.validateJoin(p); err != nil {
		return err
	}
	return r.validateUpgrade(p)
}

// validateCompute is the shared immutable allocation/journal boundary. Application
// validators are layered on it by Validate, never weakened for active execution.
func (r Record) validateCompute(p Plan) error {
	if err := r.Plan.Validate(); err != nil {
		return err
	}
	if r.Revision < 0 || !reflect.DeepEqual(r.Plan, p) || r.APIVersion != p.APIVersion || r.Kind != "EC2ProvisionOperation" || r.ApplicationHealth != "unknown" || len(r.Nodes) != len(p.Targets) || r.CreatedAt.IsZero() || r.UpdatedAt.IsZero() {
		return errors.New("operation journal identity, schema, or target set mismatch")
	}
	if err := r.Predecessor.validate(p); err != nil {
		return err
	}
	switch r.Phase {
	case "pending", "provisioning", "interrupted", "compute-ready", "addresses-released":
	default:
		return errors.New("invalid operation phase")
	}
	for _, t := range p.Targets {
		node, ok := r.Nodes[t.Name]
		if !ok {
			return fmt.Errorf("journal lost target %s", t.Name)
		}
		switch node.Phase {
		case "pending":
			if node.InstanceID != "" || !node.AttemptedAt.IsZero() {
				return errors.New("invalid pending target")
			}
		case "launching":
			if node.AttemptedAt.IsZero() || node.InstanceID != "" {
				return errors.New("invalid launching target")
			}
		case "present":
			if node.AttemptedAt.IsZero() || node.InstanceID == "" || node.ObservedAt.IsZero() {
				return errors.New("invalid present target")
			}
		default:
			return errors.New("invalid target phase")
		}
		if err := validateAddress(p, node); err != nil {
			return err
		}
		if r.Phase == "addresses-released" && (!p.Network.AWS.Provision.PublicIPv4 || (node.Address != nil && node.Address.Phase != "released")) {
			return errors.New("retired allocation retains unfinished address state")
		}
	}
	return nil
}

// Store serializes CLI and Actions through a non-expiring owner claim. The same
// network key is permanently bound to this immutable plan in the first executor.
// Failed or cancelled work retains its record; it is never rolled back implicitly.
// Acquire errors are ambiguous: a lost response may have left a claim. Never
// blindly release after a failed Acquire. Inspect the caller's printed runner ID.
// Save requires the next revision, atomically conditional on its predecessor: a
// delayed retry from this same owner must not regress newer target checkpoints.
type Store interface {
	Acquire(context.Context, Plan, string) (Record, error)
	Save(context.Context, Record, string) error
	Release(context.Context, Plan, string) error
}

// ErrRetired refuses every further use of an operation whose addresses were
// released. A retired operation is evidence, and the proof that releases its
// network's name: no stage may claim or change it again.
var ErrRetired = errors.New("allocation retired; IPAM addresses have been released (to reuse the name, generate a new plan with provision-plan)")

// Superseder is a Store that can hand a network key to the plan that succeeds
// the retired operation held under it. Supersede is Acquire for such a plan:
// it archives the retired operation, then replaces it with the successor's
// fresh one, claimed by this runner. Only Execute asks for it, so no later
// stage can retire a journal by accident.
type Superseder interface {
	Supersede(context.Context, Plan, string) (Record, error)
}

// Execute verifies the footprint, records launch intent BEFORE each AWS request,
// reconciles every target, and waits for EC2 running. EC2 running is not node or
// application health. No SSH, bootstrap, registration, reset, or terminate call.
func Execute(ctx context.Context, p Plan, identity inventory.STS, cloud EC2, store Store, owner, version string, pollInterval time.Duration, progress func(string)) (result Record, err error) {
	if err = p.Validate(); err != nil {
		return
	}
	if owner == "" || pollInterval <= 0 {
		return result, errors.New("runner ID and positive poll interval required")
	}
	verified, verifyErr := prepare(ctx, p.Network, p.Succeeds, identity, cloud)
	if verifyErr != nil {
		return result, verifyErr
	}
	if verified.ID != p.ID {
		return result, errors.New("live footprint differs from approved plan; regenerate and review")
	}
	acquire := store.Acquire
	if p.Succeeds != "" {
		successor, ok := store.(Superseder)
		if !ok {
			return result, errors.New("this journal cannot supersede a retired operation")
		}
		acquire = successor.Supersede
	}
	r, err := acquire(ctx, p, owner)
	if err != nil {
		return result, fmt.Errorf("claim operation: %w", err)
	}
	// A revision counts only once its write is stored: see package checkpoint.
	var journal checkpoint.Sequence
	write := func(ctx context.Context) error {
		r.UpdatedAt = time.Now().UTC()
		return journal.Save(&r.Revision, func() error { return store.Save(ctx, r, owner) })
	}
	// Release only after this runner has stopped issuing AWS requests. A hard kill
	// intentionally leaves the non-expiring claim for explicit operator recovery.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err != nil && r.Phase != "addresses-released" && r.Validate(p) == nil {
			r.Phase = "interrupted"
			r.LastError = err.Error()
			if len(r.LastError) > 4096 {
				r.LastError = r.LastError[:4096]
			}
			if saveErr := write(cleanup); saveErr != nil {
				err = errors.Join(err, fmt.Errorf("save interruption: %w", saveErr))
			}
		}
		if releaseErr := store.Release(cleanup, p, owner); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release runner claim; inspect operation before retrying: %w", releaseErr))
		}
		result = r
	}()
	if err = r.Validate(p); err != nil {
		return
	}
	if r.Phase == "addresses-released" {
		return result, ErrRetired
	}
	for _, n := range r.Nodes {
		if n.Address != nil && (n.Address.Phase == "releasing" || n.Address.Phase == "released") {
			return result, errors.New("address cleanup began; provisioning cannot recreate the footprint")
		}
	}
	r.LastRunner = owner
	r.CLIVersion = version
	r.Phase = "provisioning"
	r.LastError = ""
	save := func() error { return write(ctx) }
	if err = save(); err != nil {
		return
	}
	report := func(s string) {
		if progress != nil {
			progress(s)
		}
	}
	// Validate the entire live scope before the first mutation. A legacy or foreign
	// instance with the selected network tag prevents adoption, even on target 100.
	live, err := discover(ctx, p, cloud, r.Predecessor)
	if err != nil {
		return
	}
	if err = reconcile(p, &r, live, false); err != nil {
		return
	}
	if p.Network.AWS.Provision.PublicIPv4 {
		// Validate all address ownership before launching or changing any target.
		if _, err = discoverAddresses(ctx, p, cloud.(IPAM), r, live); err != nil {
			return
		}
	}
	if err = save(); err != nil {
		return
	}
	for _, t := range p.Targets {
		node := r.Nodes[t.Name]
		if node.Phase == "present" {
			continue
		}
		if err = ctx.Err(); err != nil {
			return
		}
		previous := node
		if node.Phase == "launching" {
			// reconcile let this intent through: see StaleLaunchAfter.
			report(fmt.Sprintf("no instance for %s %s after the launch attempt; repeating it under the same idempotency token", t.Name, time.Since(node.AttemptedAt).Round(time.Second)))
		}
		// Reassert ownership via a conditional journal write immediately before AWS.
		node.Phase = "launching"
		node.AttemptedAt = time.Now().UTC()
		r.Nodes[t.Name] = node
		if err = save(); err != nil {
			// Nothing was requested: the interruption must not record an attempt.
			r.Nodes[t.Name] = previous
			return
		}
		report("launching " + t.Name)
		var id string
		id, err = launch(ctx, p, t, cloud)
		if err != nil {
			if refused(err) {
				// EC2 refused the request without acting on it: nothing was launched.
				r.Nodes[t.Name] = NodeProgress{Phase: "pending", EC2State: "unknown"}
				err = fmt.Errorf("launch %s rejected, nothing launched; fix and resume: %w", t.Name, err)
				if e := save(); e != nil {
					err = errors.Join(err, e)
				}
				return
			}
			err = fmt.Errorf("launch %s (outcome may be uncertain; resume reconciles, and repeats a launch only under its idempotency token once it is stale): %w", t.Name, err)
			return
		}
		node.InstanceID = id
		node.Phase = "present"
		node.EC2State = "pending"
		node.ObservedAt = time.Now().UTC()
		r.Nodes[t.Name] = node
		if err = save(); err != nil {
			return
		}
	}
	for {
		live, err = discover(ctx, p, cloud, r.Predecessor)
		if err != nil {
			return
		}
		if err = reconcile(p, &r, live, true); err != nil {
			return
		}
		ready := true
		for _, n := range r.Nodes {
			if n.EC2State != "running" {
				ready = false
			}
		}
		if ready && p.Network.AWS.Provision.PublicIPv4 {
			if err = ensureAddresses(ctx, p, cloud.(IPAM), &r, live, save, report); err != nil {
				return
			}
		}
		if ready {
			r.Phase = "compute-ready"
		}
		if err = save(); err != nil {
			return
		}
		if ready {
			report("all targets EC2 running; application health remains unknown")
			return
		}
		report("waiting for all targets to become EC2 running")
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			err = ctx.Err()
			return
		case <-timer.C:
		}
	}
}
