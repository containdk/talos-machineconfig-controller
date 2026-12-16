# Talos machine configuration controller, implementation plan

Revision 3. Supersedes the first proposal after review against the Contain platform and its day-2 pipeline.

Netic wrote this plan to build the controller for Contain. The design of the controller itself is general, and this plan describes it in general terms. Where the plan covers work in Contain's own tools, it says so, and [contain.md][contain] describes how Contain integrates and deploys the controller.

## 1. Objective

Build a Kubernetes controller that applies Talos Linux machine configuration to running nodes from a Git repository, over the Talos API. In Contain it closes the outstanding "machine configuration reconciler" item of the platform's design for its hypervisor clusters.

The controller runs on one cluster, the management cluster, and manages:

- the management cluster's own Talos nodes;
- any number of other Talos clusters. Contain runs up to six per site.

The division of labour:

- Something renders per-node Talos patches into the configuration repository. In Contain that is the cluster type's Helm chart, rendered at bootstrap and by a CI pipeline on day 2.
- A composer step, one Go package used wherever configuration is written, turns the patches into a complete machine configuration per node and writes it into the repository with every secret field replaced by a token. It needs no secret to run.
- Flux source-controller fetches the repository once the change has merged to `main`.
- The controller resolves the tokens from a Secret, validates, compares against the node, and applies without a reboot.

Target Talos version is 1.14. Implementation is Go with controller-runtime.

### 1.1. Design principles

1. Git is the desired state. The controller applies what the composer rendered and a pull request reviewed, or composes a cluster's reviewed patches itself through the same composer ([decisions.md](decisions.md) entry 45).
1. No secret is stored in Git and none is needed to render. Secret fields travel as tokens and are resolved in memory by the controller alone.
1. The controller is generic. It has no knowledge of topology, cluster types, patches or the context of the tool that renders them.
1. One composer. Bootstrap and day 2 produce the configuration through the same code, so the first commit matches what was installed and a re-run changes nothing.
1. The controller never reboots a node without an approval scoped to the exact change. Given that approval, it drains, reboots and verifies, so the operator decides and the controller executes safely.
1. Drift correction is reconciliation towards Git; a reboot is a deliberate operator decision, never automatic remediation. An upgrade is the same kind of decision.
1. One authentication path: the mTLS `talosconfig` each cluster is installed with.
1. Health gates progression between nodes, including non-disruptive changes.
1. Reconciliation is idempotent and survives controller restarts.
1. etcd quorum and the per-cluster disruption budget are never knowingly violated.
1. The API stays small. One cluster resource, one config-set resource.

## 2. Research and validation

Read before design, in this order:

- For the Contain integration: Contain's documentation of its reconciliation repository, hypervisor cluster bootstrap, administrative tiering and platform principles; the machine configuration code in its bootstrap tool; and an earlier proof of concept, as prior art only.
- Talos 1.14 docs on editing machine configuration and the `machinery` Go packages for parsing, validation, the `MachineConfig` resource and `ApplyConfiguration`.
- Flux source-controller: the `GitRepository` artifact contract, `sparseCheckout`, digest verification.
- tuppr, for the shape of CEL health checks, failure handling and its placement policy. tuppr is AGPL; read, do not copy.

Verify, and record in the decision record:

- what `--mode=auto` does in 1.14 for a change that needs a reboot, now that `--mode=reboot` is gone;
- whether apply in `no-reboot` mode fails or silently defers a reboot-requiring change;
- which fields of the `MachineConfig` resource read back differ from what was applied, so the comparison can normalise them;
- which fields Talos ignores on an installed node, starting with `machine.install`;
- how the `${bootstrap-secret:...}` tokens interact with multi-document configuration.

Deliverables: a decision record and `docs/research.md` in the controller's repository. The findings went into [decisions.md][decisions] and [reboot-classification.md][reboot-classification].

## 3. The pipeline and the contract

### 3.0. How a configuration change reaches Git

A change to a cluster's configuration starts as a change to its per-node Talos patches, made by hand or rendered by a tool. No Talos tooling is involved in rendering them.

Composition turns the patches into complete configurations. Composing usually needs the cluster's secrets, which is why it tends to run on a workstation at installation and nowhere else. The composer here needs none, so a CI pipeline can run it on every change:

1. For each cluster whose patches changed, generate the base configuration with the Talos machinery from a fixed, committed placeholder secrets bundle.
1. Apply the rendered patches in order.
1. Validate in strict mode.
1. Replace every secret-bearing field with its token, by field path, not by value search.
1. Write `machineconfig.yaml` and `node.yaml` per node, in the same commit as the patches.

The placeholder bundle makes the output deterministic and lets the pipeline run without any cluster secret. A merge gate on the pipeline then proves that the configuration composes and validates, and the pull request diff shows the exact per-node change.

At installation, the tool that installs the cluster composes with the real secrets as before, and runs the same composer with the placeholder bundle to write the Git copy. Both calls go through the shared package, and the installation tool keeps no composition logic of its own. Any step it adds outside the patches moves into the shared composer or into a patch, or the next composition would silently remove it.

[contain.md][contain] section 2 describes how Contain runs this pipeline.

### 3.1. The shared package

