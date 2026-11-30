# Talos machine configuration controller, implementation plan

Revision 3. Supersedes the first proposal after review against contain-iaas and the day-2 pipeline.

## 1. Objective

Build a Kubernetes controller that applies Talos Linux machine configuration to running nodes from the reconciliation repository, over the Talos API.
It closes the "machine configuration reconciler" outstanding item in the accepted decision record `hypervisor-capi-alternative.md`.

The controller runs on the Management Cluster and manages:

- the Management Cluster's own Talos nodes;
- every Hypervisor Cluster of the ZoneGroup, up to six.

The division of labour:

- Conductor renders the cluster type's per-node Talos patches into the reconciliation repository, at bootstrap through `bob` and on day 2 through the Tekton enablement pipeline.
- A composer step, one Go package used by both, turns the patches into a complete machine configuration per node and writes it into the repository with every secret field replaced by a token. It needs no secret to run.
- Flux source-controller fetches the repository once the change has merged to `main`.
- The controller resolves the tokens from a Secret, validates, compares against the node, and applies without a reboot.

Target Talos version is 1.14. cna1 pins v1.14.1. Implementation is Go with controller-runtime.

### 1.1. Design principles

1. Git is the desired state. The controller never composes configuration; it applies what the composer rendered and a pull request reviewed.
1. No secret is stored in Git and none is needed to render. Secret fields travel as tokens and are resolved in memory by the controller alone.
1. The controller is generic. It has no knowledge of topology, cluster types, patches or bob's template context.
1. One composer. Bootstrap and day 2 produce the configuration through the same code, so the first commit matches what was installed and a re-run changes nothing.
1. The controller never reboots a node without an approval scoped to the exact change. Given that approval, it drains, reboots and verifies, so the operator decides and the controller executes safely.
1. Drift correction is reconciliation towards Git; a reboot is a deliberate operator decision. This follows `docs/architecture/principles.md` section 1 and the way tuppr runs upgrades.
1. One authentication path: the mTLS `talosconfig` bob already writes for each cluster.
1. Health gates progression between nodes, including non-disruptive changes.
1. Reconciliation is idempotent and survives controller restarts.
1. etcd quorum and the per-cluster disruption budget are never knowingly violated.
1. The API stays small. One cluster resource, one config-set resource.

## 2. Research and validation

Read before design, in this order:

- contain-iaas: `docs/deployment/reconciliation-repository.md` sections 4 and 5, `docs/architecture/bootstrap/hypervisor-cluster.md` sections 4.4 and 5, `docs/architecture/decision-records/hypervisor-capi-alternative.md`, `docs/architecture/principles.md`, `docs/architecture/decision-records/tiering-administrative-access.md`.
- contain-iaas `src/bob/internal/usecases/clusterconfig/`, in particular `machineconfig.go` and `rendered.go`.
- contain-iaas `experiments/talos/talos-config/`, the earlier proof of concept, as prior art only.
- Talos 1.14 docs on editing machine configuration and the `machinery` Go packages for parsing, validation, the `MachineConfig` resource and `ApplyConfiguration`.
- Flux source-controller: the `GitRepository` artifact contract, `sparseCheckout`, digest verification.
- tuppr, for the shape of CEL health checks, failure handling and its placement policy. tuppr is AGPL; read, do not copy.

Verify, and record in the decision record:

- what `--mode=auto` does in 1.14 for a change that needs a reboot, now that `--mode=reboot` is gone;
- whether apply in `no-reboot` mode fails or silently defers a reboot-requiring change;
- which fields of the `MachineConfig` resource read back differ from what was applied, so the comparison can normalise them;
- which fields Talos ignores on an installed node, starting with `machine.install`;
- how the `${bootstrap-secret:...}` tokens interact with multi-document configuration.

Deliverables: a decision record in contain-iaas and `docs/research.md` in the controller's area.

## 3. The pipeline and the contract

### 3.0. How a configuration change reaches Git

The target pipeline in `cluster-reconciliation.md` section 3 is the frame. Branch `install` runs `conductor install` for distributions added to `.distributions`. Any other branch runs `conductor bootstrap` when `repository.yaml` changed, then `conductor enable` for every cluster, and pushes a generated commit. With topology resolution in the pipeline, the bootstrap condition widens to any of the resolution inputs: `repository.yaml`, the topology, `bob.yaml` and the allocations. The `tekton/enablement` status is the merge gate into `main`, and Flux reads only `main`.

Conductor renders the cluster type's chart. The Talos patches are chart output, written under `.generated/files/<cluster>/talos/<node>/`. No Talos tooling is involved in that step.

Composition is the step that does not exist on day 2. `bob build cluster-config` is the only composer today, it runs on a workstation, and it needs the cluster secrets. So the enablement pipeline gains one task after `conductor enable`:

1. For each cluster whose `.generated/files/<cluster>/talos/` changed, generate the base configuration with the Talos machinery from a fixed, committed placeholder secrets bundle.
1. Apply the rendered patches in order, as bob does.
1. Validate in strict mode.
1. Replace every secret-bearing field with its token, by field path, not by value search.
1. Write `machineconfig.yaml` and `node.yaml` under `.generated/talos/<node>/`, in the same generated commit.

