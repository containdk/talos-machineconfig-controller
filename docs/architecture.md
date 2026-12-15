# Architecture

This document describes the parts of the controller and how one reconcile runs.
[plan.md][plan] is the design it implements.

## 1. Scope

The controller runs as one Deployment on one cluster, here called the management cluster.
It applies the machine configuration committed to Git to the nodes of:

- the management cluster itself;
- every other Talos cluster it has a `TalosCluster` for.

It applies configuration and nothing else.
It does not provision or remove nodes, or generate secrets.
It composes configuration only from a cluster's patches in Git, with the shared composer, when the patch layout is used.
It upgrades Talos only under `spec.rollout.talosUpgrade: Controller`, and the Kubernetes components only under `spec.rollout.kubernetesUpgrade: Controller`, from the versions Git names.
Under `External`, the default for both, it leaves that upgrade to another tool.

## 2. Inputs

Each node has a directory in the configuration repository, under the path its cluster's `MachineConfigSet` names:

```text
<path>/<node>/
├── machineconfig.yaml   # complete, validated, secrets as tokens
└── node.yaml            # name, role, zone, Talos API address
```

The set of directories is the node set of the cluster.
`pkg/machineconfig` writes these files, through the `compose` command or through any tool that imports the package.
A cluster may instead hold its patches with a `cluster.yaml`, and the controller composes them as it reads them; [contract.md](contract.md) section 1 shows both layouts.
Secret fields are tokens: `${talos-secret:<path>}` for fields of the Talos secrets bundle, and `${bootstrap-secret:<group>.<key>}` for values from a second file in the cluster Secret, `bootstrap-secrets.yaml`.

Flux source-controller fetches the files through the controller's own `GitRepository`, `talos-machineconfig`, once a change has merged to `main`.

## 3. Components

| Component | Package | Does |
| :--- | :--- | :--- |
| Source resolver | `internal/source` | Fetches the ready artifact of a `GitRepository`, verifies its digest, extracts only the requested path, and rejects path traversal, symlinks and oversized archives. Accepts sources only from the namespaces the controller is configured to trust. |
| Snapshot store | `internal/source` | Saves the tokenized configurations a rollout started with, and loads them after a restart. |
| Configuration resolver | `pkg/machineconfig` | Replaces the tokens from the cluster Secret in memory, parses and validates the result in strict mode, and computes its digest. |
| Comparison | `internal/diff` | Compares the desired and active configuration after normalisation, and classifies each changed path as live, ignored or needing a reboot. See [reboot-classification.md][reboot-classification]. |
| Talos client | `internal/talos` | Reads the active and the persisted configuration, runs dry runs, applies in `try`, `no-reboot` or `staged` mode, reboots, reads boot ID, service health, etcd members and member health. Connects with the cluster's `talosconfig`. After a failed read it asks the node, without credentials, whether it is in maintenance mode. |
| Cluster client | `internal/kubernetes` | Reads node state, cordons, drains through the Eviction API, uncordons, and runs CEL health checks. Uses the in-cluster client for the management cluster and the `kubeconfig-<cluster>` Secret for any other cluster. |
| Upgrade window | `internal/window` | Evaluates `spec.rollout.window` at a given time: whether it is open, when it closes, and when an operation of a given length next fits. The reconciler loads the time zone; the evaluation reads no clock. |
| Rollout state machine | `internal/rollout` | `Decide`: from persisted status and fresh observations, returns the next status and the actions to run. |
| Reconcilers | `internal/controller` | One for `TalosCluster` and one for `MachineConfigSet`. They observe, call `Decide`, persist, and execute. They record events, and set the metrics in [metrics.md][metrics] from the status each reconcile computes. |
| Operation runner | `internal/runner` | Runs installer pulls and installs outside the reconcile, one per set, node and action, renews the disruption lease while each runs, and queues a reconcile when one returns. It runs on the leader only. |

Talos connectivity never depends on the target cluster's Kubernetes API.