One Go package, `pkg/machineconfig` in the controller repository, used by the `compose` command, by any tool that writes configuration, and by the controller. Tools outside the repository import it by release tag. It owns:

- the composer: base generation, patch application, strict validation, with a version contract that must match the Talos version the patches were written for;
- the list of secret-bearing field paths and the tokenization by path;
- the token grammar and the resolution of both token families;
- the on-disk layout below.

### 3.2. Layout in the configuration repository

```text
<path>/<node>/
├── machineconfig.yaml   # complete, validated, secrets tokenized
└── node.yaml            # name, role, zone, Talos API address
```

`<path>` is the directory a `MachineConfigSet` names, one per cluster. Contain uses `reconciliation/clusters/<cluster>/.generated/talos`.

The node set of a cluster is the set of directories. There is no node list anywhere else.

`node.yaml`:

```yaml
name: cp-1
role: controlplane        # controlplane | worker
zone: zone-a
address: 192.0.2.11       # where apid answers
```

`node.yaml` is written with the patches, by whatever renders them, from the node list it already has. The composer copies it. That keeps the controller free of any topology knowledge.

### 3.3. Tokens

Two families, both left unresolved in Git:

- `${bootstrap-secret:<group>.<key>}`, for values from a second file in the cluster Secret, `bootstrap-secrets.yaml`. These sit in string fields, so patches carry them through composition unchanged.
- `${talos-secret:<path>}`, for the fields the Talos secrets bundle populates, such as `cluster.ca.key`, `machine.token` and `cluster.id`. The composer writes these by field path after validation, so a certificate field never has to hold a token while the typed configuration is in memory.

Resolution is the inverse: load the file as a document tree, set the secret paths from the Secret, substitute the string tokens, then parse and validate with the machinery. An unresolved token after resolution is an error. The composer and the resolver share the path list, so the two cannot drift apart.

### 3.4. The cluster Secret

One Secret per cluster on the management cluster, in the controller's namespace, with two keys: `talos-secrets.yaml` and `bootstrap-secrets.yaml`.
Only the controller reads it. The composer never does.
Who writes it and when is up to the installation.

### 3.5. Order of operations

1. A change to the patches, or to the inputs they are rendered from, lands on a branch.
1. The patches are rendered and the composer writes the configurations.
1. The result is committed, the merge gate passes, and a human merges to `main`.
1. The controller sees the new artifact and rolls it out, section 8.

A repeated composition with unchanged inputs produces an identical tree, and the controller does nothing.

## 4. Architecture

One deployment on the management cluster.

### 4.1. Source resolver

- Watches the controller's own Flux `GitRepository`, see section 6.
- Waits for a ready artifact, downloads it, verifies the digest.
- Extracts only the requested path, rejecting path traversal, symlinks and oversized archives.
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

The management cluster uses the in-cluster client. Any other cluster uses a `kubeconfig-<cluster>` Secret. Talos connectivity never depends on the target Kubernetes API.

### 4.5. Rollout coordinator

Deterministic node order, the per-cluster disruption budget, one disruptive operation per cluster at a time, and health-gated progression.

### 4.6. Reconciler

Ties the above together per `MachineConfigSet`, persists progress in status, and requeues.

## 5. Kubernetes API

API group `talos.netic.dk/v1alpha1`. Two namespaced kinds.

The kind `TalosConfig` from the first proposal is dropped: it is the Cluster API Talos bootstrap provider's own kind, and that provider can run on the same clusters, as it does on Contain's hypervisor clusters for tenant clusters.

### 5.1. TalosCluster

```yaml
apiVersion: talos.netic.dk/v1alpha1
kind: TalosCluster
metadata:
  name: workload
  namespace: talos-system
spec:
  talosconfigSecretRef:
    name: talosconfig-workload
  kubeconfigSecretRef:          # omitted for the management cluster
    name: kubeconfig-workload
  secretsSecretRef:
    name: talos-secrets-workload
  disruptionBudget:
    maxUnavailable: 1
```

All Secret references are in the resource's namespace. TLS verification is mandatory. There is no insecure mode and no Kubernetes-side Talos API access.

### 5.2. MachineConfigSet

```yaml
apiVersion: talos.netic.dk/v1alpha1
kind: MachineConfigSet
metadata:
  name: workload
  namespace: talos-system
spec:
  clusterRef:
    name: workload
  sourceRef:
    kind: GitRepository
    name: talos-machineconfig
  path: clusters/workload/talos
  interval: 10m                  # drift detection
  rollout:
    maxUnavailable: 1
    rebootPolicy: Manual           # Never | Manual
    approvedReboot:                # set by a commit once RebootRequired names the digest
      digest: sha256:...
      id: change-1234              # optional; a new value approves another run of the same digest
    window:                        # optional: when disruptive operations may start
      timeZone: Europe/Copenhagen
      recurring:
        - days: [Tuesday, Thursday]
          start: "22:00"
          duration: 4h
    drain:
      timeout: 30m                 # sized for VM live migration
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

The controller has its own `GitRepository`, proposed as `talos-machineconfig`, on the configuration repository and branch.
A `GitRepository` that already serves Flux Kustomizations usually checks out other paths, and the controller needs every managed cluster's directory and nothing else. In Contain, the existing `rollout` object covers one cluster's generated tree.

```yaml
spec:
  sparseCheckout:
    - clusters/management/talos
    - clusters/workload/talos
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
1. Otherwise, in `DiffOnly` mode, which a new set starts in, record the differing paths and their classes in status and stop. Nothing is applied until an operator sets `Reconcile`. Running a cluster in `DiffOnly` until every node reports no changes proves that the tree in Git reproduces what the nodes run.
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