The placeholder bundle makes the output deterministic and lets the pipeline run with no Tier 0 secret at all. The merge gate then proves that the configuration composes and validates, and the pull request diff shows the exact per-node change.

At bootstrap, bob composes with the real secrets for the ISOs as today, and runs the same composer with the placeholder bundle to write the Git copy. Both calls go through the shared package; bob keeps no composition logic of its own. Any step bob adds outside the patches, such as the inline manifests patch in `machineconfig.go`, moves into the shared composer or into a cluster type patch, or day 2 would silently remove it.

**Dependency.** The pipeline can only run `conductor bootstrap` once the values bob injects before Conductor reads `repository.yaml`, listed in `reconciliation-repository.md` section 4.1, and bob's topology template resolution are available to it. None of those inputs is a secret: Talos version, Secure Boot flag, installer reference, public root certificates, registry mirrors, disks. `cluster-reconciliation.md` section 7 already names this gap. This plan depends on it being closed, by running that resolution from the committed `bob.yaml`, topology and CA certificates inside the pipeline, and does not close it itself.

### 3.1. The shared package

One Go package, `pkg/machineconfig` in the controller repository, used by bob, the pipeline task and the controller. bob imports it by release tag, as it already imports Conductor and rollout-metadata. It owns:

- the composer: base generation, patch application, strict validation, with a version contract that must match the `version` value of the cluster type;
- the list of secret-bearing field paths and the tokenization by path;
- the token grammar and the resolution of both token families;
- the on-disk layout below.

### 3.2. Layout in the reconciliation repository

```text
reconciliation/clusters/<cluster>/.generated/talos/<node>/
├── machineconfig.yaml   # complete, validated, secrets tokenized
└── node.yaml            # name, role, zone, Talos API address
```

The directory sits beside `.generated/files/`, outside the three-digit stages, so Conductor and the generated Kustomizations ignore it as they ignore the patches today.

The node set of a cluster is the set of directories. There is no node list anywhere else.

`node.yaml`:

```yaml
name: dc4-3-a1-mgmt-srv0
role: controlplane        # controlplane | worker
zone: dc4-3-a1
address: 10.20.0.11       # where apid answers
```

`node.yaml` is rendered by the cluster type itself, as chart output, from the `nodes` values it already has. The composer copies it. That keeps the controller free of any topology knowledge.

### 3.3. Tokens

Two families, both left unresolved in Git:

- `${bootstrap-secret:<group>.<key>}`, which bob already defines, for values from `bootstrap-secrets.yaml`. These sit in string fields, so patches carry them through composition unchanged.
- `${talos-secret:<path>}`, for the fields the Talos secrets bundle populates, such as `cluster.ca.key`, `machine.token` and `cluster.id`. The composer writes these by field path after validation, so a certificate field never has to hold a token while the typed configuration is in memory.

Resolution is the inverse: load the file as a document tree, set the secret paths from the Secret, substitute the string tokens, then parse and validate with the machinery. An unresolved token after resolution is an error. The composer and the resolver share the path list, so the two cannot drift apart.

### 3.4. The cluster Secret

One Secret per cluster on the Management Cluster, in the controller's namespace, with two keys: `talos-secrets.yaml` and `bootstrap-secrets.yaml`.
Only the controller reads it. The pipeline never does.
Who writes it and when is an open question, see section 17.

### 3.5. Order of operations

Bootstrap, on the workstation:

1. `bob build reconciliation-repo` renders the patches through Conductor.
1. `bob build cluster-config` composes with the real secrets for the ISOs, and with the placeholder bundle for the Git copy under `.generated/talos/`.
1. `bob gitops sync` pushes.

Day 2, in the pipeline:

1. A branch changes one of the site inputs: `repository.yaml`, the topology, `bob.yaml`, the allocations, a `cluster.yaml`, or a distribution pin. The topology, `bob.yaml` and the allocations feed the template resolution of `repository.yaml`, so a change to any of them changes the rendered patches even when `repository.yaml` itself is untouched.
1. The resolution step and `conductor bootstrap` rebuild every `cluster.yaml`, then `conductor enable` renders the patches.
1. The composer task writes the configurations.
1. The generated commit is pushed, the gate passes, a human merges to `main`.
1. The controller sees the new artifact and rolls it out, section 8.

A `conductor install` on branch `install` changes no configuration by itself. A repeated enablement with unchanged inputs produces an identical tree, and the controller does nothing.

## 4. Architecture

One deployment on the Management Cluster.

### 4.1. Source resolver

- Watches the controller's own Flux `GitRepository`, see section 6.
- Waits for a ready artifact, downloads it, verifies the digest.
- Extracts only `reconciliation/clusters/*/.generated/talos/`, rejecting path traversal, symlinks and oversized archives.
- Records revision and digest.

An interface allows an `OCIRepository` source later. Nothing else is abstracted ahead of need.

### 4.2. Configuration resolver

