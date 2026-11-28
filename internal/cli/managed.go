package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/dashpay/dash-network-go/internal/files"
	"github.com/dashpay/dash-network-go/internal/journal"
	"github.com/dashpay/dash-network-go/internal/managed"
	"github.com/dashpay/dash-network-go/internal/release"
	"github.com/dashpay/dash-network-go/internal/rollout"
	"github.com/dashpay/dash-network-go/internal/transport"
)

type claimReleaser interface {
	Release(context.Context, managed.Fleet, string) error
}

// unlock reports the claim it released the way every other managed command
// reports its result: to --out when given, otherwise to standard output.
// Nothing is reported for a claim that was not released.
func unlock(ctx context.Context, store claimReleaser, f managed.Fleet, owner string, out io.Writer, output string) error {
	if e := store.Release(ctx, f, owner); e != nil {
		return e
	}
	return emit(out, output, struct {
		Network       string `json:"network"`
		ReleasedOwner string `json:"releasedOwner"`
	}{f.Metadata.Name, owner})
}

func runManaged(ctx context.Context, args []string, out, stderr io.Writer) error {
	command := args[0]
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var manifestPath, snapshotPath, planPath, key, hosts, profile, output, confirm, scope, operation, choicesPath, expectedOwner string
	var timeout, window, ready time.Duration
	var stopped bool
	var source, selectedNodes, migrationPath, miners string
	var concurrency int
	var pauseMining bool
	if command == "managed-plan" || command == "managed-enroll" {
		fs.StringVar(&selectedNodes, "nodes", "", "comma-separated explicit target names; omitted means whole fleet")
	}
	if command == "managed-join-profile" {
		fs.StringVar(&source, "source", "", "exact existing source node name; public chain parameters only")
	}
	fs.StringVar(&profile, "profile", "", "AWS profile; omit for OIDC")
	fs.StringVar(&output, "out", "", "new private JSON output")
	fs.DurationVar(&timeout, "timeout", 60*time.Minute, "bounded operation deadline")
	fs.DurationVar(&window, "observation-window", 4*time.Minute, "health observation gap; longer than the network's idle block interval")
	switch command {
	case "managed-import", "managed-operation", "managed-unlock", "managed-join-profile":
		fs.StringVar(&manifestPath, "manifest", "", "explicit existing-network JSON manifest")
	case "managed-enroll", "managed-plan", "managed-doctor":
		fs.StringVar(&snapshotPath, "snapshot", "", "complete existing-state snapshot")
	case "managed-deploy", "managed-upgrade":
		fs.StringVar(&planPath, "plan", "", "reviewed existing-workload operation plan")
		fs.DurationVar(&ready, "ready-timeout", 60*time.Minute, "how long an upgraded node may take to serve again (a new Core may migrate its indexes on first start)")
	default:
		return errors.New("unknown managed command")
	}
	needsSSH := command != "managed-plan" && command != "managed-operation" && command != "managed-unlock"
	if needsSSH {
		fs.StringVar(&key, "ssh-key", "", "private SSH identity")
		fs.StringVar(&hosts, "known-hosts", "", "independently trusted instance-scoped host keys")
	}
	if command == "managed-enroll" || command == "managed-deploy" || command == "managed-upgrade" {
		fs.StringVar(&confirm, "confirm", "", "exact snapshot/plan ID")
	}
	if command == "managed-plan" {
		fs.IntVar(&concurrency, "concurrency", 1, "maximum simultaneous node replacements (1-16)")
		fs.BoolVar(&pauseMining, "pause-mining", false, "pause the explicit miners, automatically resume on completion or failure")
		fs.StringVar(&miners, "miners", "", "comma-separated exact owned mining targets")
		fs.StringVar(&migrationPath, "migration", "", "reviewed legacy-testnet-v5 policy JSON; supports readinessDriven/miners/fleetMiningPause/canaries; requires core,drive,tenderdash,dapi scope")
		fs.StringVar(&scope, "scope", "platform", "component names (comma separated), platform or all")
		fs.StringVar(&operation, "operation", "upgrade", "deploy (same-image restoration) or upgrade")
		fs.StringVar(&choicesPath, "images", "", "JSON component to image candidate map; omitted components retain exact existing images")
	}
	if command == "managed-unlock" {
		fs.StringVar(&expectedOwner, "expected-owner", "", "exact failed runner ID")
		fs.BoolVar(&stopped, "confirm-runner-stopped", false, "old runner and remote operations are stopped")
	}
	if e := fs.Parse(args[1:]); e != nil {
		if errors.Is(e, flag.ErrHelp) {
			return nil
		}
		return e
	}
	var targets []string
	if selectedNodes != "" {
		targets = strings.Split(selectedNodes, ",")
	}
	healthOperation := command == "managed-doctor" || command == "managed-upgrade" || command == "managed-deploy"
	if fs.NArg() != 0 || timeout <= 0 || window <= 0 || (ready <= 0 && planPath != "") || (healthOperation && window >= timeout) {
		return errors.New("named arguments and positive bounded observation/timeout required")
	}
	if needsSSH && (key == "" || hosts == "") {
		return errors.New("--ssh-key and --known-hosts required")
	}
	var f managed.Fleet
	var s managed.Snapshot
	var p managed.Plan
	if manifestPath != "" {
		if e := files.ReadJSON(manifestPath, &f); e != nil {
			return e
		}
	} else if snapshotPath != "" {
		if e := files.ReadJSON(snapshotPath, &s); e != nil {
			return e
		}
		if e := s.Validate(); e != nil {
			return e
		}
		f = s.Fleet
	} else if planPath != "" {
		if e := files.ReadJSON(planPath, &p); e != nil {
			return e
		}
		if e := p.Validate(); e != nil {
			return e
		}
		s = p.Snapshot
		f = s.Fleet
	} else {
		return errors.New("explicit --manifest, --snapshot or --plan required")
	}
	if e := f.Validate(); e != nil {
		return e
	}
	if command == "managed-enroll" && confirm != s.ID {
		return errors.New("--confirm must equal reviewed snapshot ID; no AWS/SSH calls made")
	}
	if command == "managed-deploy" || command == "managed-upgrade" {
		if confirm != p.ID || strings.TrimPrefix(command, "managed-") != p.Operation {
			return errors.New("operation/confirmation does not match reviewed plan; no AWS/SSH calls made")
		}
	}
	if command == "managed-unlock" && (!stopped || expectedOwner == "") {
		return errors.New("exact owner and stopped-runner assertion required")
	}
	if output != "" {
		if _, e := os.Lstat(output); !os.IsNotExist(e) {
			return errors.New("output already exists or cannot be inspected")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	opts := []func(*config.LoadOptions) error{config.WithRegion(f.Region)}
	if profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}
	cfg, e := config.LoadDefaultConfig(ctx, opts...)
	if e != nil {
		return e
	}
	identity, cloud := sts.NewFromConfig(cfg), ec2.NewFromConfig(cfg)
	if e = managed.VerifyCloud(ctx, f, identity, cloud); e != nil {
		return e
	}
	var remote managed.Backend
	if needsSSH {
		ssh, e := transport.NewSSH(f.Access.User, key, hosts)
		if e != nil {
			return e
		}
		remote = managed.Remote{SSH: ssh}
	}
	if command == "managed-join-profile" {
		for _, target := range f.Targets {
			if target.Name == source {
				observed, err := remote.Call(ctx, managed.Request{Fleet: f, FleetID: f.Authority(), Target: target, Action: "join-profile"})
				if err != nil {
					return err
				}
				if observed.Join == nil {
					return errors.New("source did not return a chain contract")
				}
				if err = observed.Join.Validate(); err != nil {
					return err
				}
				return emit(out, output, observed.Join)
			}
		}
		return errors.New("--source must name an explicit Core target in the manifest")
	}
	if command == "managed-import" {
		s = managed.Observe(ctx, f, remote, 0)
		if e = emit(out, output, s); e != nil {
			return e
		}
		return s.Complete()
	}
	if command == "managed-doctor" {
		h, e := managed.Doctor(ctx, s, remote, window, func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		})
		if e != nil {
			return e
		}
		if e = emit(out, output, h); e != nil {
			return e
		}
		if !h.Healthy {
			return errors.New("managed health gate failed; all targets retained in report")
		}
		return nil
	}
	store := managed.Dynamo{Client: dynamodb.NewFromConfig(cfg), Table: f.StateTable}
	if e = store.Verify(ctx, f); e != nil {
		return e
	}
	if command == "managed-operation" {
		r, owner, e := store.Read(ctx, f)
		if e != nil {
			return e
		}
		return emit(out, output, struct {
			Record managed.Record `json:"record"`
			Owner  string         `json:"owner"`
		}{r, owner})
	}
	if command == "managed-unlock" {
		return unlock(ctx, store, f, expectedOwner, out, output)
	}
	if command == "managed-plan" {
		record, owner, e := store.Read(ctx, f)
		if errors.Is(e, journal.ErrNotFound) {
			e = nil
			record.Phase = "enrolled"
		}
		if e != nil {
			return e
		}
		if owner != "" || (record.Phase != "enrolled" && record.Phase != "complete") {
			return errors.New("finish/recover current operation before planning")
		}
		choices := map[string]string{}
		if choicesPath != "" {
			if e = files.ReadJSON(choicesPath, &choices); e != nil {
				return e
			}
		}
		if operation == "deploy" && len(choices) > 0 {
			return errors.New("deploy restores existing images; use upgrade for version changes")
		}
		images, e := managed.ResolveSelected(ctx, s, scope, choices, targets, release.Registry{})
		if e != nil {
			return e
		}
		if migrationPath != "" {
			if choices["drive"] == "" || choices["dapi"] == "" {
				return errors.New("migration needs explicit target-release Drive and DAPI images")
			}
			if choices["core"] != "" {
				return errors.New("migration preserves Core; omit its image override")
			}
			for _, target := range f.Targets {
				if images[target.Name]["core"] == "" {
					continue
				}
				digests := s.Nodes[target.Name].Components["core"].Digests
				if len(digests) == 0 {
					return errors.New("migration needs a captured immutable Core image")
				}
				images[target.Name]["core"] = digests[0]
			}
		}
		p, e = managed.BuildSelected(s, operation, scope, record.OperationID, images, targets, time.Now())
		if e != nil {
			return e
		}
		if explicitFlag(fs, "concurrency") || concurrency != 1 || pauseMining || miners != "" {
			var names []string
			if miners != "" {
				names = strings.Split(miners, ",")
			}
			if e = p.WithRollout(rollout.Options{Concurrency: concurrency, PauseMining: pauseMining, Miners: names}); e != nil {
				return e
			}
		}
		if migrationPath != "" {
			var migration managed.Migration
			if e = files.ReadJSON(migrationPath, &migration); e != nil {
				return e
			}
			if e = p.WithMigration(migration); e != nil {
				return e
			}
		}
		return emit(out, output, p)
	}
	var ownerBytes [16]byte
	if _, e = rand.Read(ownerBytes[:]); e != nil {
		return e
	}
	owner := hex.EncodeToString(ownerBytes[:])
	fmt.Fprintln(stderr, "runner:", owner)
	runner := managed.Runner{Targets: targets, Identity: identity, Cloud: cloud, Store: store, Remote: remote, Owner: owner, Window: window, ReadyTimeout: ready, Progress: func(s string) { fmt.Fprintln(stderr, s) }}
	var record managed.Record
	if command == "managed-enroll" {
		record, e = runner.Enroll(ctx, s)
	} else {
		record, e = runner.Execute(ctx, p)
	}
	if e != nil {
		return fmt.Errorf("%w; inspect managed-operation and resume the same artifact; no reset or automatic rollback", e)
	}
	return emit(out, output, record)
}
