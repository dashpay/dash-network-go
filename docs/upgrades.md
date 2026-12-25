# Health-gated image upgrades

`upgrade-plan` and `upgrade` operate on **an existing, owned devnet deployment**.
They do not create/adopt networks, operate testnet, reset state or migrate
protocols. The original deployment/genesis plan stays immutable.

The current profiles are:

- `platform`: update selected release images other than Core on validator hosts,
  including the dashmate helper: the **target release's dashmate renders each
  validator again**, migrating its config as `dashmate update` does, and Compose
  recreates exactly the Platform services whose image or rendered configuration
  changed. A newer dashmate's configuration therefore arrives with its release.
  Every other node moves to the new helper too (staging renders it with the
  release first; nothing restarts), so later deploys render the whole fleet
  alike. The rollout never touches Core: a release whose dashmate would change
  Core's configuration on any node is refused at staging, before any change.
  When Compose may pull a service's image (`pull_policy`, which Platform
  5.2.0-dev.1 sets to `never` on every service) is no part of that: every
  service is started with `--pull never` whatever the release says.
  A started chain's genesis is never replaced, with one exception that is the
  same genesis: from Platform 5.2.0-dev.1 on, dashmate writes a devnet's first
  protocol version into a genesis that has no `app_state` yet (Tenderdash 3 no
  longer hands Drive the genesis `app_version`). A validator's genesis may gain
  exactly that field, with the version its `app_version` names, and from then
  on the node is held to the file that has it.
- `tenderdash`: replace Tenderdash only; Drive, DAPI, gateway and Core stay intact.
- `core`: replace the Core image on **every node**, one at a time: validators,
  then fullnodes and other nodes, then the mining node. On a validator, Tenderdash,
  DAPI and Drive are stopped gracefully (Tenderdash first), the node's dashmate
  renders Core's new image and Compose replaces Core (and its Tor sidecar, which
  shares Core's network namespace), Core must come back synced (and the masternode READY in the next
  health gate), then Drive, Tenderdash and DAPI restart in place; the gateway keeps
  serving. Core ignores MNAUTH until its own sync completes, so peers that
  reconnect during startup verify the validator while it never verifies them, and
  masternode de-duplication keeps those one-sided links: the validator then misses
  quorum connections, loses DKG contributions and is PoSe-punished (observed up to
  a ban). Once synced it therefore disconnects its peers once and waits (up to 5
  minutes) for an MNAUTH-verified link to every valid member of its quorums. Because DKG sessions advance only with blocks and the devnet's miner is
  dash-network-go's own, the runner waits for the quiet part of the 24-block DKG
  cycle (height mod 24 in 13..23: every devnet session has finalized by block 13
  and the next starts at 24), **pauses mining** while that validator's Core
  is replaced, waits until it is READY and connected (at least 30 seconds), then resumes mining: no DKG
  session can start while it is away, so it is not PoSe-punished. (A restart
  timed only by height was observed to miss a session.) A Platform quorum that
  formed with fewer members (at least the minimum of 9) does not stop a rollout. Allow about 8 minutes per node:
  a 13-validator devnet needs `--timeout 240m` or more (it resumes if exceeded). On the mining node the miner pauses and is recreated on the new image. (The miner exits on SIGTERM, so a pause lands inside the two-block window.)
  `dash.conf`, genesis, keys, wallets and chain data are kept; every step is
  journaled in the host marker, so a lost response resumes at the same step and
  never replaces Core twice. A replacement that stopped after Core and before its
  Tor is finished on resume: Tor is converged, the new Core keeps running. Other images are unchanged. A Core release that needs
  new configuration or a hard-fork activation is not handled by this profile.
  One such release is refused by name: **a devnet begun on a Core before 24.1
  is not rolled onto 24.1 or later** (`core-upgrade-devnet-rules-changed`, at
  staging, before any node is touched; each node asks both images for their
  version with `dashd -version`). Core 24.1 buries `v24` at height 2 on a
  devnet and signs sporks there as testnet does, so it rejects the blocks from
  height 2 on (`bad-cbtx-version`) and the sporks that an older Core made:
  no 24.1 node can sync such a chain afresh, a node moved in place loses the
  network's sporks, and until `v24` has activated the two versions reject each
  other's blocks. Deploy a new devnet on the new Core instead.

Image availability is not a compatibility guarantee. The executor requires the
live protocol to remain the deployment's initial protocol, the live Platform
quorum (configured size 12) to have at least its minimum of 9 members, all known
owned validators, and **every target** to pass health checks. An image that requires another configuration/schema or
protocol needs a separately implemented adapter; this command never invents one.

## Human command sequence

Retain the creation binary/plan and use a build supporting that exact recipe.
Copy your private network file to `candidate.yaml` and change only image choices.
Do not edit or regenerate the original deployment, genesis or bootstrap plan.