- Resolves tokens from the cluster Secret, in memory only.
- Parses the result with the Talos machinery and validates it in strict mode.
- Computes a digest of the resolved configuration for status and for rollout pinning. The digest never leaves the controller with its input.

### 4.3. Talos client

Wraps the Talos Go client behind a small interface:

- connect with the `talosconfig` of the cluster;
- read the `MachineConfig` resource and machine status;
- apply configuration in `no-reboot` mode and in `staged` mode;
- reboot a node;
- read service and etcd member health.

### 4.4. Cluster client

Access to the target Kubernetes cluster:

- node readiness and conditions;
- CEL health checks over arbitrary objects;
- cordon, drain through the Eviction API, and uncordon.

The Management Cluster uses the in-cluster client. A Hypervisor Cluster uses the `kubeconfig-<cluster>` Secret bob writes. Talos connectivity never depends on the target Kubernetes API.

### 4.5. Rollout coordinator

Deterministic node order, the per-cluster disruption budget, one disruptive operation per cluster at a time, and health-gated progression.

### 4.6. Reconciler

Ties the above together per `MachineConfigSet`, persists progress in status, and requeues.

## 5. Kubernetes API

API group `talos.netic.dk/v1alpha1`. Two namespaced kinds.

The kind `TalosConfig` from the first proposal is dropped: it is the Cluster API bootstrap provider's own kind, and that provider still runs on the Hypervisor Cluster for tenant VMs.

### 5.1. TalosCluster

```yaml
apiVersion: talos.netic.dk/v1alpha1
kind: TalosCluster
metadata:
  name: cna1-hypervisor0
  namespace: talos-system
spec:
  talosconfigSecretRef:
    name: talosconfig-cna1-hypervisor0
  kubeconfigSecretRef:          # omitted for the Management Cluster
    name: kubeconfig-cna1-hypervisor0
  secretsSecretRef:
    name: talos-secrets-cna1-hypervisor0
  disruptionBudget:
    maxUnavailable: 1
```

All Secret references are in the resource's namespace. TLS verification is mandatory. There is no insecure mode and no Kubernetes-side Talos API access.

### 5.2. MachineConfigSet

```yaml
apiVersion: talos.netic.dk/v1alpha1
kind: MachineConfigSet
metadata:
  name: cna1-hypervisor0
  namespace: talos-system
spec:
  clusterRef:
    name: cna1-hypervisor0
  sourceRef:
    kind: GitRepository
    name: talos-machineconfig
  path: reconciliation/clusters/cna1-hypervisor0/.generated/talos
  interval: 10m                  # drift detection
  rollout:
    maxUnavailable: 1
    rebootPolicy: Manual           # Never | Manual
    approvedReboot:                # set by a commit once RebootRequired names the digest
      digest: sha256:...
    drain:
      timeout: 30m                 # sized for VM live migration on a hypervisor
    healthChecks:
      timeout: 10m
      stabilizationPeriod: 30s
      checks:                    # optional CEL checks, tuppr's shape
        - apiVersion: apps/v1
          kind: DaemonSet
          namespace: kube-system
          name: cilium
          expr: "object.status.numberUnavailable == 0"
    onFailure: Pause
  suspend: false
```

Two sets must not target the same cluster. The webhook or the reconciler rejects the second.

### 5.3. Status

Conditions: `Ready`, `Reconciling`, `Stalled`, `SourceReady`, `Healthy`, `RebootRequired`, `ApprovalRequired`.

Fields: observed generation, last applied revision and digest, the pinned revision and digest of an active rollout, current phase, current node, per-node state with configuration digest and last transition time, last error.

Status holds digests and names, never configuration or secret values. Per-node state is bounded to the node set.

## 6. Source handling

The controller has its own `GitRepository`, proposed as `talos-machineconfig`, on the same Tier 0 Forgejo repository and branch as `rollout`.
The existing `rollout` object cannot serve: its sparse checkout covers one cluster's `.generated` tree, and the controller needs every cluster's `talos/` directory.

```yaml
spec:
  sparseCheckout:
    - reconciliation/clusters/cna1-management/.generated/talos
    - reconciliation/clusters/cna1-hypervisor0/.generated/talos
```

Rules carried over from the first proposal:

- Watch the source and enqueue dependent sets; reconcile on `interval` as well for drift.
- Never apply unchanged configuration.
- Pin an active rollout to one artifact digest and one set of resolved digests. A new revision during a rollout waits.
- After a restart, finish a pinned rollout from the pinned artifact, never from a newer one. The artifact is re-fetched by digest from source-controller; if it is gone, the rollout pauses with `Stalled`.

## 7. Reconciliation and comparison

Talos keeps two `MachineConfig` resources on a node: `v1alpha1`, the active configuration, and `persistent`, the one the node boots with. A try changes only the active one; a staged apply changes only the persistent one. A node is in sync only when both equal the desired configuration.

Per node:

