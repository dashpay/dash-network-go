package provision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/dashpay/dash-network-go/internal/checkpoint"
	"github.com/dashpay/dash-network-go/internal/inventory"
)

// ValidateAddressCleanup validates only the allocation evidence used for detached
// address retirement. Historical application metadata is not execution authority
// here: newer component requirements must not block cleanup of a terminated fleet.
// The cleanup store must preserve that metadata rather than migrate or erase it.
func (r Record) ValidateAddressCleanup(p Plan) error {
	if err := r.validateCompute(p); err != nil {
		return err
	}
	instances, addresses := map[string]bool{}, map[string]bool{}
	for _, n := range r.Nodes {
		if n.InstanceID != "" {
			if instances[n.InstanceID] {
				return errors.New("duplicate cleanup journal instance")
			}
			instances[n.InstanceID] = true
		}
		if n.Address != nil && n.Address.AllocationID != "" {
			if addresses[n.Address.AllocationID] {
				return errors.New("duplicate cleanup journal allocation")
			}
			addresses[n.Address.AllocationID] = true
		}
	}
	return nil
}

type addressReleaser interface {
	IPAM
	ReleaseAddress(context.Context, *ec2.ReleaseAddressInput, ...func(*ec2.Options)) (*ec2.ReleaseAddressOutput, error)
}

// A missing tag-search result is not proof of deletion: tags may have changed.
// Require AWS to report the exact allocation ID as gone. Permissions, transport
// failures and empty/malformed responses remain unresolved.
func verifyAddressReleased(ctx context.Context, c IPAM, id string) error {
	_, err := c.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{id}})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidAllocationID.NotFound" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify exact released allocation: %w", err)
	}
	return errors.New("released allocation not proven absent by ID; inspect before resuming")
}

// An instance this plan journaled is gone when AWS reports its exact ID absent:
// EC2 purges terminated instances about an hour after termination (the exact
// read then returns nothing) and never reuses an instance ID (an unknown one is
// InvalidInstanceID.NotFound). Any other answer stays unresolved.
func verifyInstancePurged(ctx context.Context, cloud EC2, id string) error {
	out, err := cloud.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceID.NotFound" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify purged instance %s: %w", id, err)
	}
	if out == nil || aws.ToString(out.NextToken) != "" {
		return fmt.Errorf("incomplete readback for purged instance %s", id)
	}
	for _, reservation := range out.Reservations {
		if len(reservation.Instances) > 0 {
			return fmt.Errorf("unexpected readback for instance %s; inspect before cleanup", id)
		}
	}
	return nil
}

func instanceNotFound(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceID.NotFound"
}

// describeJournaled reads the journaled instances by their exact IDs. EC2
// refuses the whole read once it no longer knows one of them
// (InvalidInstanceID.NotFound), so each is then asked for alone: an unknown ID
// is a purged instance, and every other one still has to prove itself.
func describeJournaled(ctx context.Context, cloud EC2, p Plan, ids []string) (map[string]types.Instance, map[string]bool, error) {
	live, purged := map[string]types.Instance{}, map[string]bool{}
	read := func(ids []string) error {
		out, err := cloud.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: ids})
		if err != nil {
			return err
		}
		if out == nil || aws.ToString(out.NextToken) != "" {
			return errors.New("incomplete instance cleanup readback")
		}
		for _, reservation := range out.Reservations {
			if aws.ToString(reservation.OwnerId) != p.Network.AWS.AccountID {
				return errors.New("cleanup account mismatch")
			}
			for _, i := range reservation.Instances {
				id := aws.ToString(i.InstanceId)
				if !slices.Contains(ids, id) {
					continue // Only an instance that was asked for is evidence.
				}
				if _, ok := live[id]; ok {
					return errors.New("duplicate cleanup instance")
				}
				live[id] = i
			}
		}
		return nil
	}
	if len(ids) == 0 {
		return live, purged, nil
	}
	err := read(ids)
	if !instanceNotFound(err) {
		return live, purged, err
	}
	for _, id := range ids {
		if err = read([]string{id}); instanceNotFound(err) {
			purged[id] = true
		} else if err != nil {
			return nil, nil, err
		}
	}
	return live, purged, nil
}