```sh
# Registry discovery only; moving tags resolve once to immutable digests.
dashnet resolve --network candidate.yaml --out candidate.lock.json

# Read-only AWS/journal planning. Review exact old/new architecture-specific pins.
dashnet upgrade-plan --deployment-plan deployment.json \
  --network candidate.yaml --lock candidate.lock.json --scope platform \
  --profile YOUR_AWS_PROFILE --out upgrade.json

# --scope tenderdash, or --scope core to replace only Core on every node.

# SSH/journal mutation using the exact reviewed upgrade plan ID.
dashnet upgrade --plan upgrade.json --confirm UPGRADE_PLAN_ID \
  --ssh-key /secure/deployment-key --known-hosts /secure/known_hosts \
  --profile YOUR_AWS_PROFILE --observation-window 90s --timeout 75m \
  --out upgrade-result.json

# Original network plan; expected images come from the shared runtime record.
dashnet doctor --plan deployment.json \
  --ssh-key /secure/deployment-key --known-hosts /secure/known_hosts \
  --profile YOUR_AWS_PROFILE --observation-window 90s --timeout 5m \
  --out post-upgrade-health.json
```

Planning verifies cloud target identity and the last recorded image set. Execution
rechecks actual running digests, health and membership under the shared claim;
a source version changed after planning invalidates the plan. Tags are never
resolved again during a resumed operation.

## Execution and preservation

1. Claim the same network journal used by terminal/Actions deployment operations.
2. Require fresh whole-fleet health and capture public preservation fingerprints.
3. Stage/verify all needed image digests, at most sixteen hosts concurrently. Cached
   exact artifacts are reused. A staging failure withdraws no services. For a
   Platform rollout every validator, and every other node whose helper moves,
   also renders the target release (nothing is installed): all must render with
   the same dashmate release and leave Core's configuration unchanged; sidecar
   images it requests beyond the pinned ones are pinned, and staging repeats. The
   services each validator will recreate are journaled, and its apply must change
   exactly those.
4. Record intent for **one validator** before its remote operation.
5. Under the host lock, verify ownership, exact Core process ID/start time/config,
   current images and unchanged service identities. Install the target render's
   Platform files and Compose environment (keys and genesis are never
   regenerated) and let Compose recreate the changed services.
   A Drive change gracefully stops Tenderdash before the ABCI disconnect, waits
   for Drive's ABCI listener, then starts Tenderdash. Its unchanged-image container
   and state are preserved; its process is intentionally restarted. Stop/start
   intent is recorded before each action for lost-response recovery. Unplanned
   automatic restarts still fail the post-upgrade gate.
6. Reconcile that same node after a lost response. Never withdraw a second node
   until the whole fleet passes advancing consensus, common-height block, DAPI,
   membership/protocol and Core/unselected-service preservation checks.
7. Persist current images separately from immutable creation intent. Subsequent
   `doctor`, `stop` and completed-upgrade `deploy` recovery use these images.

Old executables that do not understand the runtime journal refuse its unknown
fields; they cannot silently restore creation-time images. Keep the upgraded
binary and operation artifacts available for emergency use without GitHub/AI.

## Failure and recovery

There is **no automatic rollback**: an image may have migrated its database.
A timeout, failed canary, image drift, unknown member or unexpected Core restart
leaves the exact current node and desired images recorded. The node's write-ahead
marker retains image/config fingerprints, not secret-bearing Compose content.

Use `operation --plan ec2-plan.json` to inspect the shared record. Allow in-flight
remote work to settle, then rerun **the same `upgrade` plan/binary** with a fresh
output filename. A hard-killed controller leaves a non-expiring claim; the existing
[stopped-runner unlock procedure](provisioning.md) applies. Never force-unlock an
active runner or delete journal/host markers to make a retry pass.

A binary one recipe change later also carries the plan on: it admits the upgrade
recipe, and the mining control recipe a rollout binds, of the binary before it
(`UpgradeRecipeCompatible`, `MiningRecipeCompatible`), because both journal the
same steps in the same host markers. Anything older is refused with `retain exact
plan/binary`: finish it with the binary that made it. A join plan admits no other
recipe at all.

An unfinished rollout blocks ordinary `deploy`/`stop` so that they cannot bypass
pending image intent. Resume that rollout first. Unexpected external process or
configuration changes require diagnosis and an explicitly reviewed repair; there
is not yet an automated abandon/rebase/rollback or emergency full-fleet stop
for a partially applied upgrade. A failed live version change is not "supported"
merely because its images were pulled.

The host marker records the target render's fingerprints. A resumed apply renders
again and must reproduce them exactly; Compose then converges only services not
yet on them, so a lost response never recreates a service twice. Missing
unselected services, changed unselected services, or absent/mismatched markers are
treated as drift—not as permission to recreate arbitrary containers.

## Where it runs