1. Resolve and validate the desired configuration. Validation is the same code `talosctl validate --strict --mode metal` runs.
1. Read both slots through the same parser and compare each with the desired configuration after normalisation.
1. If both are equal, record success and continue.
1. Otherwise, in `DiffOnly` mode, which a new set starts in, record the differing paths and their classes in status and stop. Nothing is applied until an operator sets `Reconcile`. Running a site in `DiffOnly` until every node reports no changes proves that the tree in Git reproduces what the nodes run.
1. In `Reconcile` mode, ask the node for a dry run first. It runs the validation only the node can do, against its own state, and changes nothing. A rejection pauses the node.
1. A change Talos can take live is applied in `try` mode with a timeout that covers verification. The node activates it without persisting it, and reverts it by itself when the timer runs out. Once the active slot matches and the node has held healthy for the stabilisation period, the same bytes are committed with a `no-reboot` apply, which persists them and cancels the timer, and the persistent slot is read back. A node that loses its network through a bad change reverts on its own, with nothing needed from the controller. Because Talos applies a `no-reboot` apply unconditionally, a commit that arrived after such a revert would persist the reverted configuration unchecked. The commit therefore carries a deadline inside the try timeout, the controller re-reads the boot ID and the active slot immediately before the call and sends nothing on a mismatch, and a try whose window closed fails rather than commits. Omni guards the same race the same way.
1. A change that needs a reboot takes the path in section 9.

Comparison rules, to be fixed in Phase 0:

- Formatting, key order and defaulted fields never count.
- `machine.install` counts. Talos ignores it on an installed node, but tuppr reads `machine.install.image` from the node to choose its upgrade target, so Git must reach the node. It is classified as non-disruptive.
- Fields the node rewrites after apply are listed explicitly and excluded; none are assumed.

If Talos reports that a change needs a reboot, the controller does not apply it in `no-reboot` mode. It sets `RebootRequired` and `ApprovalRequired` with the node names and the rollout digest, and waits. Once the digest is approved, the node goes through the disruptive path in section 9. It never retries a failed apply in another mode on its own.

### 7.1. Changes to the node set

A topology change can add or remove a node directory, which the other inputs cannot. The controller applies configuration; it does not provision or decommission.

- A new directory whose address answers no Talos API is reported as `AwaitingNode` and skipped. It does not count against the budget and does not fail the set. It is picked up once bob has installed the node and apid answers.
- A directory that disappears leaves the node untouched. The controller drops it from status and emits an event. Removing a node from a cluster is an operator procedure outside this controller.
- A change that moves a node's address is applied over the address recorded in status from the previous reconciliation, and verified over the new one. Status keeps the last address that answered for exactly this case.

## 8. Rollout engine

A persisted state machine per set, with per-node state.

States: `OutOfSync`, `Pending`, `Preflight`, `AwaitingApproval`, `Applying`, `Verifying`, `Committing`, `Draining`, `Staging`, `Rebooting`, `Recovering`, `Completed`, `Paused`, `Failed`.

`OutOfSync` is the report of `DiffOnly` mode. The non-disruptive path is `Pending`, `Preflight` with the dry run, `Applying` with the try, `Verifying`, `Committing`, `Completed`. The disruptive path is `Pending`, `Preflight` with the dry run, `AwaitingApproval`, `Draining`, `Staging`, `Rebooting`, `Recovering`, `Verifying`, `Completed`. Only the disruptive path cordons, drains or reboots. A configurable cooldown separates one node's completion from the next node's start.

Node order: control planes last within a cluster, and within each role a stable sort on the node name. The budget is `maxUnavailable` across nodes already unavailable before the rollout plus nodes in progress.

Failure handling as in the first proposal: persist, pause, do not advance, emit a condition and an event, require explicit resumption through `suspend` or a resume annotation. A timed-out operation is re-observed before it is called failed.

## 9. Drain and reboot

The controller executes reboots; it never decides them. `rebootPolicy` is `Never` or `Manual`, default `Manual`. There is no `Automatic`: an unattended reboot of Tier 0 compute is the autonomous remediation the principles rule out, and the accepted decision record wants disruptive operations to be explicit GitOps commits.

### 9.1. Approval

When a rollout needs a reboot, the controller reports `ApprovalRequired` with the rollout digest. The operator approves by setting `spec.rollout.approvedReboot.digest` to that value. Since the `MachineConfigSet` manifest is itself reconciled by Flux, the approval is a commit to the reconciliation repository, reviewed and merged like any other, which gives the audit trail the decision record asks for. An annotation on the live object is accepted as a break-glass path and reported as such.

An approval names one digest. A new revision changes the digest and invalidates the approval. An approval for a cluster covers every node of that rollout, applied one node at a time under the budget.

### 9.2. Drain

1. Record whether the node was already cordoned, so the controller only ever uncordons what it cordoned.
1. Cordon.
1. Evict through the Eviction API, respecting PodDisruptionBudgets and termination grace periods. Skip DaemonSet and mirror pods. Never force-delete.
1. Wait for the evictions to complete, within `drain.timeout`. On timeout or a blocked eviction, pause with the blocking pod named.

