# Operations

This document covers the day-to-day handling of the controller on the Management Cluster: reading progress, approving a reboot, resuming and suspending, and recovering from a failure.
All objects live in the namespace `talos-system`.
`mcs` is the short name of `MachineConfigSet`.

## 1. Inspect progress

List the sets and their phase:

```shell
kubectl -n talos-system get mcs -o wide
```

The columns show the cluster, `Ready`, the rollout phase, the node in progress and the last applied revision.

Read the conditions and recent events of one set:

```shell
kubectl -n talos-system describe mcs cna1-hypervisor0
```

The conditions are `Ready`, `Reconciling`, `Stalled`, `SourceReady`, `Healthy`, `RebootRequired` and `ApprovalRequired`.

Read the active rollout and the per-node state:

```shell
kubectl -n talos-system get mcs cna1-hypervisor0 -o jsonpath='{.status.rollout}{"\n"}'
kubectl -n talos-system get mcs cna1-hypervisor0 \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.message}{"\n"}{end}'
```

Each node reports its phase, the desired and applied configuration digests, whether it needs a reboot, at most ten configuration paths that made the change disruptive, and a message.
Status never holds configuration or secret values.

Check that the cluster's Talos API is reachable:

```shell
kubectl -n talos-system get taloscluster
```

## 2. Approve a reboot

A change that needs a reboot stops the rollout with phase `AwaitingApproval` and the condition `ApprovalRequired`.
The condition message carries the rollout digest, and `RebootPaths` on each node names the paths that need the reboot.

1. Read the digest:

    ```shell
    kubectl -n talos-system get mcs cna1-hypervisor0 -o jsonpath='{.status.rollout.digest}{"\n"}'
    ```

1. Review the configuration change in the pull request that produced it, and the reboot paths in status.
1. Set the digest in the `MachineConfigSet` manifest in the reconciliation repository:

    ```yaml
    spec:
      rollout:
        rebootPolicy: Manual
        approvedReboot:
          digest: sha256:<digest from step 1>
    ```

1. Open a pull request, have it reviewed, and merge it.
   Flux applies the manifest and the rollout continues.

The approval covers every node of that rollout, one node at a time under the disruption budget.
It names one digest.
A new revision changes the digest, and the old approval no longer applies.
Remove `approvedReboot` in a later change once the rollout has completed.

Where the `MachineConfigSet` manifests live in the reconciliation repository is open until the controller is packaged as a component.

With `rebootPolicy: Never`, a change that needs a reboot pauses the rollout and no approval is accepted.

## 3. Approve with the break-glass annotation

When a reboot cannot wait for a merge, annotate the live object with the digest:

```shell
kubectl -n talos-system annotate mcs cna1-hypervisor0 \
  talos.netic.dk/approve-reboot=sha256:<digest>
```

The controller accepts it and reports that the break-glass path was used.
Follow up with the same digest committed to Git as in section 2, and remove the annotation afterwards:

```shell
kubectl -n talos-system annotate mcs cna1-hypervisor0 talos.netic.dk/approve-reboot-
```

## 4. Resume a paused rollout

A rollout pauses on a failed health check, a blocked drain, a node that does not return, or anything else it will not decide on its own.
Find the cause in the node message and the events, and fix it.
Then set the resume annotation to a new value:

```shell
kubectl -n talos-system annotate --overwrite mcs cna1-hypervisor0 \
  talos.netic.dk/resume="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
```

The controller acts on a value once, and records it in `status.lastHandledResume`.
Any new value works.

## 5. Suspend and unsuspend

`spec.suspend: true` stops all reconciliation of the set, including drift detection.
Commit the change to the manifest in the reconciliation repository.
A `kubectl patch` on the live object lasts only until Flux reconciles the manifest again.

A suspended set keeps its status and its pinned rollout.
Set `suspend` back to `false` to continue.

## 6. A node is Failed

A node in phase `Failed` stops the rollout.
Nothing else in that cluster is touched until an operator resumes.
The controller never retries a failed apply in another mode, and never reboots on an error.

1. Read the node message and the events of the set, as in section 1.
1. For a node that did not return after a reboot, check it over the Talos API:

    ```shell
    talosctl -n <address> health
    talosctl -n <address> dmesg
    talosctl -n <address> get machinestatus
    ```

1. For a failed apply or verification, compare the digests in status, and read the controller log for the field paths it reports.
1. For a blocked drain, the message names the pods that block it.
   Fix the PodDisruptionBudget, the pod or, on a hypervisor, the VM migration.
   The controller never force-deletes a pod.
1. Once the cause is fixed, resume as in section 4.

A node the controller cordoned stays cordoned while the rollout is paused.
The controller uncordons only nodes it cordoned itself, and records that in `cordonedByController`.

## 7. The single control-plane Management Cluster

The cna1 Management Cluster has one control-plane node.
The controller and the Kubernetes API it depends on run on that cluster, so the controller never reboots that node.
A rollout that needs a reboot of it always pauses before the reboot, and the node message says why.

The operator reboots that node by hand and the controller then verifies it like any other node.
How the configuration reaches the node for that reboot is open: the controller may stage it before it pauses, or the operator may apply it.
This section gets its steps once the implementation settles that.

Changes to that node that need no reboot are applied as usual.

## 8. Health check permissions

Health checks against the Management Cluster run with the controller's own service account.
`config/rbac/health_check_role.yaml` grants it `get` and `list` on DaemonSets, Deployments and StatefulSets, which covers the samples.
A check on any other kind fails with Forbidden until a ClusterRole or Role granting `get` and `list` on that kind is bound to the `talos-machineconfig-controller` service account in `talos-system`.
A failing check holds every rollout in preflight, so add the binding in the same change as the check.

Checks against a Hypervisor Cluster run with the kubeconfig in its `TalosCluster`, so that credential's permissions apply instead.