- A new directory whose address answers no Talos API is reported as `AwaitingNode` and skipped. It does not count against the budget and does not fail the set. It is picked up once the node is installed and apid answers.
- A directory that disappears leaves the node untouched. The controller drops it from status and emits an event. Removing a node from a cluster is an operator procedure outside this controller.
- A change that moves a node's address is applied over the address recorded in status from the previous reconciliation, and verified over the new one. Status keeps the last address that answered for exactly this case.

## 8. Rollout engine

A persisted state machine per set, with per-node state.

States: `OutOfSync`, `Pending`, `Preflight`, `AwaitingApproval`, `Applying`, `Verifying`, `Committing`, `Draining`, `Staging`, `Rebooting`, `Recovering`, `Completed`, `Paused`, `Failed`.

`OutOfSync` is the report of `DiffOnly` mode. The non-disruptive path is `Pending`, `Preflight` with the dry run, `Applying` with the try, `Verifying`, `Committing`, `Completed`. The disruptive path is `Pending`, `Preflight` with the dry run, `AwaitingApproval`, `Draining`, `Staging`, `Rebooting`, `Recovering`, `Verifying`, `Completed`. Only the disruptive path cordons, drains or reboots. A configurable cooldown separates one node's completion from the next node's start.

Node order: control planes last within a cluster, and within each role a stable sort on the node name. The budget is `maxUnavailable` across nodes already unavailable before the rollout plus nodes in progress.

Failure handling as in the first proposal: persist, pause, do not advance, emit a condition and an event, require explicit resumption through `suspend` or a resume annotation. A timed-out operation is re-observed before it is called failed.

## 9. Drain and reboot

The controller executes reboots; it never decides them. `rebootPolicy` is `Never` or `Manual`, default `Manual`. There is no `Automatic`: the clusters the controller manages are often the ones the rest of a platform runs on, an unattended reboot there is autonomous remediation on the most privileged infrastructure, and a disruptive operation should be an explicit GitOps commit. Contain's platform principles rule it out for that reason.

### 9.1. Approval

When a rollout needs a reboot, the controller reports `ApprovalRequired` with the rollout digest. The operator approves by setting `spec.rollout.approvedReboot.digest` to that value. Since the `MachineConfigSet` manifest is itself reconciled by Flux, the approval is a commit to the repository Flux applies it from, reviewed and merged like any other, which gives every reboot an audit trail. An annotation on the live object is accepted as a break-glass path and reported as such.

An approval names one digest. A new revision changes the digest and invalidates the approval. An approval for a cluster covers every node of that rollout, applied one node at a time under the budget. It applies to one run of the rollout: a later run of the same digest, as after drift, needs an approval with a new `id`, and the use is recorded on the nodes so that it survives a restore of the management cluster's etcd, decision 32.

### 9.2. Drain

1. Record whether the node was already cordoned, so the controller only ever uncordons what it cordoned.
1. Cordon.
1. Evict through the Eviction API, respecting PodDisruptionBudgets and termination grace periods. Skip DaemonSet and mirror pods. Never force-delete.
1. Wait for the evictions to complete, within `drain.timeout`. On timeout or a blocked eviction, pause with the blocking pod named.

On a node that runs KubeVirt, draining means moving its VMs. An eviction of a KubeVirt virtual machine instance with a live-migration eviction strategy triggers a migration, so the drain timeout is sized for migration, not pod restarts, and the preflight checks that the remaining nodes have capacity for the VMs on the node. Volume detachment after migration is waited for before the reboot. This is where tuppr's `waitForVolumeDetach` and `placement` ideas apply, and the Phase 0 research covers how KubeVirt VMs and their PodDisruptionBudgets behave under eviction.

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

### 9.4. Control planes and the cluster the controller runs on

Control planes are rebooted last, one at a time, only while etcd has quorum with that member down. Learners do not vote and are left out of that arithmetic; a member with an etcd alarm raised counts as unhealthy; and a control plane is verified only when its own `kube-apiserver` pod serves, since node Ready only means the kubelet runs. When the cluster the controller runs on has one control-plane node, the controller always pauses before rebooting that node and reports why: the controller and the API it needs would go down together, and no self-preservation scheme can demonstrate a safe handoff there. The operator reboots that one node by hand, and the controller verifies it afterwards like any other. The only control plane of a cluster the controller reaches from outside is rebooted like any other node once the rollout is approved; its Kubernetes API is down while it reboots, and section 9.6 expects that outage.