On a hypervisor, draining means moving tenant VMs. An eviction of a KubeVirt virtual machine instance with a live-migration eviction strategy triggers a migration, so the drain timeout is sized for migration, not pod restarts, and the preflight checks that the remaining hypervisors have capacity for the VMs on the node. Volume detachment after migration is waited for before the reboot. This is where tuppr's `waitForVolumeDetach` and `placement` ideas apply, and the Phase 0 research covers how the Hypervisor Cluster's VMs and PodDisruptionBudgets behave under eviction.

### 9.3. Reboot

1. Preflight again: budget, etcd quorum, no earlier node still unavailable.
1. Apply in `staged` mode. Talos 1.14 removed `--mode=reboot` precisely so the reboot can be sequenced with cordon and drain, so staged apply followed by an explicit reboot is the only path.
1. Read the persistent slot back and continue only when it holds the desired configuration, so a reboot never runs on a node whose stage did not land. Check the cordon and every gate once more.
1. On an etcd member with peers, ask it to forfeit leadership first, so the reboot does not take the leader down mid-term. A failed forfeit stops the reboot.
1. Reboot through the Talos API.
1. Wait for the API to go away and come back, then verify the node runs the intended configuration by reading it back.
1. Wait for Kubernetes Node Ready, run the health gate, hold for the stabilisation period.
1. Uncordon if the controller cordoned.

A node that does not return within the timeout is re-observed, then the rollout pauses with `Failed` on that node. Nothing else is touched until an operator resumes.

### 9.4. Control planes and the Management Cluster

Control planes are rebooted last, one at a time, only while etcd has quorum with that member down. Learners do not vote and are left out of that arithmetic; a member with an etcd alarm raised counts as unhealthy; and a control plane is verified only when its own `kube-apiserver` pod serves, since node Ready only means the kubelet runs. A Management Cluster with one control-plane node, which is cna1 today, always pauses before rebooting that node and reports why: the controller and the API it needs would go down together, and no self-preservation scheme can demonstrate a safe handoff there. The operator reboots that one node by hand, and the controller verifies it afterwards like any other.

For a Management Cluster with several control planes, the controller prefers to run on a node other than the one it is about to reboot, in the way tuppr's placement policy does, and pauses if it cannot.

### 9.5. Holds

tuppr and this controller act on the same nodes and know nothing of each other, so the controller holds while tuppr is at work. A `TalosUpgrade` or `KubernetesUpgrade` in the target cluster in any phase other than completed or failed, and not suspended, holds every new step: nothing is dry-run, tried, drained or rebooted until it finishes, while a node already mid-try or mid-reboot finishes. A node whose Talos version differs from the one its configuration was composed for, read from the installer image tag, waits in preflight for the upgrade. Both holds show in the node and rollout messages.

Not built yet: a Kubernetes version hold. tuppr's `KubernetesUpgrade` rewrites the kubelet and control-plane images on the nodes outside Git, so once it completes, a Git copy that lags would downgrade them as a live change. A node whose kubelet version differs from the tag of its composed kubelet image waits in preflight when the composed version is newer, and pauses with a downgrade reason when it is older. A change to the control-plane images is held the same way against the version the API server runs. Decision 20 records why.

tuppr holds for nothing outside itself, so it can start an upgrade during this controller's drain or reboot. Section 17 lists the ways to close that.

## 10. Health checks

Built in:

- Talos: API reachable, machine stage running, required services healthy, applied configuration matches.
- Kubernetes: API reachable, node Ready, no unexpected taints or pressure conditions.
- Cluster: etcd members healthy and quorum intact, no earlier rollout node still unavailable, budget respected.

Optional: CEL expressions over Kubernetes objects of the target cluster, in tuppr's shape, so operators learn one syntax for upgrades and configuration.

Health must hold for the stabilisation period before the next node. Initial defaults are thirty seconds after an apply and ten minutes of timeout, to be validated in integration tests.

## 11. Multi-cluster coordination

Each `TalosCluster` has its own credentials, clients, lease and progress. One disruptive operation per cluster at a time, enforced by a Lease named after the cluster. Failures in one cluster never block another. State is re-observed from Talos and Kubernetes after a restart or a leadership change; leader election alone is not an exactly-once guarantee.

## 12. Security

- The controller holds `os:admin` credentials for Tier 0 clusters, so it runs on the Management Cluster and reads only the Management Cluster's Forgejo. The namespaces its sources may live in are set with `--allowed-source-namespaces`; the shipped Deployment allows `flux-system` only, and an empty flag allows only each `MachineConfigSet`'s own namespace.
- The cluster Secret holds a cluster's Talos PKI. That is a new place for Tier 0 keys, beside the handoff bundle. The decision record must cover custody, rotation and audit under the same controls as other Tier 0 secrets.
- Secrets and resolved configuration exist in memory only. Logs carry digests and field paths, never values.
- RBAC: read the Flux source, read Secrets in its namespace only, write its own kinds' status, create events and leases.
- Documented Talos roles per operation: `os:reader` for health, `os:admin` for apply, reboot, and reading the `MachineConfig` resource, which Talos marks sensitive.

## 13. Milestones

### Phase 0. Research and decision record

Section 2. Acceptance: the decision record is accepted, the comparison rules are written down, every Talos 1.14 behaviour the design relies on is backed by docs or a test, and the open questions in section 17 have owners.

