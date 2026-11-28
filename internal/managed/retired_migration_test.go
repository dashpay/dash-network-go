package managed

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dash-network-go/internal/transport"
)

// What the retired legacy testnet v5 migration left behind in stored files
// and in the journal, and what this engine does with each of them.

func strict(raw string, out any) error {
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out)
}

// A plan file made for the migration still reads, with every field its policy
// ever had, and is refused for what it is. Before, the first thing such a plan
// failed on was its recipe: "managed plan altered or executor recipe changed".
func TestPlanThatCarriesTheRetiredMigrationIsRefusedByName(t *testing.T) {
	p, r, b := testnetFixture(t)
	enroll(t, p.Snapshot, r)
	raw, _ := json.Marshal(p)
	stored := strings.Replace(string(raw), `{`, `{"migration":{"kind":"legacy-testnet-v5","epochStart":"2026-10-15T16:00:00Z","readinessDriven":true,"miners":["miner-1","miner-2"],"fleetMiningPause":true,"canaries":["validator-02","validator-04"]},`, 1)
	var q Plan
	if err := strict(stored, &q); err != nil {
		t.Fatal("a stored migration plan no longer decodes:", err)
	}
	if q.Migration == nil || q.Migration.Kind != LegacyTestnetV5 || q.Migration.EpochStart.IsZero() || len(q.Migration.Canaries) != 2 || len(q.Migration.Miners) != 2 {
		t.Fatalf("policy lost in decoding: %+v", q.Migration)
	}
	for name, id := range map[string]string{"with the ID it was stored under": q.ID, "with the ID of its content": func() string { c := q; c.ID = ""; return hash(c) }()} {
		q.ID = id
		if err := q.Validate(); !errors.Is(err, errMigrationRetired) || !strings.Contains(err.Error(), "retired") {
			t.Fatal(name, err)
		}
		b.calls = nil
		ctx, c := deadline()
		_, err := r.Execute(ctx, q)
		c()
		if !errors.Is(err, errMigrationRetired) || len(b.calls) != 0 {
			t.Fatal(name, "reached a host or the journal:", err, len(b.calls))
		}
	}
	// The same plan without the policy is an ordinary plan.
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

// The journal of a network that was migrated. Its fields are the ones every
// operation writes, so a record the fleet migration finished is the record of
// a finished operation, and the next ordinary plan follows it.
func TestJournalOfAFinishedMigrationIsFollowedByAnOrdinaryPlan(t *testing.T) {
	s, r, m, b := setup(t)
	enroll(t, s, r)
	migration := h64("the fleet migration of 2026-10-15")
	value := map[string]any{"fleetId": s.Fleet.Authority(), "snapshotId": s.ID, "revision": m.r.Revision, "enrolled": m.r.Enrolled, "instances": m.r.Instances,
		"operationId": migration, "phase": "complete", "completed": m.r.Enrolled, "miningPhase": "resumed"}
	data, _ := json.Marshal(value)
	item := key(s.Fleet)
	item["Kind"], item["FleetID"], item["Data"], item["Revision"] = str("ExistingNetwork"), str(s.Fleet.Authority()), str(string(data)), num(m.r.Revision)
	record, err := decode(s.Fleet, item)
	if err != nil || record.OperationID != migration || record.MiningPhase != "resumed" || record.Validate(s.Fleet) != nil {
		t.Fatal("journal of a migrated network refused:", err)
	}
	m.r = record
	p, err := Build(s, "upgrade", "tenderdash", migration, pins(s, "tenderdash", "b"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := deadline()
	defer c()
	if result, err := r.Execute(ctx, p); err != nil || result.Phase != "complete" || result.OperationID != p.ID || result.MiningPhase != "" {
		t.Fatal(err, result.Phase, result.MiningPhase)
	}
	for _, q := range b.calls {
		if q.Migration != nil {
			t.Fatal("an ordinary request carried a migration policy:", q.Action)
		}
	}
}

// One it left unfinished names an operation no engine can resume. It decodes
// and reads as what it is: nothing is planned or changed on top of it, and
// its own plan is refused by name. Neither Testnet nor moutai holds one.
func TestJournalOfAnUnfinishedMigrationIsNotBuiltUpon(t *testing.T) {
	s, r, m, b := setup(t)
	enroll(t, s, r)
	migration := h64("an interrupted fleet migration")
	current := s.Fleet.Targets[2].Name
	completed := map[string]bool{}
	for _, target := range s.Fleet.Targets {
		completed[target.Name] = target.Name < current
	}
	value := map[string]any{"fleetId": s.Fleet.Authority(), "snapshotId": s.ID, "revision": m.r.Revision, "enrolled": m.r.Enrolled, "instances": m.r.Instances,
		"operationId": migration, "phase": "interrupted", "current": current, "completed": completed, "miningPhase": "resuming", "lastError": "node migration-epoch-window: exit status 1"}
	data, _ := json.Marshal(value)
	var record Record
	if err := strict(string(data), &record); err != nil || record.Validate(s.Fleet) != nil || record.Current != current {
		t.Fatal(err, record.Validate(s.Fleet))
	}
	m.r = record
	p, err := Build(s, "upgrade", "tenderdash", migration, pins(s, "tenderdash", "b"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	b.calls = nil
	ctx, c := deadline()
	defer c()
	if _, err = r.Execute(ctx, p); err == nil || !strings.Contains(err.Error(), "unfinished operation") {
		t.Fatal("planned on top of an unfinished migration:", err)
	}
	for _, q := range b.calls {
		if q.Action != "observe" {
			t.Fatal("host changed:", q.Action)
		}
	}
	if m.r.OperationID != migration || m.r.Phase != "interrupted" || m.owner != "" {
		t.Fatal("journal changed or left claimed", m.r.Phase, m.owner)
	}
}

// A host's migration receipt used to stand in for the files it had rewritten.
// Stored observations that carry one still decode; it proves nothing now.
func TestMigrationReceiptStillDecodesAndIsNoLongerAuthority(t *testing.T) {
	p, _, _ := testnetFixture(t)
	target := p.Snapshot.Fleet.Targets[0]
	base := p.Snapshot.Nodes[target.Name]
	raw, _ := json.Marshal(base)
	stored := strings.Replace(string(raw), `{`, `{"migration":{"operationId":"`+p.ID+`","before":"`+base.FilesHash+`","after":"`+h64("migrated")+`"},`, 1)
	var o Observation
	if err := strict(stored, &o); err != nil || o.Migration == nil || o.Migration.Before != base.FilesHash {
		t.Fatal("a stored observation with a receipt no longer decodes:", err)
	}
	if !samePlannedIdentity(base, base, o, target, &p) {
		t.Fatal("unchanged files refused because of a receipt")
	}
	o.FilesHash = o.Migration.After
	if samePlannedIdentity(base, base, o, target, &p) {
		t.Fatal("a receipt vouched for changed files")
	}
}

type sshFunc func(command, input string) ([]byte, error)

func (f sshFunc) Run(_ context.Context, _ transport.Endpoint, command, input string) ([]byte, error) {
	return f(command, input)
}

// The miner lease keeps the wire name of the migration it was written for.
// Only mining calls may carry it: a replacement that did would be the retired
// migration, and is refused before it reaches a host.
func TestOnlyMiningCallsCarryTheLeasePolicyToAHost(t *testing.T) {
	p, _, _ := pausingFixture(t)
	var sent []Request
	remote := Remote{SSH: sshFunc(func(_, input string) ([]byte, error) {
		var q Request
		if err := json.Unmarshal([]byte(input), &q); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, q)
		return json.Marshal(Observation{InstanceID: q.Target.InstanceID})
	})}
	ctx, c := deadline()
	defer c()
	policy := p.miningPolicy()
	if policy == nil || policy.Kind != "legacy-testnet-v5" || !policy.ReadinessDriven || !policy.FleetMiningPause || len(policy.Miners) != 2 {
		t.Fatalf("lease policy changed on the wire: %+v", policy)
	}
	var miner, validator Target
	for _, target := range p.Snapshot.Fleet.Targets {
		if target.Name == "miner-1" {
			miner = target
		}
		if target.Name == "validator-01" {
			validator = target
		}
	}
	before := p.Snapshot.Nodes[miner.Name]
	for _, action := range []string{"mining_pause", "mining_status", "mining_renew", "mining_resume"} {
		q := request(p.Snapshot.Fleet, miner, action)
		q.Operation, q.OperationID, q.Migration, q.Expected = p.Operation, p.ID, policy, &before
		if _, err := remote.Call(ctx, q); err != nil {
			t.Fatal(action, err)
		}
	}
	if len(sent) != 4 || sent[0].Migration == nil || sent[0].Migration.Kind != LegacyTestnetV5 {
		t.Fatal("mining calls did not carry the lease policy", len(sent))
	}
	wire, _ := json.Marshal(sent[0].Migration)
	if !strings.Contains(string(wire), `"kind":"legacy-testnet-v5"`) || !strings.Contains(string(wire), `"readinessDriven":true`) || !strings.Contains(string(wire), `"miners":["miner-1","miner-2"]`) || !strings.Contains(string(wire), `"fleetMiningPause":true`) {
		t.Fatal("lease policy changed on the wire:", string(wire))
	}
	sent = nil
	before = p.Snapshot.Nodes[validator.Name]
	for _, action := range []string{"stage", "apply", "admit"} {
		q := request(p.Snapshot.Fleet, validator, action)
		q.Operation, q.OperationID, q.Expected, q.Pins = p.Operation, p.ID, &before, p.Images[validator.Name]
		if action != "admit" {
			if _, err := remote.Call(ctx, q); err != nil {
				t.Fatal(action, "refused without a policy:", err)
			}
		}
		q.Migration = policy
		if _, err := remote.Call(ctx, q); err == nil {
			t.Fatal(action, "sent to a host")
		}
	}
	if len(sent) != 2 {
		t.Fatal("a replacement carried the lease policy to a host", len(sent))
	}
}
