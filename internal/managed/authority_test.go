package managed

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAuthorityIgnoresTargetsAndDisplayMetadata(t *testing.T) {
	s, _, _, _ := setup(t)
	f := clone(s.Fleet)
	f.Targets = f.Targets[:3]
	f.Metadata.DisplayName = "Renamed"
	f.Metadata.Description = "edited from the console"
	if f.Authority() != s.Fleet.Authority() || f.ID() == s.Fleet.ID() {
		t.Fatal("authority must ignore targets/display metadata while ID binds them")
	}
	f.StateTable = "other-table"
	if f.Authority() == s.Fleet.Authority() {
		t.Fatal("authority must bind the journal scope")
	}
}

// A discovered second seed joins an already enrolled network without
// orphaning the journal or re-enrolling existing targets.
func TestEnrolledFleetGainsTargetAndEnrollsOnlyNewcomer(t *testing.T) {
	s, r, m, b := setup(t)
	enroll(t, s, r)
	grown := clone(s.Fleet)
	seed := Target{Name: "seed-2", InstanceID: "i-000000000000000a2", Address: "192.0.2.102", Architecture: "amd64", Role: "seed", Containers: map[string]string{"tenderdash": "tenderdash"}}
	grown.Targets = append(grown.Targets, seed)
	o := clone(b.nodes["validator-01"])
	o.InstanceID = seed.InstanceID
	o.Components = map[string]Container{"tenderdash": o.Components["tenderdash"]}
	b.nodes[seed.Name] = o
	r.Cloud = &cloud{f: grown}
	ctx, cancel := deadline()
	defer cancel()
	fresh := Observe(ctx, grown, b, 0)
	if e := fresh.Complete(); e != nil {
		t.Fatal(e)
	}
	b.calls = nil
	record, e := r.Enroll(ctx, fresh)
	if e != nil {
		t.Fatal(e)
	}
	enrolls := 0
	for _, q := range b.calls {
		if q.Action == "enroll" {
			enrolls++
			if q.Target.Name != "seed-2" {
				t.Fatalf("re-enrolled %s", q.Target.Name)
			}
		}
		if q.FleetID != grown.Authority() {
			t.Fatal("request not bound to network authority")
		}
	}
	if enrolls != 1 || !record.IsEnrolled(seed) || record.SnapshotID != fresh.ID || m.owner != "" {
		t.Fatalf("growth enrollment: %d %+v", enrolls, record)
	}
	p, e := BuildSelected(fresh, "upgrade", "tenderdash", record.OperationID, selectedPins(fresh, "seed-2", "tenderdash", "c"), []string{"seed-2"}, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if _, e = r.Execute(ctx, p); e != nil {
		t.Fatal(e)
	}
}

func TestReplacedInstanceUnderSameNameIsNotEnrolled(t *testing.T) {
	s, r, _, b := setup(t)
	enroll(t, s, r)
	moved := clone(s.Fleet)
	moved.Targets[0].InstanceID = "i-0000000000000ffff"
	o := b.nodes[moved.Targets[0].Name]
	o.InstanceID = moved.Targets[0].InstanceID
	b.nodes[moved.Targets[0].Name] = o
	r.Cloud = &cloud{f: moved}
	ctx, cancel := deadline()
	defer cancel()
	fresh := Observe(context.Background(), moved, b, 0)
	name := moved.Targets[0].Name
	p, e := BuildSelected(fresh, "upgrade", "dapi", "", selectedPins(fresh, name, "dapi", "d"), []string{name}, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if _, e = r.Execute(ctx, p); e == nil || !strings.Contains(e.Error(), "enrollment") {
		t.Fatalf("replacement inherited enrollment: %v", e)
	}
	r.Targets = []string{name}
	record, e := r.Enroll(ctx, fresh)
	if e != nil || !record.IsEnrolled(moved.Targets[0]) {
		t.Fatalf("replacement enrollment: %v %+v", e, record)
	}
}

// A record written before instances were pinned enrolled names alone. Adding
// one target to such a network used to pin only the newcomer, and with that
// un-enroll every target enrolled before it.
func TestEnrollingANewcomerKeepsTargetsEnrolledBeforeInstancesWerePinned(t *testing.T) {
	s, r, m, b := setup(t)
	enroll(t, s, r)
	m.r.Instances = nil
	grown := clone(s.Fleet)
	seed := Target{Name: "seed-2", InstanceID: "i-000000000000000a2", Address: "192.0.2.102", Architecture: "amd64", Role: "seed", Containers: map[string]string{"tenderdash": "tenderdash"}}
	grown.Targets = append(grown.Targets, seed)
	o := clone(b.nodes["validator-01"])
	o.InstanceID = seed.InstanceID
	o.Components = map[string]Container{"tenderdash": o.Components["tenderdash"]}
	b.nodes[seed.Name] = o
	r.Cloud = &cloud{f: grown}
	ctx, cancel := deadline()
	defer cancel()
	fresh := Observe(ctx, grown, b, 0)
	if e := fresh.Complete(); e != nil {
		t.Fatal(e)
	}
	r.Targets = []string{seed.Name}
	b.calls = nil
	record, e := r.Enroll(ctx, fresh)
	if e != nil {
		t.Fatal(e)
	}
	for _, q := range b.calls {
		if q.Action == "enroll" && q.Target.Name != seed.Name {
			t.Fatal("re-enrolled", q.Target.Name)
		}
	}
	for _, target := range grown.Targets {
		if !record.IsEnrolled(target) || !m.r.IsEnrolled(target) {
			t.Fatal("no longer enrolled:", target.Name)
		}
	}
	// And still by instance: a replacement under an old name is not enrolled.
	replaced := grown.Targets[0]
	replaced.InstanceID = "i-0000000000000ffff"
	if record.IsEnrolled(replaced) {
		t.Fatal("replacement inherited an enrollment by name")
	}
	r.Targets = nil
	name := grown.Targets[0].Name
	p, e := BuildSelected(fresh, "upgrade", "dapi", "", selectedPins(fresh, name, "dapi", "d"), []string{name}, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if _, e = r.Execute(ctx, p); e != nil {
		t.Fatal("a target enrolled before the newcomer cannot be operated:", e)
	}
}

// The console enrolls before every operation. Doing so after a finished one
// used to mark the record "enrolled", and the finished plan then replayed as
// an unfinished operation: staging and applying again instead of reading.
func TestEnrollingAgainLeavesAFinishedOperationFinished(t *testing.T) {
	s, r, m, b := setup(t)
	enroll(t, s, r)
	p, e := Build(s, "upgrade", "tenderdash", "", pins(s, "tenderdash", "b"), time.Now())
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := deadline()
	defer cancel()
	if _, e = r.Execute(ctx, p); e != nil {
		t.Fatal(e)
	}
	fresh := Observe(ctx, s.Fleet, b, 0)
	record, e := r.Enroll(ctx, fresh)
	if e != nil || record.Phase != "complete" || m.r.Phase != "complete" || record.OperationID != p.ID {
		t.Fatal(e, record.Phase, m.r.Phase)
	}
	b.calls = nil
	if record, e = r.Execute(ctx, p); e != nil || record.Phase != "complete" {
		t.Fatal(e, record.Phase)
	}
	for _, q := range b.calls {
		if q.Action != "observe" {
			t.Fatal("the replay of a finished plan changed a host:", q.Action, q.Target.Name)
		}
	}
	// A new operation is still planned against the finished one.
	next, e := Build(fresh, "upgrade", "dapi", p.ID, pins(fresh, "dapi", "c"), time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if record, e = r.Execute(ctx, next); e != nil || record.OperationID != next.ID {
		t.Fatal(e)
	}
}

// claimChange is a journal in which another runner changes the record between
// the unlocked read and the claim.
type claimChange struct {
	*memory
	change func(*Record)
}

func (s *claimChange) Acquire(ctx context.Context, f Fleet, snapshot Snapshot, owner string) (Record, error) {
	s.change(&s.memory.r)
	return s.memory.Acquire(ctx, f, snapshot, owner)
}

// Enrollment is judged on the record the claim returned. A rollout names its
// miners, which no later check covers: they are complete from the start.
func TestExecuteChecksEnrollmentOnTheClaimedRecord(t *testing.T) {
	for _, name := range []string{"validator-25", "miner-1"} {
		p, r, b := oneValidatorRollout(t, "validator-25")
		m := r.Store.(*memory)
		r.Store = &claimChange{memory: m, change: func(record *Record) { record.Enrolled[name] = false }}
		ctx, cancel := deadline()
		_, e := r.Execute(ctx, p)
		cancel()
		if e == nil || !strings.Contains(e.Error(), "finish explicit enrollment first") || m.owner != "" {
			t.Fatal(name, e, m.owner)
		}
		for _, q := range b.calls {
			if q.Action != "observe" {
				t.Fatal("changed a host that is not enrolled:", q.Action, q.Target.Name)
			}
		}
	}
}