The controller runs with a second replica on another node, so the node the leading replica runs on is upgraded by the other one. Before the drain of its own node, the leader records a handover in the rollout's status, naming the digest, the node, itself, the replicas running on other nodes and a deadline of three lease durations, and gives up leadership. The other replica takes over the same rollout, finds the handover, and upgrades that node a single time. It continues only when its own process was already running when the handover was recorded and it took the released lease before the deadline; otherwise it cannot tell a clean handover from one an outage interrupted, and holds the rollout for an operator. When no second replica runs on another node, the rollout pauses before the drain. Decision 37 records how.

### 9.5. Holds

Under `spec.rollout.talosUpgrade: External`, another tool such as tuppr upgrades the nodes, and the holds below keep the two apart. The tuppr hold applies under every policy. tuppr and this controller act on the same nodes and know nothing of each other, so the controller holds while tuppr is at work. A `TalosUpgrade` or `KubernetesUpgrade` in the target cluster in any phase other than completed or failed, and not suspended, holds every new step: nothing is dry-run, tried, drained or rebooted until it finishes, while a node already mid-try or mid-reboot finishes. A node whose Talos version differs from the one its configuration was composed for, read from the installer image tag, waits in preflight for the upgrade. Both holds show in the node and rollout messages.

A Kubernetes version hold sits beside it. tuppr's `KubernetesUpgrade` rewrites the kubelet and control-plane images on the nodes outside Git, so once it completes, a Git copy that lags would downgrade them as a live change. A node whose kubelet version, as its Kubernetes Node reports it, differs from the tag of its composed kubelet image waits in preflight when the composed version is newer, and pauses with the reason `KubernetesDowngrade` when it is older. The composed kube-apiserver, kube-controller-manager and kube-scheduler images of a control plane are held the same way against the version its own kube-apiserver pod runs. The images are read from the v1alpha1 document or the component documents, as written. A configuration that names no image runs Talos's default and holds nothing, unless the node's active configuration names a version, as `upgrade-k8s` writes one: dropping it pauses the node the same way. A version the controller cannot observe holds nothing. Decisions 20 and 22 record why.

tuppr holds for nothing outside itself, so it can start an upgrade during this controller's drain or reboot. Section 17 lists the ways to close that.

Under `spec.rollout.talosUpgrade: Controller`, the supported path, the controller upgrades Talos itself, decisions 23 and 24. The Talos version hold then becomes the trigger: after the approval, the node is drained, upgraded and rebooted, and its configuration applies once it runs the new version. `External` stays the default, so a cluster that another tool upgrades keeps the holds above. Kubernetes upgrades follow the same pattern under `spec.rollout.kubernetesUpgrade: Controller`, decision 31; under `External`, the Kubernetes version hold applies. Before any installer is pulled, the upgrade is refused when the installer names no digest, when the step skips a Talos minor release or the Talos support matrix refuses it, and when a Kubernetes version the node runs or its configuration names is outside what the target release supports; decisions 25 to 27. The installer is pulled and installed as `<repository>@<digest>`. The pull and the install run outside the reconcile, which records their intent, shows their progress and reads their result, and the disruption lease is renewed while they run; decisions 35 and 36. The Kubernetes check against the support matrix also runs without an upgrade, so a composed kubelet version the node's Talos cannot run is refused before it is tried.

Under `spec.rollout.kubernetesUpgrade: Controller` the Kubernetes version hold becomes a trigger as well, decision 31. After the approval, the rollout moves the API servers, then the controller managers and schedulers, then the kubelets of control planes and workers, one node at a time through the live path, each with an intermediate configuration that changes only those images. `External`, the default, keeps the hold, and when Kubernetes reports no version the node's active configuration stands in for it.

### 9.6. Outages and restarts

The controller holds a rollout on its own when it cannot see what happened, and a person decides when it continues. A hold is recorded in `status.rollout.hold` and ends only with a resume.

- The Kubernetes API of the cluster being rolled out stops answering while a node is in progress, from the try or the drain to the verification. After a grace period of 30 seconds the rollout is held, and stays held when the API returns. The one exception is the outage the controller causes: while the only control plane of a cluster it reaches from outside reboots and recovers, within that node's timeouts.
- A new leader finds a rollout with a node in a disruptive step, `Draining` to `Recovering`. The previous leader may have been cut off by an outage of the management cluster's own API, where it could not record a pause, so the new leader holds the rollout before it acts. It continues without a person only when it verifies a handover from the previous leader, section 9.4, or that the only control plane of a cluster it reaches from outside rebooted as expected and came back at its target.

Decisions 38 and 39 record how.

### 9.7. Upgrade window

`spec.rollout.window` names when disruptive node operations may start: weekly recurring windows read in an IANA time zone, absolute ranges, or both. Without one, they start at any time. A drain with its reboot or Talos upgrade, and a node's Kubernetes upgrade step, start only when the window stays open long enough for them to finish within the configured timeouts; a node otherwise waits in preflight, after its dry run and its approval. A drained node whose stage or install has not started when the window can no longer fit the rest is uncordoned and returned to service unchanged, and drained again in the next window. A node whose stage or install has started finishes its reboot and verification. A node that fails is held for an operator whatever the window. Live changes are not limited. Status reports whether the window is open, when it closes and when it next opens. Decisions 40 and 41 record the rules.

## 10. Health checks

Built in:

