# Architecture

This document describes the parts of the controller and how one reconcile runs.
[plan.md][plan] is the design it implements.

## 1. Scope

The controller runs as one Deployment on the Management Cluster.
It applies the machine configuration committed under `reconciliation/clusters/<cluster>/.generated/talos/` to the nodes of:

- the Management Cluster itself;
- every Hypervisor Cluster of the ZoneGroup.

It applies configuration and nothing else.
It does not compose configuration, provision or remove nodes, upgrade Talos or Kubernetes, or generate secrets.

## 2. Inputs

Each node has a directory in the reconciliation repository:

```text
reconciliation/clusters/<cluster>/.generated/talos/<node>/
├── machineconfig.yaml   # complete, validated, secrets as tokens
└── node.yaml            # name, role, zone, Talos API address
```

The set of directories is the node set of the cluster.
`pkg/machineconfig` writes these files, through bob at bootstrap and through the composer task in the enablement pipeline.
Secret fields are tokens: `${talos-secret:<path>}` for fields of the Talos secrets bundle, and `${bootstrap-secret:<group>.<key>}` for values from `bootstrap-secrets.yaml`.

Flux source-controller fetches the files through the controller's own `GitRepository`, `talos-machineconfig`, once a change has merged to `main`.

## 3. Components

| Component | Package | Does |
| :--- | :--- | :--- |
| Source resolver | `internal/source` | Fetches the ready artifact of a `GitRepository`, verifies its digest, extracts only the requested path, and rejects path traversal, symlinks and oversized archives. Accepts sources only from the namespaces the controller is configured to trust. |
| Snapshot store | `internal/source` | Saves the tokenized configurations a rollout started with, and loads them after a restart. |
| Configuration resolver | `pkg/machineconfig` | Replaces the tokens from the cluster Secret in memory, parses and validates the result in strict mode, and computes its digest. |
| Comparison | `internal/diff` | Compares the desired and active configuration after normalisation, and classifies each changed path as live, ignored or needing a reboot. See [reboot-classification.md][reboot-classification]. |
| Talos client | `internal/talos` | Reads the active configuration, applies in `no-reboot` or `staged` mode, reboots, reads boot ID, service health and etcd members. Connects with the cluster's `talosconfig`. |
| Cluster client | `internal/kubernetes` | Reads node state, cordons, drains through the Eviction API, uncordons, and runs CEL health checks. Uses the in-cluster client for the Management Cluster and the `kubeconfig-<cluster>` Secret for a Hypervisor Cluster. |
| Rollout state machine | `internal/rollout` | `Decide`: from persisted status and fresh observations, returns the next status and the actions to run. |
| Reconcilers | `internal/controller` | One for `TalosCluster` and one for `MachineConfigSet`. They observe, call `Decide`, persist, and execute. |

Talos connectivity never depends on the target cluster's Kubernetes API.

## 4. Reconcile flow

A `MachineConfigSet` is reconciled when its source, its `TalosCluster`, the cluster's Secrets or the set itself change, and every `spec.interval` for drift detection.

1. Fetch the source artifact, or load the pinned snapshot if a rollout is active.
1. Resolve and validate each node's configuration, and compute its digest.
1. For each node, read the active configuration over the Talos API, compare, and classify the difference.
1. Observe the node and the cluster: Talos health, boot ID, Kubernetes readiness, unavailable nodes, etcd members, CEL checks, the disruption lease.
1. Call `rollout.Decide` with the persisted status, the desired state and the observations.
1. Persist the returned status.
1. Execute the returned actions in order. Stop at the first failure, record it on the node, and requeue.

An unchanged configuration causes no Talos API write.

## 5. Decide and execute

`rollout.Decide` is a pure function.
It does no I/O, reads no clock and holds no client.
The controller passes the current time, the policy, the approval in effect, the persisted status, the desired state and the observations, and gets back a status, a list of actions and a list of events.

Status is persisted before any action runs.
After a crash or a leadership change, the next reconcile re-observes the nodes and decides again from the persisted status.
Every action is therefore written to be safe to repeat, and `Decide` never emits a reboot twice for one node in one rollout.

The actions are `Pin`, `Unpin`, `AcquireLease`, `ReleaseLease`, `ApplyNoReboot`, `Cordon`, `DrainStep`, `ApplyStaged`, `Reboot` and `Uncordon`.
`ApplyStaged` is always followed immediately by `Reboot` in the same decision, so the reboot runs only if staging succeeded.
Talos offers no cheap read of a staged configuration, so a stage that is not followed by its reboot could not be checked later.

## 6. Rollouts

A rollout starts when the desired configuration differs from what a node runs.
It is identified by its digest: sha256 over the sorted node names and the digests of their resolved configurations.
An approval names this digest.

Nodes are handled one at a time.
Workers come before control planes, and within each role nodes are sorted by name.

The non-disruptive path of a node is `Pending`, `Preflight`, `Applying`, `Verifying`, `Completed`.
The disruptive path is `Pending`, `Preflight`, `AwaitingApproval`, `Draining`, `Staging`, `Rebooting`, `Recovering`, `Verifying`, `Completed`.
Only the disruptive path cordons, drains or reboots.
A node whose Talos API does not answer is `AwaitingNode`; it is skipped and does not count against the budget.

The health gate runs after every node, disruptive or not, and has to hold for the stabilisation period before the next node starts.
On a failed health check, a blocked drain or a node that does not return, the rollout pauses and waits for an operator.

## 7. Pinned snapshots

When a rollout starts, the controller saves the tokenized configurations of every node in a ConfigMap owned by the `MachineConfigSet`, and records its name in `status.rollout.snapshotName`.
The rollout then continues from the snapshot, never from a newer revision.
A revision that arrives during a rollout waits until the rollout ends.

The snapshot holds tokenized configuration only, the same content that is in Git, so it stores no secret.
Tokens are resolved again from the cluster Secret on every reconcile.
When the rollout ends, the snapshot is deleted.
If the snapshot is missing while a rollout is active, the rollout stalls.

## 8. Leases

Two kinds of Lease are in play.

- Leader election. Two replicas run, and one reconciles at a time.
- The disruption lease, one per Talos cluster, named `talos-disruption-<cluster>` in the controller's namespace. A `MachineConfigSet` must hold it for every disruptive step, from `Draining` onwards. It allows one disruptive operation per cluster at a time. Every reconcile of the holder renews it, so it expires only when the holder stops reconciling.

Leader election alone is not an exactly-once guarantee.
State is always re-observed from Talos and Kubernetes after a restart or a leadership change.

## 9. Multi-cluster behaviour

Each `TalosCluster` has its own credentials, clients, lease and progress.
A failure in one cluster never blocks another.
Two `MachineConfigSet` objects must not target the same cluster; the second is rejected.

[plan]: plan.md
[reboot-classification]: reboot-classification.md