## 4. Reconcile flow

A `MachineConfigSet` is reconciled when its source, its `TalosCluster`, the cluster's Secrets or the set itself change, and every `spec.interval` for drift detection.

1. Record the results of the set's installer pulls and installs that returned since the last reconcile.
1. Fetch the source artifact, or load the pinned snapshot if a rollout is active.
1. Resolve and validate each node's configuration, and compute its digest.
1. For each node, read the active and the persisted configuration over the Talos API, compare each with the desired one, and classify the active difference.
1. Observe the node and the cluster: Talos health, boot ID, Kubernetes readiness, the API server on a control plane, unavailable nodes, etcd members and learners, CEL checks, the disruption lease.
1. Call `rollout.Decide` with the persisted status, the desired state, the observations and the pulls and installs still running.
1. Persist the returned status.
1. Execute the returned actions in order. Hand a pull or an install to the operation runner and go on; a later reconcile records its result. Stop at the first failure, record it on the node, and requeue.

An unchanged configuration causes no Talos API write.

## 5. Decide and execute

`rollout.Decide` is a pure function.
It does no I/O, reads no clock and holds no client.
The controller passes the current time, the policy, the approval in effect, the persisted status, the desired state and the observations, and gets back a status, a list of actions and a list of events.

Status is persisted before any action runs.
After a crash or a leadership change, the next reconcile re-observes the nodes and decides again from the persisted status.
Every action is therefore written to be safe to repeat, and `Decide` never emits a reboot twice for one node in one rollout.

The actions are `Pin`, `Unpin`, `AcquireLease`, `ReleaseLease`, `DryRun`, `ApplyTry`, `Commit`, `Cordon`, `DrainStep`, `ApplyStaged`, `PullInstaller`, `Upgrade`, `Reboot` and `Uncordon`.
The Talos actions are recorded in the node's `lastAction` before they run, and acknowledged once Talos accepted them.
`Decide` stops a node after the first transition that emits actions, so a later step never runs unless those actions succeeded.

`PullInstaller` and `Upgrade` take minutes, so they run in the operation runner rather than in the reconcile, [decisions.md][decisions] entry 35.
Each runs under the intent `Decide` persisted for it, and its result is written into status only against that intent, by the reconcile the runner queues when the call returns.
While a call runs, `Decide` sees it in `InFlight` and neither issues it again nor times it out, and `status.nodes[].operation` shows it with the last progress Talos streamed.
After a restart the call is gone, and `Decide` repeats it from the unacknowledged intent, which is safe for a pull and for an install into the inactive slot.
An install runs on a node in `Upgrading`, so the process that takes over holds the rollout with `TakeoverUnverified` first, [decisions.md][decisions] entry 38, and repeats the install only after a resume.

### 5.1. The two Talos slots

Talos keeps two `MachineConfig` resources per node: the active one, which runs, and the persisted one, which the next boot loads.
The controller reads both and passes `InSync` and `PersistedInSync` to `Decide`.
An installed node has no persisted resource after a boot until the next `no-reboot` or `staged` apply; `Decide` then takes the active one in its place unless its own try is outstanding, [decisions.md][decisions] entry 21.
Each Talos write moves them differently:

| Action | Active | Persisted |
| :--- | :--- | :--- |
| `DryRun` | unchanged | unchanged |
| `ApplyTry` | desired, reverts to persisted when the try timer expires | unchanged |
| `Commit` (`no-reboot` apply of the same bytes) | desired | desired |
| `ApplyStaged` | unchanged | desired |
| `Reboot` | becomes the persisted one | unchanged |

A node is in sync only when both slots match.
During a try the active slot matches and the persisted one does not; after a staged apply it is the other way round.
`Decide` tells the two apart with the persisted slot, which is also how it recognises a commit or a stage that landed after the controller died.

## 6. Rollouts

