# Existing Moutai and managed testnet workloads

Both networks are intended to support deployment, upgrades and operator recovery.
Only the public dashboard and discovery are read-only. The `managed-*` path
operates existing, explicitly selected EC2/Docker workloads without requiring
that the native devnet creator originally made them.

## Implemented boundary

- `managed-import`: authenticated AWS/SSH/IMDS inspection; exports public workload
  fingerprints and chain/consensus/DAPI facts to a **private** snapshot. No host
  enrollment, state table write, image pull, configuration write or restart.
- `managed-enroll`: confirms the exact snapshot, takes the network journal claim
  and creates private host recovery definitions. Existing containers, keys,
  databases and original Dashmate/Compose files remain untouched.
- `managed-plan`: resolves candidates once to architecture-specific digests and
  binds original state, network, targets, component scope and previous operation.
- `managed-upgrade`: stages artifacts on up to 16 hosts concurrently, then
  withdraws one selected host at a time (or, when the plan binds
  `--concurrency`, one journaled batch at a time; see
  [Reviewed rollout controls](upgrades.md#reviewed-rollout-controls));
  preserves unselected workloads, configuration and existing mounts. Whole-fleet
  health, protocol, identities and quorum availability gate further withdrawals.
  Once the upgrade is complete, each host it pinned images for removes the
  images earlier upgrades left there (see [Images after an upgrade](#images-after-an-upgrade)).
- `managed-deploy`: starts captured, stopped workloads with the **same images**.
  This is existing-state deployment/recovery, **not new-node provisioning**.
  Restoring stopped hosts does not wait for fleet quorum between each start; the
  final full-fleet health gate still must pass. A version change uses `upgrade`.
- `managed-doctor`, `managed-operation`, `managed-unlock`: independent current
  health, shared recovery state and exact-owner stopped-runner claim release.

Scopes are `core`, `platform`, `tenderdash`, and `all`. Platform scope preserves
Core and the Dashmate helper; it selects Drive, Tenderdash, DAPI and gateway where
present. Ancillary rate-limit/metrics/Tor containers are preserved, not recreated.
Seed-only Tenderdash containers are explicit targets, not silently omitted.

New **Core fullnode** allocations can join testnet or Moutai through the separate
[existing-chain join path](join-existing-chain.md). They never copy validator
identities, mine, register collateral, or silently expand this managed fleet.

The [legacy testnet v5 migration](legacy-testnet-v5.md) (the Core 24 / Platform
4.1 → 5 runtime configuration delta) is **retired**: it ran once, on 2026-10-15,
and the engine can neither plan nor resume it. A stored plan that carries its
policy is refused by name, and a host that still holds its finished
`operation.json` is treated as a host after any finished operation. One thing
of it is in daily use: the miner lease behind `--pause-mining`, which keeps the
wire name `legacy-testnet-v5`.

**Not implemented:** adding/registering additional existing-network validators,
general configuration/schema/protocol migration, resets, automatic downgrade or abandoning
an unfinished operation. These remain requirements/adapter work, not claims hidden
behind the word "deploy". Existing executors and the dashboard must expose these
capability limits honestly.

## Explicit manifest and trust

See [existing-network example](../examples/existing-network.json). Declare the
exact AWS account, region, network tag, existing journal table, SSH access and
instance/container bindings. Select only DCG-managed resources: public testnet as
a whole is not ours to deploy/reset. An unknown/replaced instance, wrong network
label, stale address, missing host key or unreachable target blocks management.

The journal uses the same `account/region/network` key as native deployments and
conditional, non-expiring owner/revision claims. Use **one shared table per
managed authority domain**—separate tables would not exclude competing runners.
A native-create record cannot be silently converted into an existing-network
record.

Journal records and host `owner.json` markers bind to the network **authority**
(API version, name, chain, account, region, tag key and journal table), not to
the exact target list or display metadata. Snapshots and plans still bind the
exact fleet. A manifest may therefore gain targets (for example a newly
discovered second seed) or replace an instance: new or replaced targets start
unenrolled, and `managed-enroll` on an already enrolled network enrolls only
those targets, keeping the previous operation ID for the next plan. Each
enrollment pins the instance ID, so a replacement under the same name must be
enrolled before it can be operated. A record written before instances were
pinned keeps every target it enrolled by name: the first later enrollment pins
each of them to the instance the manifest names then. Enrolling after a
finished operation leaves it finished, so its plan still replays read-only.
A plan is refused unless every target it changes and every miner it pauses is
enrolled in the record its own claim returned.

Host keys must be independently verified and stored under the existing CLI alias
`<instance-id>.<region>.<account-id>.dashnet`. Reusing a verified key from an existing
operation is supported; blindly accepting `ssh-keyscan` output is not enrollment.
An expired/reused public IP must not inherit another instance's trust.

## Human command sequence

```sh
# Read-only: preserve every intended target, including unknown failures.
dashnet managed-import --manifest existing.json \
  --ssh-key /secure/key --known-hosts /secure/known_hosts --profile OPS \
  --out snapshot.json

# Explicit cutover into management; no service restart.
dashnet managed-enroll --snapshot snapshot.json --confirm SNAPSHOT_ID \
  --ssh-key /secure/key --known-hosts /secure/known_hosts --profile OPS \
  --out enrolled.json

# candidates.json: e.g. {"tenderdash":"dashpay/tenderdash:VERSION"}.
# Omitted selected components keep their captured immutable image.
dashnet managed-plan --snapshot snapshot.json --operation upgrade \
  --scope tenderdash --images candidates.json --profile OPS --out change.json

dashnet managed-upgrade --plan change.json --confirm PLAN_ID \
  --ssh-key /secure/key --known-hosts /secure/known_hosts --profile OPS \
  --observation-window 4m --ready-timeout 60m --timeout 110m --out upgraded.json

dashnet managed-doctor --snapshot snapshot.json \
  --ssh-key /secure/key --known-hosts /secure/known_hosts --profile OPS \
  --observation-window 4m --timeout 10m --out health.json
```

Take a fresh `managed-import` snapshot before planning a later operation so its
source container IDs/pins reflect the current state. Preserve the original
snapshot and exact plan/binary for an interrupted operation. A separate
`managed-plan --operation deploy` takes no image overrides and is executed with
`managed-deploy`; it restores previously captured containers after an intended
stop. It cannot bootstrap an uncaptured empty machine.

## Images after an upgrade

A replacement takes an image out of service and leaves it on the host's disk.
Nothing else removes it, so a node that is upgraded often fills its disk with
versions nothing runs: on the testnet evonodes in December 2026 that was 4 to
8 GB a node, 52 to 67 images against 9 in use, enough to keep 50 GB roots at
their 80% alarm.

When a `managed-upgrade` is complete and journaled so, the runner asks every
host the plan pinned images for to retire them (the host worker's `retire`
action). The host removes an image only when all of this holds:

- no container on the host uses it, running or stopped;
- a registry can give it back: it has a digest. An image built or loaded on
  the host has none and is left;
- every name it has is in a repository the upgrade names: one it pinned an
  image of, or the one a replaced container was created from. An image
  somebody also tagged under another name, an image known only under a mirror,
  an image of a component the upgrade did not touch, and an image of another
  repository altogether are left alone;
- it is neither an image this upgrade put in service nor one it replaced. What
  was just replaced stays, so going one step back needs no pull.

So "left by earlier upgrades" means: any unused image of those repositories
that a registry still has. One somebody pulled by hand into such a repository
and runs nothing from goes as well, and can be pulled again.

Removal is never forced: an image Docker will not let go of is left and
counted. A host gives itself one minute and stops asking a daemon that stops
answering; what is still there is counted as left, and the next completed
upgrade continues. The host answers with how many images went, how many were
left and what the disk gained (measured on the filesystem, which the node's
data shares, so approximate), and the runner reports one line per host:

```
managed images hp-masternode-17: 6 removed, 0 left, about 5211 MB freed
```

Retiring cannot fail or reopen an upgrade; it only reports:

- `left in place: <reason>`: the host refused and removed nothing (it is busy
  with another call, or this upgrade is not complete on it).
- `not confirmed: <reason>`: the host could not be reached, or did not answer
  within two minutes. A host that had started carries on by itself for the
  rest of its minute, so some images may be gone all the same.

Hosts are asked up to sixteen at a time, whatever the plan's rollout
concurrency, since no service is touched. The network's claim is held while
they are, for ten minutes at most, so a plan made right after an upgrade may
have to wait that long; a runner killed in that window leaves the claim to
`managed-unlock`, as one killed during the upgrade does.

A deployment retires nothing (it replaces no image). Neither does a plan that
was reviewed under the preceding recipe: it was reviewed as an operation that
removes nothing.

Not covered: images of repositories no upgrade names any more (a component
that was renamed or dropped) stay until someone removes them by hand.

## What is preserved, and where secrets stay

The adapter reads Docker's effective configuration, not a guessed common Compose
file. Testnet's sidecars and historical per-service Compose overlays differ from
Moutai's layout. Commands/environment, labels, restart policy, port bindings,
network attachment/aliases and realized mounts are captured on the owning host.
All existing named **and anonymous** data volumes retain their exact sources.
No delete-volume flag is used. Configuration/identity/certificate contents never
leave the host; exported observations contain only hashes, identities and health.
Private host recovery files are root-only and may contain secrets: do not attach
or print them in chat, public artifacts or issue reports.

A normal version rollout modifies the selected container image, not the application's
configuration schema. The separately selected v5 adapter permits only its fixed,
backed-up runtime delta. Core process and native Core/Tor fingerprints are preserved
when Core is outside scope. Core upgrades preserve configuration/genesis and
require readiness after the expected process replacement. Unplanned protocol changes
stop verification; migrated data is never blindly downgraded.

The network, not an operation, activates a Platform protocol version. A host
reports the version in force: the latest block header's, which Tenderdash 2.1
and later give as `sync_info.latest_app_version`, so an activation shows on
every validator at once. An older Tenderdash gives only the version it started
with (`node_info.protocol_version.app`), and there the new version shows on
each validator when its Tenderdash next restarts, usually as the operation
replaces it. From Tenderdash 3.0 that second number is what Drive wants to
run, not what the chain runs, and it is read only before the first block. An
ordinary operation accepts the same on each validator either way: the one
version after the one in its plan. A
lower version, a second step, or a step back between two samples is still a
changed identity and stops verification. An operation that an activation
stopped under an earlier build resumes with its own plan. `managed-doctor`,
which runs under no plan, still reports any difference from its snapshot.

Drive is Tenderdash's ABCI dependency. Replacing Drive deliberately stops the
selected Tenderdash process before disconnecting ABCI, then starts it after the
replacement's listener is ready. The same-image Tenderdash container, data and
configuration are retained; this is an expected process restart, not a promise
that every unchanged-image process remains uninterrupted. The durable host marker
allows replay after a lost stop/start response. Core and companion services remain
outside this dependency restart. Unsupported listener/network layouts fail closed.

After enrollment, operate selected workloads through this manager. The original
Dashmate files are preserved, **not rewritten to the latest manager image pins**;
running legacy Dashmate/Compose deployment commands concurrently can revert
images or change configuration. Its independent process does not honor the new
journal claim. No assertion of exclusive control over other tools is made.

## Failure and quorum policy

Image staging uses the same 16-host concurrency bound as native upgrades. It
pulls only the reviewed architecture-specific pins, without restarting services
or changing their configuration. All selected image pulls must succeed before
any container replacement begins; failures identify each affected host. An
interrupted run waits for in-flight staging calls before releasing its journal
claim and rechecks staging on resume with the same plan. This also applies to
`managed-deploy`; staging changes neither replacement order nor health gates.
With a rollout plan, a batch's gate covers that batch (and every validator,
when the batch contains one), not every selected target. No additional
CLI flag or dashboard setting is required. Already-pinned executors retain their
original behavior until a new compatible executor is explicitly selected.

Choose an observation window longer than the network's idle-block interval.
The managed default is four minutes: current Moutai emits empty blocks every
three minutes, so a 90-second sample can report no progress on a healthy idle
network. The gate still requires actual advancement; it does not reinterpret an
unchanged height as healthy. Actions exposes the same observation-window input.
A node whose Core did not advance during the window is sampled again, against
its first sample, after another window, up to three times: public testnet can go
several minutes between blocks, and a block that lands mid-sweep reaches only the
nodes sampled after it. An operation's gates extend only for its selected
targets, so an unrelated stuck node does not slow them. A stalled chain or node
still fails, and an extension that cannot finish before the deadline is skipped.

After replacing a target, `managed-upgrade` first waits for that node alone to
serve again (Core synced and ChainLocked, masternode `READY`, and Platform for
validators), polling it every 15 seconds for up to `--ready-timeout` (default 60
minutes), and reports dashd's own warm-up status meanwhile. A masternode that
comes back `POSE_BANNED` or `REMOVED` fails immediately. A new Core release
can rebuild or migrate databases on first start: v24 moves the address, spent and
timestamp indexes out of the block index database, about four minutes on a
testnet masternode. Only then does the fleet-wide gate run, with several windows
of allowance.

The network journal records the pending target before withdrawal. On-host
write-ahead state records each selected container's original configuration and
replacement progress. A lost response or interruption between stop, remove,
create and start resumes the same plan/target. Existing companions and native
Core/Tor state are rechecked even if a selected container is temporarily absent.
New operations cannot replace an unfinished operation in either journal.

A journaled name is intent, not proof that the host was reached: the host can
refuse before it stops anything, and a request can be lost on the way. So a
resume first asks the journaled target how it is. One that is healthy and does
not yet run its pinned images passes the withdrawal gate again, against the
fleet as it now is, before it is replaced; one that is down or part-way is
finished without that gate. Batches follow the same rule per member (see
[Reviewed rollout controls](upgrades.md#reviewed-rollout-controls)).

Only observed healthy, owned validators count toward the remaining **greater than
two-thirds** Platform voting-power gate. Unknown external testnet participants
are not presumed healthy to justify withdrawing our nodes. If the managed subset
cannot establish this margin, stop and expand independently verified observation
coverage or implement a reviewed network-specific policy—not an override button.
A validator that is itself unhealthy is lost voting power in every quorum the
others report and is not asked for a quorum of its own: one that fell behind
still reports the membership it last saw.

Validators are compared block for block at the lowest Platform height a healthy
validator reports. A validator that is stuck or catching up is asked for the
same height and reports no block until it reaches it; it does not lower the
comparison to a height the chain left behind. Two different blocks at one
height are a fork of the fleet, reported once and under no validator's name,
whoever showed the second block and however healthy that validator is. A
health gate that sees one stops; it does not wait for a later sample in which
the witness may no longer answer. Waiting is for what waiting can cure: a host
that could not be read, or a validator that is still catching up.

A runner whose claim was written but answered with something it cannot use
gives the claim back before it reports the error, or names it if it could not.
A hard-killed runner retains its claim. Inspect `managed-operation`, establish
that the controller and its remote operations have stopped, then use
`managed-unlock --manifest existing.json --expected-owner ID
--confirm-runner-stopped`. Resume the exact existing plan. Do not remove ownership
or operation files to make a mismatch disappear.

## Where operations run

The [status console](https://github.com/dashpay/status) and operators run these
same commands with the `dashnet` executable; this repository has no workflow that
does (see [where operations run](lifecycle.md#where-operations-run)). Keep
production SSH authority network-scoped rather than sharing a general
infrastructure key with every runner.

A large serial fleet with four-minute observation windows can need more than one
invocation's `--timeout`. Resume the same operation, plan and compatible binary;
do not shorten the health window to fit one run.

Import and plan outputs are **not automatically promoted** into inputs for a
mutation: review them first. Public visitors of the console get an allowlisted
read-only projection, not raw imported snapshots.

## Evidence boundary

Real read-only canaries on both networks verified existing workload layouts,
Core/Platform identity and TLS/HTTP2 DAPI. Go tests exercise all-target scope,
claims, staging failure, quorum gates, sequential withdrawal, pending-target
reconciliation and stopped-workload restoration. The disposable Docker contract
exercises actual container replacement, interruption and mount/config preservation
with stand-in images. No live enrollment or deployment/upgrade of Moutai or testnet
has been performed as part of this implementation.
