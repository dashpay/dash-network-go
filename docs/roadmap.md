# Implementation roadmap

## 1. Planning and discovery — implemented

- Strict network definitions and explicit cloud/network identity.
- Anonymous OCI resolution to index and architecture-specific manifest digests.
- Deterministic intent previews with explicit component/preservation boundaries.
- Direct AWS SDK discovery with account verification, exact tag filtering,
  pagination, and unknown application health.
- Public status projection that rejects private networks and excludes private
  inventory fields; operator output remains distinct.
- CI tests and four standalone binaries.

This milestone cannot deploy or upgrade a network. Tests prove the behavior above,
not consensus readiness or a successful infrastructure lifecycle.

## 2. One real devnet lifecycle — operator-assisted AWS proof complete

Implemented and exercised on the disposable fleet:

- Read-only EC2 footprint planning with explicit subnet/security groups/key pair,
  owner-pinned architecture-checked AMIs, and per-target launch identity.
- Direct EC2 creation, durable DynamoDB journal, non-expiring shared runner claims,
  conditional recovery, and reconciliation after lost responses/checkpoints.
- EC2-running verification for every target; application health stays unknown.
- Failure-path tests and a human provisioning/recovery runbook.
- Authenticated SSH transport, instance-scoped host trust, IMDSv2 identity checks,
  Ubuntu 24.04 Docker/Compose preparation and role-specific immutable image pulls.
- Additive bootstrap journal checkpoints, host-side locks, all-host preflight and
  verified interrupted-run resume; no service starts. Loopback SSH and disposable
  recipe integration tests plus a human bootstrap runbook. All 14 hosts verified.

Implemented lifecycle increment:

- Exact-host immutable devnet plans; Core, wallet/validator identities, signed
  pre-broadcast registrations, persistent collateral locks and native Platform.
- Quorum/ChainLock gates, independent two-sample health with DAPI and common-height
  block comparison; interrupted resume and explicit stop preserving data.
- Private evidence output, human recovery runbook, fake-cloud failure tests and
  real-container contracts. See the
  [live creation/interruption/stop-resume/cleanup results](validation-2026-09-24.md).

Remaining:

- Complete a concrete topology/genesis contract, AMI/runtime preparation, and
  the remaining network infrastructure beyond existing-VPC EC2 placement.
- Extend the single-stage journal into reviewed lifecycle transitions/history;
  implement an evidence-backed repair path for unobserved/rejected launch intent.
- Authenticated EC2-console host-key enrollment is implemented with scope,
  freshness and duplicate-key checks; its real-cloud proof is part of the
  [multi-validator acceptance run](validation.md).
- Prove unattended creation with the final release binary; the first real
  acceptance run required documented operator-assisted compatibility fixes.
- Implement account/network-scoped cleanup and interrupted-operation recovery.
- Prove generalized CLI destroy. The first run's explicitly scoped teardown
  verified every instance, retained root volume and dedicated support resource.

## 3. Upgrades and execution workflows

- Implemented Platform/Tenderdash image-only plans and execution, live membership
  and protocol gates, shared/host locks, preserved Core start/configuration,
  bounded staging and one-validator-at-a-time health gates. Runtime images survive
  restart/recovery without rewriting creation intent. Go/Python failure tests and
  a real Docker replacement/replay contract cover the implementation.
- Prove actual Dash version-to-version upgrades on existing state. Core-only,
  protocol/config migration remain unimplemented in the native devnet path.
- Existing Moutai/testnet adapters now support explicit authenticated import and
  enrollment, captured-workload deployment/recovery and scoped image upgrades.
  See [managed networks](managed-networks.md); live management remains unproved.
  Fresh Core fullnode allocations now support joining an existing testnet/devnet
  with public chain/checkpoint capture, immutable host plans and shared recovery
  state. Real Core container CI proves join/replay, not a live full-chain AWS sync.
  Additional existing-network EvoNode registration remains unimplemented.
- The GitHub Actions entry points written for these commands were never
  configured for a real network and were removed on 2026-11-27; the commands
  run from a terminal or from the status console
  ([where operations run](lifecycle.md#where-operations-run)).
- Configure devnet and managed-testnet roles/policies separately; no implicit
  reset or destruction inside an upgrade operation.

## 4. Status integration

The companion [status PR #6](https://github.com/dashpay/status/pull/6) implements
the public/operator console, permission boundaries, private workflow dispatch
journal and independent CLI collection. Browser fixtures pass; a private preview
uses real Moutai/testnet observations. Production GitHub login, operator grants,
real console-to-privileged-workflow dispatch and public cutover remain pending.

That describes the console as first proposed. It has since come to run this
engine itself instead of dispatching workflows in this repository, and those
workflows were removed on 2026-11-27.

- Multi-network public read-only and authenticated operational views fed by independent health collection and durable
  operation events; extend beyond validators to the managed service topology.
- Include existing testnet and Moutai with deploy/upgrade/recovery controls for
  authorized operators, backed by the managed CLI. Initial discovery is
  read-only; explicit enrollment preserves existing state and enables management.
  Merely showing a network does not trigger adoption or deployment.
- Public showcase pages and authenticated, authorized operator views.
- Custom deployment/upgrade/resume forms after operation contracts are proven.
  The UI runs this same engine, not a second one.

## 5. Release tracking

- Discover stable/beta/nightly candidates and dependency hints automatically.
- Exercise intended combinations and persist evidence-qualified known-working sets.
- Add opt-in tracking policies for disposable devnets, with explicit rollout
  policies for managed testnet. Human emergency operation uses recorded artifacts.