### Phase 1. The composer and the contract

- Extract the token grammar and substitution from `rendered.go` into the shared package, and move composition out of `machineconfig.go` into it, including the inline manifests step or its replacement by a cluster type patch.
- Add the `talos-secret` token family, the secret field path list, tokenization and resolution.
- Add the placeholder secrets bundle and the deterministic Git copy.
- Have the cluster type render `node.yaml` as chart output.
- Write the tree during `bob build cluster-config`, and make repeated builds safe for it.
- Add a container image and a Tekton task for the composer to the contain-tekton catalog, and the task to `conductor-ci-enablement`.
- Update `reconciliation-repository.md` sections 4 and 5, correct the ConfigMap claim in section 4.3, and extend `cluster-reconciliation.md` sections 3 and 4 with the task.

Acceptance: a cna1 bootstrap build and a pipeline enablement of the same inputs produce byte-identical trees, no secret value appears in Git, and the gate fails on a patch that does not compose or validate.

Out of this phase, but a prerequisite for day 2: the bob-injected values and topology resolution reach `conductor bootstrap` in the pipeline, section 3.0.

### Phase 2. Controller scaffolding

Kubebuilder project under the chosen location, both kinds, generated CRDs, manager, health and metrics endpoints, envtest, CI per area.

### Phase 3. Source and resolution

Own `GitRepository`, artifact fetch and verification, safe extraction, token resolution, strict validation, digests, source failure handling.

Acceptance: a revision change triggers reconciliation, an unresolved token or an invalid configuration is a clear error, and an unchanged configuration causes no Talos API write.

### Phase 4. Apply and drift detection

Talos client with both slots, comparison, `DiffOnly` reporting, the dry run, try, verify and commit, `RebootRequired`, periodic drift detection, both cluster kinds through one controller.

Acceptance: a set in `DiffOnly` reports its changes and writes nothing, a configuration change reaches a node without a reboot through a try and a commit, a reverted try is detected, a no-op reconcile is idempotent, drift in either slot is detected within the documented rules, and an error never leads to a reboot.

### Phase 5. Health-gated rollout

Ordering, budget, per-node state, built-in and CEL health checks, stabilisation, persistence and safe resumption.

Acceptance: a failed health check pauses, a restart does not repeat an apply, a new revision does not replace a pinned rollout.

### Phase 6. Drain and approved reboot

Section 9: approval by digest, cordon and drain with VM migration on hypervisors, staged apply, reboot, recovery, uncordon, the control-plane and single-control-plane rules.

Acceptance: a reboot-requiring change waits for an approval, an approval for an older digest is ignored, PodDisruptionBudgets are respected, a blocked drain pauses with the pod named, a node that does not return pauses the rollout, a pre-existing cordon survives, and the cna1 Management Cluster control plane is never rebooted by the controller.

### Phase 7. Packaging and operations

A `component-*` repository built with solas, added to the Management Cluster distribution and pinned in `repository.yaml`. Metrics, events, structured logs, `docs/operations/node-lifecycle.md` filled in, pause, resume, approval and recovery procedures, example manifests for cna1.

Acceptance: the controller reaches cna1 through a distribution bump, operators inspect progress and approve reboots with Git and kubectl, and no reboot happens through an undocumented path.

## 14. Testing

Unit: token substitution both ways, comparison, rollout planning, state transitions, health-gate decisions, artifact verification.

envtest: CRD validation, reconciliation, conditions, watches, lease behaviour.

Fake Talos and Kubernetes clients: timeouts, partial failures, restarts, temporary unavailability, revision change during rollout.

Disposable Talos clusters, created with `talosctl cluster create`, for integration. `make test-e2e` runs them, and `test/e2e/README.md` describes the harness. The Docker provisioner runs anywhere Docker does, but Talos in a container cannot reboot and has no boot ID, so it covers scenarios 1 and 3. The QEMU provisioner needs root and adds 2, and 4 on the worker; the control plane also runs the controller there, so it pauses on the controller-node gate instead of rebooting. The other scenarios are not built yet. Scenarios:

1. No change.
1. Non-disruptive change on a worker and on a control plane.
1. Change that needs a reboot without approval: `ApprovalRequired` is set, nothing is drained or rebooted.
1. Change that needs a reboot with approval: worker drained, staged, rebooted, verified, uncordoned.
1. Approval for a stale digest after a new revision: ignored.
1. PodDisruptionBudget blocks the drain; a VM live migration exceeds the drain timeout.
1. Node does not return after the reboot.
1. Controller restart during a drain and during a reboot.
1. Control-plane reboot with and without etcd quorum margin; the single-control-plane Management Cluster pauses.
1. Invalid or token-incomplete configuration.
1. Talos API unavailable; Kubernetes API unavailable.
1. Controller restart mid-rollout.
1. New revision during a rollout.
1. Hypervisor Cluster unreachable while the Management Cluster proceeds.
1. Two sets targeting one cluster.
1. Unhealthy nodes exhausting the budget.
1. Secret rotation between builds.
1. Topology change: a node added before it is installed, a node removed, a node's address changed.