A rollout starts when the desired configuration differs from what a node runs.
It is identified by its digest: sha256 over the sorted node names and the digests of their resolved configurations.
An approval names this digest, and applies to one run of the rollout: the nodes record its use in their META partitions, outside the etcd that holds the status, [decisions.md][decisions] entry 32.

Nodes are handled one at a time.
Workers come before control planes, and within each role nodes are sorted by name.

A set in `DiffOnly`, the default, starts no rollout.
Its nodes report `OutOfSync` with the differing paths in `changes`, and the set waits for `spec.mode: Reconcile`.

The phases of a node in a rollout:

| Phase | What happens | Leaves when |
| :--- | :--- | :--- |
| `Pending` | Waits for its turn and for the cooldown after the previous node. | It is the next node in order. |
| `Preflight` | The holds: a tuppr upgrade in progress, and a node whose Talos or Kubernetes version differs from the one its configuration names. The support matrix: a Kubernetes version the configuration's Talos release does not support. Then a dry run validates the configuration on the node. Then the gates: health checks, budget, etcd quorum, and for a reboot the approval, the upgrade window, the lease and the controller-node rule, which hands the controller's own node over to the other replica, section 8.1. Under `talosUpgrade: Controller`, an upgrade is checked for a pinned installer, a supported version step and supported Kubernetes versions on every node of the rollout before any installer is pulled. | No hold applies, the dry run is accepted and the gates pass. A configuration that would downgrade Kubernetes pauses the node with `KubernetesDowngrade`. Under `kubernetesUpgrade: Controller`, a revision that upgrades both Talos and Kubernetes pauses with `KubernetesWithTalosUpgrade`, and a Kubernetes version more than one minor release ahead with `KubernetesVersionSkip`. An unsupported Kubernetes version pauses with `UnsupportedKubernetesVersion`. An upgrade pauses with `TalosDowngrade`, `InstallerNotPinned` or `UnsupportedVersionStep`. A rejected dry run pauses it with `DryRunRejected`. |
| `AwaitingApproval` | The change needs a reboot, or moves a Kubernetes component to another version, and the rollout digest is not approved, or its approval was used by another run. | `spec.rollout.approvedReboot` names the digest with an ID no node records as used by another run. The run then claims the approval in `status.rollout.approval`, and the controller records the claim in a node's META partition before it disrupts that node. |
| `Applying` | The configuration is active in `try` mode, with a timeout that covers verification. | The active slot matches. |
| `Verifying` | Talos health, node readiness, the API server on a control plane, etcd health and the CEL checks hold for the stabilisation period. | The period passed. A node that reverted its try fails here. |
| `Committing` | The same bytes are applied in `no-reboot` mode, which persists them and cancels the try timer. | Both slots match. |
| `Draining` | Cordon, then evict through the Eviction API, then wait for volumes to detach. | The drain is done and every reboot gate passes again. When the upgrade window no longer leaves time for the rest of the operation, the node is uncordoned and goes back to `Preflight` unchanged. |
| `Staging` | The configuration is applied in `staged` mode. | The persisted slot matches. Only then is the boot ID recorded and the reboot issued. |
| `Upgrading` | Under `talosUpgrade: Controller` only. `ImageService.Pull` and `LifecycleService.Upgrade` install the new Talos version into the inactive boot slot, by the installer's `<repository>@<digest>`, in the operation runner. | The installer exited zero and every reboot gate passes again. Then the boot ID is recorded and the reboot issued. A non-zero exit fails the node. |
| `Rebooting` | Waits for the node to come back with a new boot ID. | The boot ID changed. |
| `Recovering` | Waits for Talos to be healthy and the kubelet Ready, running the staged configuration. After an upgrade, running the new Talos version instead. | The active slot matches and the node is healthy. After an upgrade the node goes back to `Preflight`, still cordoned, and its configuration takes the live or disruptive path. A node that booted its old version fails. |
| `Completed` | Uncordons the node if the controller cordoned it. | The node is schedulable again. |