// terminatedOriginal accepts only the instance this plan launched for the
// target, terminated.
func terminatedOriginal(p Plan, t Target, i types.Instance) error {
	if i.State == nil || i.State.Name != types.InstanceStateNameTerminated || aws.ToString(i.ClientToken) != p.Token(t) {
		return fmt.Errorf("%s is not the terminated original instance", t.Name)
	}
	tags := map[string]string{}
	for _, tag := range i.Tags {
		key := aws.ToString(tag.Key)
		if _, dup := tags[key]; dup {
			return errors.New("duplicate instance ownership tag")
		}
		tags[key] = aws.ToString(tag.Value)
	}
	for k, v := range p.Tags(t) {
		if tags[k] != v {
			return fmt.Errorf("%s cleanup ownership mismatch", t.Name)
		}
	}
	return nil
}

// launchOutcome resolves a target that has no journaled instance: one with a
// launch intent, whose request may have started an instance and lost the
// answer, and one the journal calls pending, which is not taken at its word.
// Every launch tags its instance atomically, so the target is asked for by
// those tags. It returns the terminated original, held to what a journaled one
// must prove, or "" when nothing was started; any other instance is refused.
// For a launch intent, nothing visible means nothing was started only once the
// attempt is old enough to have been listed (StaleLaunchAfter); a pending
// target records no attempt, so nothing visible is nothing.
func launchOutcome(ctx context.Context, cloud EC2, p Plan, t Target, n NodeProgress, retired *Predecessor) (string, error) {
	out, err := cloud.DescribeInstances(ctx, &ec2.DescribeInstancesInput{Filters: []types.Filter{
		{Name: aws.String("tag:" + p.Network.AWS.NetworkTagKey), Values: []string{p.Network.Metadata.Name}},
		{Name: aws.String("tag:dashnet:node"), Values: []string{t.Name}},
	}})
	if err != nil {
		return "", fmt.Errorf("resolve launch of %s: %w", t.Name, err)
	}
	if out == nil || aws.ToString(out.NextToken) != "" {
		return "", fmt.Errorf("incomplete readback for launch of %s", t.Name)
	}
	id := ""
	for _, reservation := range out.Reservations {
		if aws.ToString(reservation.OwnerId) != p.Network.AWS.AccountID {
			return "", errors.New("cleanup account mismatch")
		}
		for _, i := range reservation.Instances {
			tagged := func(key, value string) bool {
				return slices.ContainsFunc(i.Tags, func(tag types.Tag) bool { return aws.ToString(tag.Key) == key && aws.ToString(tag.Value) == value })
			}
			// Only this target's instances were asked for. As in discover, the
			// retired predecessor's own terminated instances are not this plan's.
			if !tagged("dashnet:node", t.Name) || (retired != nil && i.State != nil && i.State.Name == types.InstanceStateNameTerminated && slices.Contains(retired.Instances, aws.ToString(i.InstanceId)) && tagged("dashnet:plan", retired.PlanID)) {
				continue
			}
			if err = terminatedOriginal(p, t, i); err != nil {
				return "", err
			}
			if id != "" || aws.ToString(i.InstanceId) == "" {
				return "", fmt.Errorf("missing or duplicate instance identity for %s", t.Name)
			}
			id = aws.ToString(i.InstanceId)
		}
	}
	if age := time.Since(n.AttemptedAt); id == "" && age < StaleLaunchAfter {
		return "", fmt.Errorf("%s has a launch attempt with no visible instance yet; its outcome is unknown, retry cleanup after %s", t.Name, (StaleLaunchAfter - age).Round(time.Second))
	}
	return id, nil
}

