# Metrics and alerts

This document lists the Prometheus metrics the controller exports, the alerts in `config/prometheus/`, and how to keep node-down alerts quiet while the controller disrupts a node on purpose.
[operations.md][operations] section 16 lists the Kubernetes events, and how to route them.

## 1. The endpoint

The controller serves its metrics on `:8080/metrics`, set with `--metrics-bind-address`, beside controller-runtime's own metrics such as `controller_runtime_reconcile_total`.
The endpoint is plain HTTP without authentication.
Its metrics carry set, cluster and node names, revisions, phases and reasons, and never a configuration value or a digest of one.

Only the leader reconciles, so only the leader reports the per-set metrics.
The standby replica reports none until it takes over.
The alert expressions aggregate with `max by`, so they do not depend on which pod is the leader.

`config/prometheus/` holds a `Service`, a `ServiceMonitor` and a `PrometheusRule` for clusters that run the Prometheus Operator.
It is not part of `config/default`, since it needs the operator's CRDs:

```shell
kubectl apply -k config/prometheus
```

## 2. Labels and cardinality

| Label | Value |
| :--- | :--- |
| `set_namespace`, `set` | The `MachineConfigSet`. |
| `talos_cluster` | `spec.clusterRef.name`, the `TalosCluster`. |
| `phase` | A rollout or node phase, from the fixed list in the API. |
| `reason` | A stall reason, from the fixed list in section 3.1, or `Other`. |
| `node` | A node name, on `talos_machineconfig_node_disrupted` only. |
| `action`, `result` | An action type and its result, section 4. |
| `method`, `error` | A Talos API method and the kind of error, section 5. |

The set's namespace and cluster are not called `namespace` and `cluster`.
Scrape configurations and external labels commonly use those names, and a clash renames the controller's label to `exported_namespace` or drops it.

Every label has a bounded set of values.
The per-set metrics grow with the number of sets.
The one metric with a `node` label exists only for nodes the controller is disrupting right now, which is at most the cluster's disruption budget, and never more than the 64 nodes a set may hold.
A deleted set's series are removed, and a series whose labels change, such as the revision, is replaced rather than kept.

## 3. Per set

The controller sets these after every reconcile, from the status that reconcile computed.

| Metric | Type | Labels | Value |
| :--- | :--- | :--- | :--- |
| `talos_machineconfig_set_info` | Gauge | `mode`, `revision`, `applied_revision` | Always 1. `revision` is the source revision the last reconcile worked on, `applied_revision` the revision of the last completed rollout. |
| `talos_machineconfig_set_suspended` | Gauge | | 1 while `spec.suspend` is true. |
| `talos_machineconfig_rollout_phase` | Gauge | `phase` | 1 for the phase of the active or last rollout, 0 for the others: `None`, `Progressing`, `AwaitingApproval`, `Paused`, `Failed`, `Completed`. `None` means no rollout yet. |
| `talos_machineconfig_nodes` | Gauge | `phase` | The number of nodes in each node phase, zero included. `Unknown` counts nodes without a phase yet. |
| `talos_machineconfig_nodes_out_of_sync` | Gauge | | Nodes that do not run the desired configuration: every phase but `InSync` and `Completed`. |
| `talos_machineconfig_stalled` | Gauge | `reason` | 1 while the `Stalled` condition is `True`, with its reason. Absent otherwise. |
| `talos_machineconfig_approval_required` | Gauge | | 1 while the `ApprovalRequired` condition is `True`. |
| `talos_machineconfig_source_ready` | Gauge | | 1 while the `SourceReady` condition is `True`, 0 otherwise. |
| `talos_machineconfig_last_reconcile_success_timestamp_seconds` | Gauge | | Unix time of the last reconcile that observed the nodes, decided and persisted status. A failed action does not hold it back; `talos_machineconfig_actions_total` counts that. |
| `talos_machineconfig_node_disrupted` | Gauge | `node` | 1 while the controller has the node out of service on purpose, section 6. Absent otherwise. |

Every per-set metric carries `set_namespace`, `set` and `talos_cluster`.
Drift in `DiffOnly` mode is `talos_machineconfig_nodes{phase="OutOfSync"}`: the controller uses that phase only for a node that differs from Git while the set applies nothing.

### 3.1. Stall reasons

The `reason` label of `talos_machineconfig_stalled` is the reason of the `Stalled` condition, limited to this list:

- A paused rollout: `NodeFailed`, `DiffOnly`, `RebootDisabled`, `ControllerNode`, `SingleControlPlane`, `EtcdQuorum`, `DigestMismatch`, `DryRunRejected`, `ConfigRejected`, `KubernetesDowngrade`, `TalosDowngrade`, `InstallerPullFailed`, `InstallerNotPinned`, `UnsupportedVersionStep`, `UnsupportedKubernetesVersion`, `KubernetesVersionSkip`, `KubernetesWithTalosUpgrade`, `IntermediateConfigFailed`, `ApprovalRecordUnavailable`, `InvalidUpgradeWindow`, `UpgradeWindowTooShort`.
- A held rollout, which waits for a resume: `HandoverUnverified`, `TakeoverUnverified`, `KubernetesAPIOutage`.
- A set that cannot reconcile: `ConflictingSet`, `ClusterNotFound`, `SourceNamespaceNotAllowed`, `InvalidConfiguration`, `SnapshotNotFound`, `SecretNotFound`, `SecretInvalid`.

Any other reason is reported as `Other`, so a reason added to the code later cannot create series no alert knows about.
[operations.md][operations] describes each reason where it explains the pause.

## 4. Actions