- Talos: API reachable, machine stage running, required services healthy (running with no failing health check, or finished, as a run-once service ends), applied configuration matches.
- Kubernetes: API reachable, node Ready, no unexpected taints or pressure conditions.
- Cluster: etcd members healthy and quorum intact, no earlier rollout node still unavailable, budget respected.

Optional: CEL expressions over Kubernetes objects of the target cluster, in tuppr's shape, so operators learn one syntax for upgrades and configuration.

Health must hold for the stabilisation period before the next node. Initial defaults are thirty seconds after an apply and ten minutes of timeout, to be validated in integration tests.

## 11. Multi-cluster coordination

Each `TalosCluster` has its own credentials, clients, lease and progress. One disruptive operation per cluster at a time, enforced by a Lease named after the cluster. Failures in one cluster never block another, and no reconcile waits for a long Talos call: installer pulls and installs run in a runner on the leader, which stops them when leadership is lost, decision 35. State is re-observed from Talos and Kubernetes after a restart or a leadership change; leader election alone is not an exactly-once guarantee.

## 12. Security

- The controller holds `os:admin` credentials for every cluster it manages, so it runs on the management cluster and reads only a Git source on that cluster. The namespaces its sources may live in are set with `--allowed-source-namespaces`; the shipped Deployment allows `flux-system` only, and an empty flag allows only each `MachineConfigSet`'s own namespace.
- The cluster Secret holds a cluster's Talos PKI. That is a new place for those keys, beside wherever the secrets bundle was kept after installation. The decision record must cover custody, rotation and audit under the same controls as the cluster's other administrative secrets.
- Secrets and resolved configuration exist in memory only. Logs carry digests and field paths, never values.
- RBAC: read the Flux source, read Secrets in its namespace only, write its own kinds' status, create events and leases.
- Documented Talos roles per operation: `os:reader` for health, `os:admin` for apply, reboot, and reading the `MachineConfig` resource, which Talos marks sensitive.

## 13. Milestones

### Phase 0. Research and decision record

Section 2. Acceptance: the decision record is accepted, the comparison rules are written down, every Talos 1.14 behaviour the design relies on is backed by docs or a test, and the open questions in section 17 have owners.

### Phase 1. The composer and the contract

- Extract the token grammar, substitution and composition from Contain's bootstrap tool into the shared package.
- Add the `talos-secret` token family, the secret field path list, tokenization and resolution.
- Add the placeholder secrets bundle and the deterministic Git copy.
- Add the `compose` command and ship it in the controller image.
- Contain's integration: render `node.yaml` with the patches, write the tree at bootstrap, and run the composer in the CI pipeline. [contain.md][contain] section 2 describes the result.

Acceptance: a composition at installation and one in the pipeline, from the same inputs, produce byte-identical trees, no secret value appears in Git, and the gate fails on a patch that does not compose or validate.

### Phase 2. Controller scaffolding

Kubebuilder project, both kinds, generated CRDs, manager, health and metrics endpoints, envtest, CI.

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

Section 9: approval by digest, cordon and drain with VM migration, staged apply, reboot, recovery, uncordon, the control-plane and single-control-plane rules.

Acceptance: a reboot-requiring change waits for an approval, an approval for an older digest is ignored, PodDisruptionBudgets are respected, a blocked drain pauses with the pod named, a node that does not return pauses the rollout, a pre-existing cordon survives, and the only control plane of the cluster the controller runs on is never rebooted by the controller.

### Phase 7. Packaging and operations

A release image and manifest, and packaging for Contain. Metrics, events, structured logs, pause, resume, approval and recovery procedures in [operations.md][operations], example manifests in `config/samples/`.

Acceptance: the controller reaches a real installation through its normal deployment path, operators inspect progress and approve reboots with Git and kubectl, and no reboot happens through an undocumented path.

Status: metrics, events and alerts are built, decisions 42 and 43. [metrics.md][metrics] lists the metrics, the alerts in `config/prometheus/` and the inhibition of node alerts during a disruptive rollout; [operations.md][operations] section 16 lists the events and how to route them. The release image, the packaging and a run on a real installation are still open.

## 14. Testing

Unit: token substitution both ways, comparison, rollout planning, state transitions, health-gate decisions, artifact verification.

envtest: CRD validation, reconciliation, conditions, watches, lease behaviour.

Fake Talos and Kubernetes clients: timeouts, partial failures, restarts, temporary unavailability, revision change during rollout.

Disposable Talos clusters, created with `talosctl cluster create`, for integration. `make test-e2e` runs them, and `test/e2e/README.md` describes the harness. The Docker provisioner runs anywhere Docker does, but Talos in a container cannot reboot and has no boot ID, so it covers scenarios 1, 3 and 5. The QEMU provisioner needs root and adds 2, 4 on the workers and the drain blocked by a PodDisruptionBudget in 6; the control plane also runs the controller there, so it pauses on the controller-node gate instead of rebooting.
With three control planes, QEMU runs a Talos upgrade of every node and a Kubernetes minor upgrade of a cluster the controller runs in with two replicas, and adds 9 with quorum, 19, 21 during a drain, 22 and 23.