The live path is `Pending`, `Preflight`, `Applying`, `Verifying`, `Committing`, `Completed`.
The disruptive path is `Pending`, `Preflight`, `AwaitingApproval`, `Draining`, `Staging`, `Rebooting`, `Recovering`, `Verifying`, `Completed`.
The upgrade path is `Pending`, `Preflight`, `AwaitingApproval`, `Draining`, `Upgrading`, `Rebooting`, `Recovering`, then `Preflight` again and the live or disruptive path for the configuration.
Only the disruptive and upgrade paths cordon, drain or reboot.
A node whose Talos API does not answer is `AwaitingNode`; it is skipped and does not count against the budget.
A node that runs Talos in maintenance mode, without a configuration, is `Maintenance`; it is skipped like a node not yet installed, and one found in that mode in the middle of a change fails, [decisions.md][decisions] entry 30.
A node an operator holds through `spec.rollout.heldNodes` or the `talos.netic.dk/hold-nodes` annotation is `Held`; it is skipped, the rollout completes without it, and it counts against the budget only while it is unavailable, [decisions.md][decisions] entry 29.
A node that is already in sync in both slots is `InSync` and takes no part.

The health gate runs after every node, disruptive or not, and has to hold for the stabilisation period before the node commits or completes.
After a node completes, the next one waits for `spec.rollout.cooldown`.
On a failed health check, a blocked drain, a rejected dry run or a node that does not return, the rollout pauses and waits for an operator.
Action results feed the next decision through `lastAction`: a rejection stops the node at once, and a transport failure is retried at most three times before the node fails, [decisions.md][decisions] entry 33.

### 6.1. Kubernetes upgrades

Under `spec.rollout.kubernetesUpgrade: Controller`, a rollout whose configuration names a newer Kubernetes version than a node runs is a Kubernetes upgrade, [decisions.md][decisions] entry 31.
It runs in steps, recorded in `status.rollout.kubernetesStep`, in the order the [version skew policy][skew] allows:

1. `APIServer`: `kube-apiserver` on each control plane.
1. `ControllerManagerScheduler`: `kube-controller-manager` and `kube-scheduler` on each control plane.
1. `Kubelet`: the kubelet on each control plane, then on each worker.
1. `Configuration`: the rest of the configuration, as in any rollout.

Every node passes through every step, one node at a time; a node the step changes nothing on passes at once.
In a step, a node is sent and compared with an intermediate configuration, built in `internal/kubeupgrade`: its active configuration with the images of the step's components, and of the steps before it, set to those the desired configuration names.
Since only images change, each step takes the live path, `Preflight`, `Applying`, `Verifying`, `Committing`, `Completed`, with no drain or reboot.
It needs the rollout's approval all the same, and the disruption lease.
`Verifying` also waits for the API server or the kubelet to report the new version.
Before a step moves a client past the API servers, every control plane has to report an API server at least as new.
A step whose last node completes moves the rollout to the next step any node needs, and sends every node back to `Pending`.
A node that needs an earlier step than the rollout is in, such as a control plane installed late, sends the rollout back to that step.

### 6.2. The upgrade window

`spec.rollout.window` limits when a disruptive node operation starts, [decisions.md][decisions] entries 40 and 41.
The operations are a drain with its reboot or Talos upgrade, and a node's Kubernetes upgrade step.
Live changes are not limited.
The window is weekly recurring windows in an IANA time zone, absolute ranges, or both; `internal/window` evaluates it and `Decide` gets it compiled, with the time zone loaded, so `Decide` stays pure.

In `Preflight`, after the approval and the pauses that need a person, a node starts its operation only when the window stays open for the sum of the timeouts of the phases the operation passes through.
Otherwise it waits in `Preflight` without the disruption lease.
In `Draining`, before the stage or the install, the same check runs for what is left after the drain; when it fails, the drain stops and the node is uncordoned and returned to service unchanged.
A node whose stage, install or reboot has started finishes regardless of the window, and a failed node stays failed.
`status.window` reports whether the window is open, when it closes and when it next opens.