| Metric | Type | Labels |
| :--- | :--- | :--- |
| `talos_machineconfig_actions_total` | Counter | `talos_cluster`, `action`, `result` |
| `talos_machineconfig_action_duration_seconds` | Histogram | `talos_cluster`, `action`, `result` |

`action` is the action type the controller executed:

| Action | Is |
| :--- | :--- |
| `DryRun` | The dry run in `Preflight`. |
| `ApplyTry` | The try of a live change. |
| `Commit` | The commit of a try. |
| `ApplyStaged` | The staged apply before a reboot. |
| `Cordon`, `DrainStep`, `Uncordon` | Cordon, one drain step, uncordon. A drain runs as many steps as it takes. |
| `PullInstaller` | The pull of a Talos installer image. |
| `Upgrade` | The installation of a Talos upgrade into the inactive boot slot. |
| `Reboot` | The reboot, including the etcd leadership hand-over before it. |
| `Pin`, `Unpin` | Saving and deleting a rollout snapshot. |
| `AcquireLease`, `ReleaseLease` | The cluster's disruption lease. |
| `HandOver` | The leader giving up leadership to hand the node it runs on to another replica. |

`result` is `success`, `rejected` when the node refused the configuration or the installer exited non-zero, or `error` for anything else, such as an unreachable node.
The duration buckets run from 50 milliseconds to 5 minutes.
`PullInstaller` and `Upgrade` run in the operation runner, outside the reconcile: they are counted once the call returns, with the duration of the call, and not when the reconcile starts them.
A call that a restart or the loss of leadership cuts off counts as `error`.

## 5. Talos API

| Metric | Type | Labels |
| :--- | :--- | :--- |
| `talos_machineconfig_talos_api_requests_total` | Counter | `talos_cluster`, `method` |
| `talos_machineconfig_talos_api_errors_total` | Counter | `talos_cluster`, `method`, `error` |

`method` is the call: `MachineConfig`, `PersistedConfig`, `Apply`, `ApplyTry`, `PullImage`, `Upgrade`, `Reboot`, `EtcdForfeitLeadership`, `Version`, `BootID`, `Health`, `EtcdMembers`, `EtcdHealthy`, `MaintenanceMode`, `MetaValue` or `WriteMeta`.
`error` is `unreachable`, `rejected` or `other`.
A node without a persisted configuration is a normal answer, decision 21 in [decisions.md][decisions], and is not counted as an error.
The `TalosCluster` reconciler's connection check is not counted.

## 6. Disrupted nodes

`talos_machineconfig_node_disrupted` is 1 for a node in `Draining`, `Staging`, `Upgrading`, `Rebooting` or `Recovering`, and in `Verifying` after a reboot this rollout issued.
It is also 1 while `status.nodes[].operation` shows an install running on the node, whatever its phase; an installer pull runs on a node in service and does not count.
Those are the phases in which the controller has cordoned, drained or rebooted the node on purpose, and a node-down or unschedulable alert for it says nothing new.
A node that is `Failed` or `Paused` is not counted, even when it stays cordoned: a node that does not come back is what those alerts are for.

The controller creates no Alertmanager silences, decision 43 in [decisions.md][decisions].
Use the metric in one of two ways instead.

Inhibit node alerts with the alert `TalosMachineConfigNodeDisrupted` from the shipped rules, which has `severity: none` and only exists to inhibit:

```yaml
inhibit_rules:
  - source_matchers:
      - alertname = TalosMachineConfigNodeDisrupted
    target_matchers:
      - alertname =~ "KubeNodeNotReady|KubeNodeUnreachable|KubeNodeUnschedulable|NodeDown"
    equal: [node]
```

`equal` needs the target alerts to carry the Kubernetes node name in a `node` label.
Where they carry it under another name, such as `instance`, rewrite the label in the source alert with `label_replace`.
Where several clusters' alerts reach one Alertmanager, add the label that tells the clusters apart to `equal` and to the source alert.

Or exclude the nodes in the alert expression itself:

```promql
kube_node_status_condition{condition="Ready",status="true"} == 0
  unless on (node) max by (node) (talos_machineconfig_node_disrupted) == 1
```

A route with no receiver for `severity: none` keeps the source alert from notifying anyone.

## 7. Alerts

`config/prometheus/prometheusrule.yaml` holds these alerts.
Adjust the durations to the sets' `spec.interval` and to how long a review of an approval may take.

| Alert | Fires when | For | Severity |
| :--- | :--- | :--- | :--- |
| `TalosMachineConfigRolloutPaused` | The set is stalled for any reason but `NodeFailed`. The `reason` label says why. | 15m | warning |
| `TalosMachineConfigNodeFailed` | A node is `Failed`. | 1m | critical |
| `TalosMachineConfigApprovalPending` | The rollout has waited for an approval. | 24h | info |
| `TalosMachineConfigSourceNotReady` | `SourceReady` is not `True` on a set that is not suspended. | 30m | warning |
| `TalosMachineConfigDriftInDiffOnly` | A node has differed from Git while the set is in `DiffOnly`. | 7d | info |
| `TalosMachineConfigNotReconciling` | No reconcile of a set that is not suspended has persisted a decision for 30 minutes, three times the default interval. | 10m | warning |
| `TalosMachineConfigControllerAbsent` | No replica of the controller is scraped. | 15m | warning |
| `TalosMachineConfigNodeDisrupted` | The controller is disrupting a node, section 6. | | none |

The approval and drift alerts wrap their metric in `max_over_time` over 15 minutes, so a controller restart, which leaves the metric absent until the new leader's first reconcile, does not reset their long `for`.

Check the rules with `promtool check rules` on the `spec` of the `PrometheusRule`.

[decisions]: decisions.md
[operations]: operations.md