Every scenario below is covered at the cheapest layer that proves it.
Unit means `rollout.Decide` in `internal/rollout`.
Fakes means the reconciler with envtest, the real `rollout.Decide` and the fake Talos and Kubernetes clients in `internal/controller`; the scenario tests there are named `TestScenario...`.
A controller restart in the fakes is a new reconciler over the same clients, so everything held in memory is lost.

| # | Scenario | Unit | Fakes | e2e |
| :--- | :--- | :--- | :--- | :--- |
| 1 | No change. | Yes | Yes | Docker, QEMU |
| 2 | Non-disruptive change on a worker and on a control plane. | Yes | Worker | QEMU |
| 3 | Change that needs a reboot without approval: `ApprovalRequired` is set, nothing is drained or rebooted. | Yes | Yes | Docker, QEMU |
| 4 | Change that needs a reboot with approval: worker drained, staged, rebooted, verified, uncordoned. | Yes | Yes | QEMU |
| 5 | Approval for a stale digest after a new revision: ignored. | Yes | Yes | Docker, QEMU |
| 6 | PodDisruptionBudget blocks the drain; a VM live migration exceeds the drain timeout. | Yes | Drain result fed back | QEMU, PodDisruptionBudget only |
| 7 | Node does not return after the reboot: the node fails, the rollout pauses, the node stays cordoned. | Yes | Yes | No |
| 8 | Controller restart during a drain and during a reboot: no second cordon, stage or reboot. | Yes | Yes | No |
| 9 | Control-plane reboot with and without etcd quorum margin; a management cluster with a single control plane pauses. | Yes | Yes | QEMU: controller-node gate; three control planes, one at a time with quorum |
| 19 | The leader's own node: handed over to the other replica, which reboots it once; the leader's restarted process waits for it; a replica started after the handover holds; no second replica pauses before the drain. | Yes | Two managers in envtest | QEMU, three control planes: a handover, and an outage between handover and takeover |
| 20 | The target's Kubernetes API stops answering during a drain on a cluster with three control planes: held, still held when it answers, nothing sent until a resume. The only control plane of a remote cluster reboots through its own outage and continues. | Yes | Yes | No |
| 21 | A restart during an outage while a node reboots: the new leader holds, and touches nothing until a resume; a restart while the only control plane of a remote cluster reboots continues once it is back at its target. | Yes | Yes | QEMU, three control planes, during a drain |
| 22 | The upgrade window closes while a node is drained and before its install: the node returns to service unchanged, and no node is touched until the next window. | Yes | Yes | QEMU, three control planes |
| 23 | A Kubernetes minor upgrade in steps after an approval: no kubelet, controller manager or scheduler is ever newer than an API server. | Yes | Yes | QEMU, three control planes |
| 10 | Invalid or token-incomplete configuration: stalled before any Talos call; a rollout already running finishes from its snapshot. | Dry-run rejection | Yes | No |
| 11 | Talos API unavailable; Kubernetes API unavailable: no write while unreachable, and without the Kubernetes API the budget blocks disruption. | Yes | Yes | No |
| 12 | Controller restart mid-rollout: a restart before every reconcile still tries and commits once. | Yes | Yes | No |
| 13 | New revision during a rollout: the pinned rollout finishes, then the new revision rolls out. | Yes | Yes | No |
| 14 | A managed cluster unreachable while another cluster's set rolls out. | No | Yes | No |
| 15 | Two sets targeting one cluster: the newer one stalls. | No | Yes | No |
| 16 | Unhealthy nodes exhausting the budget. | Yes | Yes | No |
| 17 | Secret rotation between builds: idle, the new digest rolls out; during a rollout, the digest mismatch pauses it. | No | Yes | No |
| 18 | Topology change: a node added before it is installed, a node removed, a node's address changed. | Added, removed | Yes | No |

## 15. Repository and structure

The controller lives in its own repository, `containdk/talos-machineconfig-controller`: a Go module at the root, `vX.Y.Z` tags, and `ci.yaml` and `cd.yaml` workflows building the image. Contain packages it for its distributions from a separate repository.

The shared package lives here too, under `pkg/`, so tools that write configuration import it by tag. Keeping it in one of those tools would force the controller to import that tool's module, and Contain's bootstrap tool is not versioned as a module of its own.