## 7. Pinned snapshots

When a rollout starts, the controller saves the tokenized configurations of every node in a ConfigMap owned by the `MachineConfigSet`, and records its name in `status.rollout.snapshotName`.
The rollout then continues from the snapshot, never from a newer revision.
A revision that arrives during a rollout waits until the rollout ends.
The exception is a rollout paused for a reason its own configuration causes, such as a dry run the node rejected: while no node is in the middle of a change, a newer revision with another digest replaces it, [decisions.md][decisions] entry 34.

The snapshot holds tokenized configuration only, the same content that is in Git, so it stores no secret.
Tokens are resolved again from the cluster Secret on every reconcile, or from the bundle recovered from a control plane when the Secret holds none.
When the rollout ends, the snapshot is deleted.
If the snapshot is missing while a rollout is active, the rollout stalls.

## 8. Leases

Three kinds of Lease are in play.

- Leader election. Two replicas run on different nodes, and one reconciles at a time.
- Presence, one per replica, named `talos-replica-<pod>` in the controller's namespace. Every replica renews its own, leading or not, with its process identity and the node it runs on, so the leader knows which replicas could take over from it.
- The disruption lease, one per Talos cluster, named `talos-disruption-<cluster>` in the controller's namespace. A `MachineConfigSet` must hold it for every disruptive step, from `Draining` onwards. It allows one disruptive operation per cluster at a time. Every reconcile of the holder renews it, and so does every pull or install the holder runs, every third of the lease duration, [decisions.md][decisions] entry 36. It expires only when the holder stops reconciling and runs no such call.

The operation runner needs leader election like the reconcilers.
When the manager stops, the runner cancels its calls and waits for them to return; when leadership is lost, the process exits before another replica can take the election lease.

Leader election alone is not an exactly-once guarantee.
State is always re-observed from Talos and Kubernetes after a restart or a leadership change.

### 8.1. Handover of the controller's own node

When a rollout reaches the node the leader runs on and every other reboot gate passes, the leader writes `status.rollout.handover` and gives up leadership, as decision 37 in [decisions.md][decisions] records.
The record names the digest, the node, the leader and the replicas whose presence was live on other nodes, with a deadline of three leader-election lease durations.
The leader's process stops and restarts as a standby.
The restarted process stays out of the leader election until a successor the record names holds the leader-election Lease or the deadline passes, so it cannot win the released Lease first.
The replica that takes over continues only when the record names it and it took leadership before the deadline; it then drains and reboots that node once.
Otherwise it sets `status.rollout.hold` and waits for a resume.
Without a replica on another node the node pauses with `ControllerNode` before its drain.

### 8.2. Holds after an outage or a change of leader

A hold in `status.rollout.hold` stops a rollout until a resume; unlike a pause, it is not re-evaluated.
Three things set one, decisions 37 to 39 in [decisions.md][decisions]:

- `HandoverUnverified`: a replica found a handover it cannot verify.
- `TakeoverUnverified`: a process deciding a set for the first time found a node in a disruptive phase, and could not verify a handover or the expected reboot of the only control plane of a cluster it reaches from outside. The reconciler keeps the sets it has settled in memory, so every new process starts over.
- `KubernetesAPIOutage`: the target cluster's Kubernetes API did not answer for 30 seconds while a node was in progress. The outage starts in `status.rollout.kubernetesAPIUnavailableSince`. The only control plane of a cluster the controller reaches from outside takes the API down while it reboots, and that outage is expected.

A resume clears the hold and gives every node in progress its full phase timeout again.

## 9. Multi-cluster behaviour

Each `TalosCluster` has its own credentials, clients, lease and progress.
A failure in one cluster never blocks another.
Two `MachineConfigSet` objects must not target the same cluster; the second is rejected.

[decisions]: decisions.md
[metrics]: metrics.md
[plan]: plan.md
[reboot-classification]: reboot-classification.md
[skew]: https://kubernetes.io/releases/version-skew-policy/