`upgrade-plan` and `upgrade` are run with the `dashnet` executable, under the
same shared claim as every other command; this repository has no workflow for
them (see [where operations run](lifecycle.md#where-operations-run)). Review a
plan before running `upgrade` with its ID; nothing promotes a plan automatically.
Execution is bound to the content-addressed reviewed plan.

## Evidence boundary

Go failure-path tests exercise sequencing, stale plans, lost responses, healthy
resume, membership, Core preservation, runtime-image and sidecar retention, and
staged-change enforcement. Python tests exercise re-rendering, deferred Core
changes, host markers, drift rejection and input boundaries. The disposable Docker
contract runs a validator rendered by the real dashmate helper and shows Compose
recreating exactly the service a new image changes. Re-rendering a 4.2.0-beta.3
node with the 4.2.0-beta.6 helper migrated its config and changed no service.
**This does not prove a Dash version-to-version upgrade.** A live existing-state
version change remains a separate acceptance run.

## Reviewed rollout controls

`upgrade-plan --concurrency N [--pause-mining]` and
`managed-plan --concurrency N [--pause-mining --miners miner-1,miner-2]`
bind the chosen maximum (1–16) and mining policy into the immutable plan.
Explicit `--concurrency 1` uses the new readiness-driven path too. Omitted
options retain historical plan/executor behavior; old active plans are unchanged.

Nodes are actually replaced concurrently, not just image-staged. The entire
batch is journaled before applying; a lost response retains that exact pending
batch for recovery. Workers finish before the claim is released. Each batch
waits for changed services to be ready, not a fixed four-minute sleep. Ordinary
managed masternodes do not trigger scans of unrelated fleet services. There is
one selected-target progression check at the end. Validator batches are trimmed
to preserve observed >2/3 remaining Platform voting power.

The gates are per batch, not per node. Before a batch is withdrawn, and again
after it is applied, its members must be healthy and the validators must
report the same Platform block at a height they have all reached. That check
does not wait for a new block: proof that Core and Platform still advance is
required once, after the last batch. A chain that stops between batches is
therefore caught by the final gate, not by the next batch's admission.

Two different blocks at that height are a fork: every validator is then
unhealthy and the run stops. A managed validator outside the batch that reports
no block at all (its Platform is down or behind, or the host cannot be reached)
is unhealthy by itself and does not stop the batch. It still counts as lost
voting power: the batch is admitted only if more than 2/3 of every quorum
reported by the other validators stays with healthy managed validators.

A managed rollout that selects only ordinary masternodes observes no validator
at all, in its batch gates or in its final gate, so it says nothing about
Platform agreement or advancement. Check Platform separately when that matters.

Resuming a journaled batch takes each member for what it is at that moment.
The journal records intent only, and the fleet may have degraded since the
batch was admitted:

- A member that is down, or that already runs its new images, is reconciled as
  journaled. Finishing it takes no voting power from the fleet.
- A member no replacement reached (it serves on its previous images, with the
  very processes the operation's baseline recorded) leaves the batch. It is
  withdrawn later, in a new batch admitted against the fleet as it then is.
- A member that cannot be observed, or that serves in some state between the
  two, may be serving. It is reconciled only if every quorum keeps >2/3 voting
  power without it. Otherwise the members that are down are finished first and
  the run stops with `journaled batch not resumed`, the batch still journaled.
  On a managed network it is not reconciled either while the validators that
  answer hold two different blocks at one height: the run stops at once.

The same holds for the one-at-a-time managed path: a journaled target that is
healthy and does not yet run its pinned images passes the withdrawal gate again
before it is replaced.

Pausing mining is optional, except for a native Core rollout: there every
batch other than the mining host's is replaced with blocks held, with or
without `--pause-mining`, so plan for the interruption in block production.
A native Core batch is withdrawn in the quiet part of the DKG cycle; a resumed
one waits for that window again while a member's Core is still to be replaced.
A managed rollout stops its miners for the first batch that is admitted, so a
batch that is refused stops nobody's blocks. A pause the journal holds from an
interrupted run is adopted while it lasts (a native one is renewed first). Once
the hosts' recovery timers have restored mining, a managed resume says so and
stops; run the same plan again and it pauses anew. A run that stops before it
takes such a pause up (its journaled batch could not be settled) restores mining
on its way out, and a managed run that finds the previous run's restoring half
done finishes it before it pauses again.
The controller resumes mining on completion, error or cancellation. That
resume is a request that can itself fail; the host's recovery timer is the
fallback, and after a failed cleanup the mining state should be checked.
On a managed miner the timer is armed before the pause is recorded, so a pause
that could not be armed leaves nothing behind. The timer does not survive a
reboot of the miner host: a pause whose fifteen minutes have passed is then
restored by the next mining call of any operation (it starts the same unit the
timer would have started), instead of refusing every later pause.
Managed Testnet uses the explicitly enrolled `miner-1` / `miner-2` service identities;
native devnets use their exact deployment miner. Independent host recovery timers
cover controller loss. A Core upgrade handles the native mining host last, alone,
after restoring generation. With blocks held, every Core batch waits until each
replaced validator is READY and reconnected (eight peers) before the next batch
or the return of blocks, as the one-at-a-time path does. A pause left in the
journal by an interrupted run is restored on resume even when only the mining
host remains.

These controls apply to ordinary image upgrades, not schema/config migrations.
The optional native miner recipe is separately bound; historical node/upgrade
recipe digests and immutable operation executors are not overwritten. Existing
native devnets need a compatible executor; the console fails explicitly instead
of silently discarding options or bypassing recipe compatibility.