```text
talos-machineconfig-controller/
├── api/v1alpha1/                  # TalosCluster, MachineConfigSet
├── cmd/
│   ├── controller/
│   └── compose/                   # the composer binary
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

The composer binary ships in the same image as the controller, so one tag pins both halves of the contract, and a pipeline that runs the image and a tool that imports the package move together when they pin the same tag.

## 16. Out of scope

Provisioning and bootstrap, patch rendering, composition inside the controller, secret generation, templating, automatic reboots, forced eviction, a separate rollout kind.

## 17. Open questions

1. Whether `node.yaml` should carry more than the four fields, for example the bootstrap-node flag.

Raised while building the first draft:

1. Talos applies bootstrap manifests (inline and extra manifests, CNI, CoreDNS, proxy) only when the object does not exist yet, so a change to them reaches the cluster neither live nor through a reboot. They are classified as needing a reboot today. They need either a fourth diff class or a move out of machine configuration into Flux.
1. Public certificates are tokenized too. Leaving them in clear would put the placeholder certificates into Git and onto nodes.
1. A secrets bundle with an AES-CBC encryption secret cannot be resolved. Bundles that Talos generates today use secretbox.
1. A rollout restarted by drift has the same digest as the approved one, so an approval still in spec allows another reboot. Decide whether an approval is consumed by its rollout. Status: closed by decision 32. An approval applies to one run; the run's use is recorded on the nodes' META partitions, so it also survives an etcd restore of the cluster the controller runs in, and a second run of the same digest needs an approval with a new `id`.
1. A failed apply or stage action fails the node only at the health or reboot timeout. Feeding action errors into `Decide` would shorten that. Status: closed by decision 33, which builds on decisions 12 and 15. A rejection stops the node at once, a transport failure is retried at most three times, and a failure on the last attempt, including a reboot's, fails the node without waiting for the timeout.
1. Which namespace holds the controller's `GitRepository`, and where its credentials come from.
1. Two ideas from the openresearch talos-lifecycle project are not taken yet: an etcd snapshot before every control-plane reboot, which needs a place to put it, and Talos's own cluster health check API as a built-in gate beside the CEL checks.
1. From the comparison with Omni: an explicit check that a node is in maintenance mode, and a per-node hold an operator can set to keep one node out of every rollout. Both are built: the hold is decision 29 and the maintenance-mode check decision 30.

Raised by the review of tuppr and kangal-patch, decision 20, and by decision 24:

1. How the controller upgrades Kubernetes, which decision 24 gives it. The images are live configuration that is already in Git, and applying them here stops `talosctl upgrade-k8s` from rewriting node configuration outside Git. It needs an approval for a change of a component's version; one component at a time across the cluster, control planes before workers, the opposite of today's order; a home for kube-proxy and the other bootstrap manifests Talos applies only once, see the bootstrap manifests item above; and the removed-API check `upgrade-k8s` runs, which fits a CI pipeline better than the controller. Status: built behind `spec.rollout.kubernetesUpgrade: Controller`, decision 31, which approves the upgrade and moves the API servers, then the controller managers and schedulers, then the kubelets, one node at a time. Still open, from the parts of `upgrade-k8s` decision 31 names for reuse: the removed-items check, `NewChecks` from `github.com/siderolabs/go-kubernetes/kubernetes/upgrade`, for API resources, feature gates, admission plugins and flags the target version removes, in preflight before the approval; pulling the new images on every node before the `APIServer` step; and the bootstrap manifests, through Talos's `PerformManifestsSync` or a GitOps tool.
1. Under `talosUpgrade: External`, how tuppr learns that this controller is disrupting a node. Either the controller sets tuppr's `tuppr.home-operations.com/suspend` annotation on its upgrade objects during disruptive steps, which writes to objects Flux owns, or tuppr gains an external lock upstream, such as a Lease it checks before each node.
1. Alertmanager silences held during a disruptive rollout, as tuppr holds for its upgrades, and rollout progress and pauses reported through events and the Flux notification controller. Status: decided. The controller creates no silences; it exports the nodes it is disrupting as a metric that an Alertmanager inhibit rule or an alert expression uses, decision 43. Every pause, approval wait, node failure and completed rollout raises an event. The Flux notification controller accepts Flux kinds only, so alerts on the metrics through Alertmanager are the route, and an event exporter the route for the events, decision 42.

Raised while building the Kubernetes version hold, decision 22:

1. A rollout pinned before a `KubernetesUpgrade` that pauses with `KubernetesDowngrade` after it cannot finish, and the revision that names the new version waits for it, section 6. The same holds for a rollout paused by a rejected dry run. The controller needs a way to let a newer revision replace a paused rollout, or to pin the Kubernetes version outside the snapshot. Status: under `kubernetesUpgrade: Controller` nothing rewrites the images outside Git, so the Kubernetes case does not arise, decision 31. Under `External`, and for a rejected dry run, decision 34 lets a newer revision replace a rollout paused for a reason its configuration causes, while no node is in the middle of a change. A rollout waiting for an approval, or paused with `RebootDisabled`, still holds a newer revision back.

## 18. Working instructions

Work incrementally. Phase 0 and Phase 1 come first and end in a decision record and in the changes to the tools that write configuration. Do not start the controller until the contract is merged.

For each phase: a short design, the interfaces, the smallest increment, tests, lint and build, unresolved assumptions, and the next step. Prefer the Talos machinery and controller-runtime over shelling out. Keep `docs/decisions.md` for implementation choices.

Definition of done for release 1: configuration changes merged to `main`, whether written at installation or by a pipeline, reach every node of the management cluster and of each managed cluster, without a reboot where Talos allows it and through an approved drain and reboot where it does not; drift is detected and corrected within the documented rules; no reboot ever happens without an approval for that exact change; and rollouts survive controller restarts.

## 19. Publishing the project

The intent is to publish the controller under its Apache-2.0 licence. What makes it worth publishing is its scope: nothing in the community applies Talos machine configuration from Git to running nodes outside a commercial product. The controller also upgrades Talos, decision 24, and `talosUpgrade: External` leaves that to another tool such as tuppr or kangal-patch. That keeps the project usable beside the upgrade tools the community already runs.

Gates before the repository goes public:

1. The controller has run against a real Talos cluster through Phase 6 acceptance.
1. The Kubernetes version hold in section 9.5 is built.
1. The neutrality work below is done.

Status:

1. Mostly met. The end-to-end tests on Talos in QEMU cover the approval gate, an ignored approval for another digest, a drain blocked by a PodDisruptionBudget that names the pod, a cordon that survives, an approved drain and reboot of each worker, and the control plane the controller runs on, which it never reboots. A node that does not come back after a reboot is covered by unit tests with fake clients, not yet end to end. The same tests upgrade both workers from Talos 1.14.5 to 1.14.7 under `talosUpgrade: Controller`.
1. Met: decision 22.
1. Met: the table below.

| Area | Today | Needed |
| :--- | :--- | :--- |
| Token grammar and layout | Done: `docs/contract.md` describes the layout, `node.yaml`, both token families and the cluster Secret; configurations without tokens resolve, and `bootstrap-secrets.yaml` is optional. | Nothing. |
| Composer | Done: `docs/contract.md` section 6 documents `compose` as one of three ways to produce the layout. | Nothing. |
| Terms and links | Done: the documentation describes a management cluster that manages Talos clusters, and `docs/contain.md` describes the Contain deployment. | Nothing. |
| Instance facts | Done: no page names a Contain site or an internal issue, and `config/samples/` holds generic objects. | Nothing. |
| Source namespace | Done: `--allowed-source-namespaces`, section 12. | Nothing. |
| Integration tests | `make test-e2e` creates disposable clusters with `talosctl cluster create`, Docker or QEMU, and adopts what they run. | Nothing for publishing. Section 14 lists the scenarios still to build. |
| Agent and contributor rules | Done: `AGENTS.md` and `CONTRIBUTING.md` hold every rule a contributor needs, and refer to no internal repository. | Nothing. |
| Upgrade tool | Done: the controller upgrades Talos, and `External` serves users of another tool, decision 24. | Nothing. |
| API group | `talos.netic.dk`. | Nothing: it stays, because Netic publishes the project. |
| Decision record and security notes | Done: the decisions keep their reasoning and say where they follow from the Contain deployment. | Nothing. |

The repository that packages the controller for Contain distributions stays internal.

The repository itself needs more than neutral text:

| Area | Today | Needed |
| :--- | :--- | :--- |
| History | Kept: the decision trail is worth more than a clean start. A `gitleaks` scan of every commit on every branch finds only the placeholder secrets bundle in `pkg/machineconfig/placeholder/`, which `.gitleaksignore` records as intended. Older commits name a Contain site and its internal Git host. | A fresh scan just before the switch. |
| Branches | The head branches of merged pull requests are still on the remote, and so are their commits. | Delete them before the switch. Their commits stay reachable through the pull requests. |
| Pull requests and issues | Their text discusses Contain sites, internal issues and internal repositories. | Read them before the switch; edit what should not be public. |
| Renovate | Done: `renovate.json` is inline and extends only public presets. | Nothing. |
| Community files | Done: `SECURITY.md`, `CONTRIBUTING.md`, `CODEOWNERS`, issue and pull request templates. | Nothing. |
| Image | Done: v0.1.0 is released, and its GHCR package is public. A release build attaches signed build provenance and an SBOM to the image, and signed provenance to the release manifest. | Nothing. |
| Fork pull requests | Not possible while the repository is internal. | Require approval before workflows run for outside contributors; the `e2e-qemu` label runs a fork's code under `sudo` on a GitHub-hosted runner. |
| Switch | Not started. | Netic's sign-off, then the visibility change. Both are human steps. |

The project is Netic's, and Netic builds Contain on it. The README may say so in a sentence and link to Contain. The documentation stays about the controller: Contain appears as one way it is deployed, never as a requirement or an advertisement.

### 19.1. Settings to change at the switch

These are repository and organization settings, so a person with admin rights changes them.

1. Actions, fork pull request workflows: require approval for all outside collaborators, not only first-time contributors.
1. Labels: only people with write access can apply `e2e-qemu`, and it runs a fork's code under `sudo`. Apply it only after reading the fork's change, and remove it after the run, so a later push does not run unreviewed.
1. Branch protection on `main`: require a pull request with an approving review from a code owner, the CI checks, signed commits and linear history; block force pushes and deletion; include administrators.
1. Tags: keep the organization ruleset that makes `v*` tags immutable, and restrict who may create them.
1. Branches: delete the head branches of merged pull requests, and turn on automatic deletion of head branches.
1. Security: turn on private vulnerability reporting, which `SECURITY.md` points to, Dependabot alerts, secret scanning and push protection.
1. Packages: make `ghcr.io/containdk/talos-machineconfig-controller` public after the first release, and link it to the repository.
1. Text: edit the pull request and issue text that names internal sites, issues or repositories, then run `gitleaks git --log-opts="--all" .` once more.
1. Visibility: change it to public.

[contain]: contain.md
[decisions]: decisions.md
[metrics]: metrics.md
[operations]: operations.md
[reboot-classification]: reboot-classification.md