// ReleaseAddresses never terminates or disassociates. Every original instance
// must be visible as terminated and owned by this plan, or (once EC2 has purged
// its record) reported absent by its exact journaled ID; a target that was
// never launched has none. Every EIP must already be detached. A delete can
// therefore resume after the tombstones expire.
func ReleaseAddresses(ctx context.Context, p Plan, identity inventory.STS, cloud EC2, store Store, owner string) (result Record, err error) {
	if err = p.Validate(); err != nil {
		return
	}
	if !p.Network.AWS.Provision.PublicIPv4 || p.Network.AWS.Provision.IPAMPoolID == "" || owner == "" {
		return result, errors.New("an IPAM provision plan and runner identity are required")
	}
	c, ok := cloud.(addressReleaser)
	if !ok {
		return result, errors.New("EC2 client cannot release IPAM addresses")
	}
	if err = VerifyAccount(ctx, p.Network.AWS.AccountID, identity); err != nil {
		return
	}
	if err = verifyPool(ctx, p.Network, c); err != nil {
		return
	}
	r, err := store.Acquire(ctx, p, owner)
	if err != nil {
		return result, err
	}
	// A revision counts only once its write is stored: see package checkpoint.
	var journal checkpoint.Sequence
	write := func(ctx context.Context) error {
		r.UpdatedAt = time.Now().UTC()
		return journal.Save(&r.Revision, func() error { return store.Save(ctx, r, owner) })
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err != nil && r.ValidateAddressCleanup(p) == nil && r.Phase != "addresses-released" {
			r.Phase = "interrupted"
			r.LastError = err.Error()
			if e := write(cleanup); e != nil {
				err = errors.Join(err, e)
			}
		}
		if e := store.Release(cleanup, p, owner); e != nil {
			err = errors.Join(err, e)
		}
		result = r
	}()
	if err = r.ValidateAddressCleanup(p); err != nil {
		return
	}
	if r.Phase == "addresses-released" {
		return
	}
	r.LastRunner = owner
	save := func() error { return write(ctx) }
	ids := []string{}
	unlaunched, resolved := map[string]bool{}, false
	for _, t := range p.Targets {
		n := r.Nodes[t.Name]
		if n.Phase == "launching" || n.Phase == "pending" {
			// An interrupted launch is resolved here, in the journal, to the
			// instance it started or to none: provisioning cannot resume once
			// the fleet is being deleted. A target the journal calls pending is
			// asked for in the same way, not taken at its word: nothing is
			// retired beside an instance that carries this target's tags.
			var id string
			if id, err = launchOutcome(ctx, cloud, p, t, n, r.Predecessor); err != nil {
				return result, err
			}
			switch {
			case id != "":
				n.InstanceID, n.Phase, n.EC2State, n.ObservedAt = id, "present", string(types.InstanceStateNameTerminated), time.Now().UTC()
				if n.AttemptedAt.IsZero() {
					// The journal of a pending target holds no attempt, and a
					// present one must: the moment it was found stands in.
					n.AttemptedAt = n.ObservedAt
				}
				r.Nodes[t.Name], resolved = n, true
			case n.Phase == "launching":
				n = NodeProgress{Phase: "pending", EC2State: "unknown"}
				r.Nodes[t.Name], resolved = n, true
			}
		}
		switch {
		case n.Phase == "present" && n.InstanceID != "":
			ids = append(ids, n.InstanceID)
		case n.Phase == "pending":
			// No launch was requested for it, or the request started nothing:
			// it has no instance and no address.
			unlaunched[t.Name] = true
		default:
			return result, fmt.Errorf("%s has unresolved instance identity; reconcile before cleanup", t.Name)
		}
	}
	if resolved {
		if err = save(); err != nil {
			return
		}
	}
	live, purged, err := describeJournaled(ctx, cloud, p, ids)
	if err != nil {
		return result, err
	}
	for _, id := range ids {
		if _, ok := live[id]; ok || purged[id] {
			continue
		}
		if err = verifyInstancePurged(ctx, cloud, id); err != nil {
			return result, err
		}
		purged[id] = true
	}
	for _, t := range p.Targets {
		if unlaunched[t.Name] || purged[r.Nodes[t.Name].InstanceID] {
			continue
		}
		i, ok := live[r.Nodes[t.Name].InstanceID]
		if !ok {
			return result, fmt.Errorf("%s is not the terminated original instance", t.Name)
		}
		if err = terminatedOriginal(p, t, i); err != nil {
			return result, err
		}
	}
	// Check every EIP's full identity/ownership and detachment before releasing any.
	// Erase only historical association checkpoints in a validation copy: termination
	// legitimately detaches them; the durable evidence remains untouched.
	validation := r
	validation.Nodes = map[string]NodeProgress{}
	for name, n := range r.Nodes {
		if n.Address != nil {
			a := *n.Address
			n.Address = &a
			n.Address.AssociationID = ""
			if a.Phase == "associated" {
				n.Address.Phase = "allocated"
			}
			if a.Phase == "releasing" || a.Phase == "released" {
				n.Address.AllocationID = ""
			}
		}
		validation.Nodes[name] = n
	}
	addresses, err := discoverAddresses(ctx, p, c, validation, map[string]types.Instance{})
	if err != nil {
		return result, err
	}
	unallocated := map[string]bool{}
	for _, t := range p.Targets {
		n := r.Nodes[t.Name]
		a, found := addresses[t.Name]
		// The rule provisioning applies to its own intent: addresses are tagged
		// atomically at creation, so an allocation intent whose tagged address is
		// still invisible long after the attempt never allocated. There is then
		// nothing to release, and no absence of a real address is inferred.
		if !found && n.Address != nil && n.Address.Phase == "allocating" {
			if age := time.Since(n.Address.AttemptedAt); age < StaleAllocationAfter {
				return result, fmt.Errorf("IPAM allocation outcome unknown for %s; no release inferred, retry cleanup after %s", t.Name, (StaleAllocationAfter - age).Round(time.Second))
			}
			unallocated[t.Name] = true
			continue
		}
		if !found && n.Address != nil && n.Address.Phase != "releasing" && n.Address.Phase != "released" {
			return result, fmt.Errorf("unresolved address on %s; no release inferred", t.Name)
		}
		if !found && n.Address != nil {
			if err = verifyAddressReleased(ctx, c, n.Address.AllocationID); err != nil {
				return result, fmt.Errorf("%s: %w", t.Name, err)
			}
		}
		if found && (n.Address.AllocationID != "" && (n.Address.AllocationID != aws.ToString(a.AllocationId) || n.Address.PublicIP != aws.ToString(a.PublicIp))) {
			return result, fmt.Errorf("cleanup address identity drift on %s", t.Name)
		}
		if found && n.Address.Phase == "released" {
			return result, fmt.Errorf("released address reappeared on %s", t.Name)
		}
	}
	for _, t := range p.Targets {
		if err = ctx.Err(); err != nil {
			return
		}
		n := r.Nodes[t.Name]
		a, found := addresses[t.Name]
		if n.Address == nil {
			continue
		}
		if unallocated[t.Name] {
			// Withdraw the intent: this target never had an address.
			n.Address = nil
			r.Nodes[t.Name] = n
			if err = save(); err != nil {
				return
			}
			continue
		}
		if found {
			if n.Address.Phase == "allocating" {
				n.Address.AllocationID, n.Address.PublicIP = aws.ToString(a.AllocationId), aws.ToString(a.PublicIp)
			}
			n.Address.Phase = "releasing"
			r.Nodes[t.Name] = n
			if err = save(); err != nil {
				return
			}
			_, err = c.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: a.AllocationId, NetworkBorderGroup: aws.String(p.Network.AWS.Region)}, func(o *ec2.Options) { o.RetryMaxAttempts = 1 })
			if err != nil {
				return result, fmt.Errorf("release %s; resume reconciles address absence: %w", t.Name, err)
			}
			if err = verifyAddressReleased(ctx, c, n.Address.AllocationID); err != nil {
				return
			}
		}
		n.Address.Phase = "released"
		r.Nodes[t.Name] = n
		if err = save(); err != nil {
			return
		}
	}
	r.Phase = "addresses-released"
	r.LastError = ""
	err = save()
	return
}