## 15. Repository and structure

The controller lives in its own repository, `containdk/talos-machineconfig-controller`, laid out like `kube-ovn-edge`: a Go module at the root, `vX.Y.Z` tags, `ci.yaml` and `cd.yaml` workflows building the image, and a separate `component-talos-machineconfig-controller` repository wrapping it for distributions.

The shared package lives here too, under `pkg/`, so bob and the pipeline task import it by tag. Putting it in bob would force the controller to import the nested bob module by commit pseudo-version, since contain-iaas tags do not version it.

```text
talos-machineconfig-controller/
├── api/v1alpha1/                  # TalosCluster, MachineConfigSet
├── cmd/
│   ├── controller/
│   └── compose/                   # the pipeline task binary
├── pkg/machineconfig/             # the contract: compose, tokenize, resolve, layout
├── internal/
│   ├── controller/
│   ├── source/
│   ├── talos/
│   ├── kubernetes/
│   ├── rollout/
│   └── health/
├── config/{crd,rbac,manager}/
├── docs/{architecture,research,operations,security,decisions}.md
└── test/{integration,e2e}/
```

The composer binary ships in the same image as the controller, so one tag pins both halves of the contract, and the Tekton task and bob's `dagger.json` or `go.mod` move together under Renovate.

## 16. Out of scope

Talos upgrades (tuppr, decision 20), Kubernetes upgrades (tuppr, until section 17 decides otherwise), provisioning and bootstrap (bob, Scoop), patch rendering (Conductor and the cluster type), composition inside the controller, secret generation, templating, automatic reboots, forced eviction, maintenance windows, a separate rollout kind.

## 17. Open questions

1. Who writes the per-cluster Secret with `talos-secrets.yaml` and `bootstrap-secrets.yaml` on the Management Cluster, and when: bob at pivot time, like `talosconfig-<cluster>`, or OpenBao through External Secrets as the proof of concept did.
1. The Management Cluster's own PKI today exists only in the handoff bundle. Seeding it into the cluster it protects needs an explicit decision.
1. Whether `node.yaml` should carry more than the four fields, for example the bootstrap-node flag.
1. What `bob build reconciliation-repo` does to the `talos/` directories on a repeated build.
1. Who closes the `conductor bootstrap` gap in the pipeline, section 3.0, and whether that is a containerised subset of bob or a Conductor feature.
1. Whether bob's inline manifests patch becomes a cluster type patch or stays a composer step.
1. Whether the composer runs as a Tekton task or as a Conductor engine. A task keeps Conductor free of Talos tooling.

Raised while building the first draft:

1. Talos applies bootstrap manifests (inline and extra manifests, CNI, CoreDNS, proxy) only when the object does not exist yet, so a change to them reaches the cluster neither live nor through a reboot. They are classified as needing a reboot today. They need either a fourth diff class or a move out of machine configuration into Flux.
1. Public certificates are tokenized too. Leaving them in clear would put the placeholder certificates into Git and onto nodes.
1. A secrets bundle with an AES-CBC encryption secret cannot be resolved. Confirm the cna1 bundle uses secretbox.
1. A rollout restarted by drift has the same digest as the approved one, so an approval still in spec allows another reboot. Decide whether an approval is consumed by its rollout.
1. A failed apply or stage action fails the node only at the health or reboot timeout. Feeding action errors into `Decide` would shorten that.
1. bob should build its ISO configurations through compose with the placeholder bundle, tokenize and resolve, so they equal what the controller applies by construction.
1. Where the controller's `GitRepository` credentials come from, and which namespace holds it.
1. Two ideas from the openresearch talos-lifecycle project are not taken yet: an etcd snapshot before every control-plane reboot, which needs a place to put it, and Talos's own cluster health check API as a built-in gate beside the CEL checks.
1. From the comparison with Omni: an explicit check that a node is in maintenance mode, which today is only kept safe by its configuration read failing, and a per-node hold an operator can set to keep one node out of every rollout.

Raised by the review of tuppr and kangal-patch, decision 20:

1. Whether this controller takes Kubernetes component upgrades over from tuppr. The images are live configuration that is already in Git, and applying them here would stop `talosctl upgrade-k8s` from rewriting node configuration outside Git. It needs three things: control planes before workers when a diff changes Kubernetes images, the opposite of today's order; a home for kube-proxy and the other bootstrap manifests Talos applies only once, see the bootstrap manifests item above; and the removed-API check `upgrade-k8s` runs, which fits the pipeline better than the controller. A yes amends `hypervisor-capi-alternative.md` in contain-iaas.
1. How tuppr learns that this controller is disrupting a node. Either the controller sets tuppr's `tuppr.home-operations.com/suspend` annotation on its upgrade objects during disruptive steps, which writes to objects Flux owns, or tuppr gains an external lock upstream, such as a Lease it checks before each node.
1. A preflight check against the Talos and Kubernetes support matrix, as kangal-patch has, so a composed kubelet version the node's Talos cannot run is refused before it is tried.
1. Alertmanager silences held during a disruptive rollout, as tuppr holds for its upgrades, and rollout progress and pauses reported through events and the Flux notification controller.

## 18. Working instructions

Work incrementally. Phase 0 and Phase 1 come first and end in a decision record, a bob pull request and a contain-tekton pull request. Do not start the controller until the contract is merged.

For each phase: a short design, the interfaces, the smallest increment, tests, lint and build, unresolved assumptions, and the next step. Prefer the Talos machinery and controller-runtime over shelling out. Keep `docs/decisions.md` in the controller's area for implementation choices; platform decisions go to contain-iaas.

Definition of done for release 1: configuration changes merged to `main`, whether from a bootstrap build or from the enablement pipeline, reach every node of the Management Cluster and of each Hypervisor Cluster, without a reboot where Talos allows it and through an approved drain and reboot where it does not; drift is detected and corrected within the documented rules; no reboot ever happens without an approval for that exact change; and rollouts survive controller restarts.

## 19. Publishing the project

The intent is to publish the controller under its Apache-2.0 licence once it is more mature. What makes it worth publishing is its scope: tuppr and kangal-patch upgrade Talos versions, and nothing in the community applies Talos machine configuration from Git to running nodes outside a commercial product. Keeping versions with tuppr, decision 20, keeps the project complementary to tuppr instead of competing with it.

Gates before the repository goes public:

1. The controller has run against a real Talos cluster through Phase 6 acceptance.
1. The Kubernetes version hold in section 9.5 is built.
1. The neutrality work below is done.

Status: the end-to-end tests cover the approval gate and an approved drain and reboot on QEMU, but not the stale approval, a drain blocked by a PodDisruptionBudget, a node that does not return, or an existing cordon. The Kubernetes version hold is not built. The neutrality work has started.

| Area | Today | Needed |
| :--- | :--- | :--- |
| Token grammar and layout | `${bootstrap-secret:<group>.<key>}` follows bob's `bootstrap-secrets.yaml`, and the layout under `reconciliation/clusters/<cluster>/.generated/talos/` follows the reconciliation repository. | Document the token families, `node.yaml` and the directory layout as a general contract, with the `bootstrap-secret` family optional. Accept configurations without tokens, and a cluster Secret format that someone without bob can produce. |
| Composer | `cmd/compose` is written for the Tekton enablement task and Conductor's per-node patches. | Keep it in the image, documented as one optional way to produce the contract. |
| Terms and links | The docs speak of the Management Cluster, Hypervisor Clusters, the ZoneGroup, Tier 0, bob, Conductor and the enablement pipeline, and link into contain-iaas. | Describe a management cluster that manages Talos clusters. Move the Contain deployment to a page of its own, and replace links into contain-iaas with the facts they stand for. |
| Instance facts | The plan, samples and operations pages name cna1, its Talos version and its single control-plane Management Cluster. | Remove them. State the single control-plane rule for any cluster the controller runs on. `config/samples/` holds generic objects. |
| Source namespace | Done: `--allowed-source-namespaces`, section 12. | Nothing. |
| Integration tests | `make test-e2e` creates disposable clusters with `talosctl cluster create`, Docker or QEMU, and adopts what they run. | Nothing for publishing. Section 14 lists the scenarios still to build. |
| Agent and contributor rules | `AGENTS.md` defers to the containdk workspace and `contain-iaas/AGENTS.md`. | Self-contained contribution rules: commits, comments, testing and the safety rules. |
| API group | `talos.netic.dk`. | Nothing: it stays, because Netic publishes the project. |
| Decision record and security notes | `docs/decisions.md` and `docs/security.md` refer to Tier 0 controls and contain-iaas records. | Keep the reasoning, and drop the platform-specific controls and instance facts. |

The `component-*` repository that packages the controller for Contain distributions stays internal.

The repository itself needs more than neutral text:

| Area | Today | Needed |
| :--- | :--- | :--- |
| History | Kept: the decision trail is worth more than a clean start. A `gitleaks` scan of every commit finds only the placeholder secrets bundle in `pkg/machineconfig/placeholder/`, which `.gitleaksignore` records as intended. Older commits name cna1 and an internal Git host. | Nothing beyond a fresh scan just before the switch. |
| Pull requests and issues | Their text discusses Contain sites and internal repositories. | Read them before the switch; close or edit what should not be public. |
| Renovate | Extends `local>containdk/renovate-config`, which is internal. | An inline configuration or a public preset. |
| Community files | None. | `SECURITY.md`, `CONTRIBUTING.md`, `CODEOWNERS`, issue and pull request templates. |
| Image | No release has been published. | A public GHCR package, signed provenance on release builds. |
| Fork pull requests | Not possible while the repository is internal. | Require approval before workflows run for outside contributors; the `e2e-qemu` label runs a fork's code under `sudo` on a GitHub-hosted runner. |
| Switch | Not started. | Netic's sign-off, then the visibility change. Both are human steps. |

The project is Netic's, and Netic builds Contain on it. The README may say so in a sentence and link to Contain. The documentation stays about the controller: Contain appears as one way it is deployed, never as a requirement or an advertisement.
