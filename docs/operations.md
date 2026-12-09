# Operations

This document covers the day-to-day handling of the controller on the management cluster: reading progress, starting a set, approving a reboot, resuming and suspending, limiting disruption to an upgrade window, recovering from a failure, and the events it records.
[metrics.md][metrics] lists the metrics and alerts.
All objects live in the namespace `talos-system`.
`mcs` is the short name of `MachineConfigSet`.
The examples use the set `workload` from [config/samples/][samples].

## 1. Inspect progress

List the sets and their phase:

```shell
kubectl -n talos-system get mcs -o wide
```

The columns show the cluster, `Ready`, the rollout phase, the node in progress and the last applied revision.

Read the conditions and recent events of one set:

```shell
kubectl -n talos-system describe mcs workload
```

The conditions are `Ready`, `Reconciling`, `Stalled`, `SourceReady`, `Healthy`, `RebootRequired` and `ApprovalRequired`.

Read the active rollout and the per-node state:

```shell
kubectl -n talos-system get mcs workload -o jsonpath='{.status.rollout}{"\n"}'
kubectl -n talos-system get mcs workload \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.message}{"\n"}{end}'
```

Each node reports its phase, the desired and applied configuration digests, whether it needs a reboot, at most ten configuration paths that made the change disruptive, and a message.
Status never holds configuration or secret values.

Other fields of `status.nodes[]` worth knowing:

- `changes` and `changeCount`: the paths that differ between Git and the node, each with its class `Live`, `Reboot` or `Ignored`, capped at 32 entries. `changeCount` is the full number. Section 2 uses them.
- `persistedInSync`: whether the configuration the node boots with equals the desired one. Talos keeps an active and a persisted configuration; they differ during a try and after a staged apply.
- `lastAction`: the last Talos request issued for the node in its current phase: `DryRun`, `ApplyTry`, `Commit`, `ApplyStaged` or `Reboot`, with the attempt number, when it was issued, whether Talos acknowledged it, and the error of the last attempt. It is written before the request runs, so after a controller restart it says what may have happened. A request that got no answer is issued again, at most three times, 15 seconds apart.
- `operation`: the installer pull or install running for the node right now, `PullInstaller` or `Upgrade`, with when it started and the last progress Talos streamed, such as `pulled 120 of 310 MiB in 4 layers` or the installer's current step. It is empty when nothing runs. These calls run outside the reconcile, so the set keeps reconciling and the field refreshes every few seconds.
- `rebootCount`: how many reboots the rollout has issued for the node. The controller issues at most two without a resume, and the second only when Talos never acknowledged the first.

Between nodes the rollout waits for `spec.rollout.cooldown`, one minute by default.
`status.rollout.message` says so while it waits.

Check that the cluster's Talos API is reachable:

```shell
kubectl -n talos-system get taloscluster
```

## 2. Start in DiffOnly

A new set applies nothing.
`spec.mode` defaults to `DiffOnly`, and the samples set it so.
In that mode the controller compares every node with Git and reports the result, so the first run on a cluster shows whether the tree in Git reproduces the nodes as they were installed.

Read what each node would change:

```shell
kubectl -n talos-system get mcs workload \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.changeCount}{"\t"}{.persistedInSync}{"\n"}{end}'
kubectl -n talos-system get mcs workload -o jsonpath='{.status.nodes[?(@.name=="worker-1")].changes}{"\n"}'
```

A node that matches in both slots is `InSync`.
A node that differs is `OutOfSync`, with `changes` listing up to 32 differing paths and their class, `changeCount` the full number, and a message that says whether a reboot would be needed.
`persistedInSync: false` on a node whose active configuration matches means the configuration it boots with differs: a try that was never committed, or a staged apply that was never followed by a reboot.
The condition `Ready` is `False` with reason `DiffOnly` while any node differs.

Nothing is applied in this mode, however long the set stays in it.

When the changes are the ones the pull requests explain, switch the set to `Reconcile` in the manifest:

```yaml
spec:
  mode: Reconcile
```

The rollout starts on the next reconcile.
Setting `DiffOnly` again during a rollout pauses it with the reason `DiffOnly`; a node mid-try reverts on its own when its timer expires, and a drained node stays cordoned.

## 3. The dry run

Every node is validated on the node itself before anything else happens to it.
In `Preflight` the controller sends the resolved configuration with `dryRun` set, and Talos answers with what it would do, without changing anything.
Only an accepted dry run goes on to the gates, the approval, the try or the drain.

A node that rejects the configuration pauses the rollout.
The condition `Stalled` is `True` with reason `DryRunRejected`, the node is `Paused`, and `lastAction` holds the type `DryRun`, `acknowledged: false`, `rejected: true` and the node's message with quoted values removed.
A dry run that fails for another reason, such as the Talos API not answering, is not a rejection: `rejected` stays false and the controller issues it again, up to three times, 15 seconds apart, and the node is `Failed` as soon as the third attempt fails.
A try, a commit or a staged apply the node refuses pauses the node the same way, with reason `ConfigRejected`.
The controller does not retry it: the configuration in Git is wrong for that node.
Fix it in a new revision, or if the node's state was the problem, fix that and resume as in section 6.
A new revision replaces a rollout paused with `DryRunRejected` on its own, section 6.1.

A live change then goes through a try, a verification and a commit.
The try activates the configuration without persisting it, with a timeout that covers the verification.
If the node drops off the network under it, the node reverts on its own and the rollout fails the node with that message.
Once the node has been healthy for the stabilisation period, the same bytes are committed and the node is `InSync`.

## 4. Approve a reboot

A change that needs a reboot stops the rollout with phase `AwaitingApproval` and the condition `ApprovalRequired`.
The condition message carries the rollout digest, and `rebootPaths` on each node names the paths that need the reboot.
The dry run has already accepted the configuration on that node by then.

1. Print the approval and what it approves with the `approval` command, `bin/approval` after `make build` or `/approval` in the image:

    ```shell
    approval -n talos-system workload
    ```

    It reads the `MachineConfigSet` with the current kubeconfig context, and needs only `get` on `machineconfigsets`; it needs no Git or Talos credentials.
    The summary goes to standard error, and the approval to standard output:

    ```text
    MachineConfigSet: talos-system/workload
    Cluster:          workload
    Rollout digest:   sha256:<digest>
    Revision:         main@sha1:<commit>
    Phase:            AwaitingApproval
    ApprovalRequired: True, AwaitingApproval: approve rollout digest sha256:<digest> in spec.rollout.approvedReboot.digest to reboot cp-1, worker-1
    Reboot required:  true

    NODE      ROLE          PHASE             TALOS               INSTALLER   DRY RUN  REBOOT PATHS           MESSAGE
    cp-1      controlplane  AwaitingApproval  v1.13.4 -> v1.14.1  pulled      passed   machine.install.image  the Talos upgrade from v1.13.4 to v1.14.1 needs a reboot; approve rollout digest sha256:<digest>
    worker-1  worker        Pending           v1.13.4 -> v1.14.1  pulled      -        -                      -
    ```

    ```yaml
    approvedReboot:
      digest: sha256:<digest>
      id: 20261209T140405Z
    ```

    The summary holds what status holds and never a configuration value.
    `TALOS` shows the versions from and to for a node the rollout upgrades, and `INSTALLER` whether the node pulled the installer; every node pulls it before any node waits for an approval.
    `DRY RUN` is `passed` for the node waiting for the approval; the other nodes are dry-run when their turn comes.
    For a Kubernetes upgrade, `Kubernetes steps` lists the steps in order with the current one in brackets, and the message of the waiting node names the component versions the step moves to.
    The command takes `--context`, `--kubeconfig` and `--id`, which replaces the ID it derives from the current time.
    It prints no approval, and exits with 2, when the rollout is not `AwaitingApproval`, when the approval in effect already approves it, or when the given ID is the one the rollout already used.

1. Review the configuration change in the pull request that produced it, and the summary.
1. Put the approval in the `MachineConfigSet` manifest in the repository Flux applies it from, under `spec.rollout`:

    ```yaml
    spec:
      rollout:
        rebootPolicy: Manual
        approvedReboot:
          digest: sha256:<digest>
          id: <the ID the command printed>
    ```

    When a tool renders the manifest from other values, write the approval into those values instead.
    `--format json-patch --patch-path <pointer>` prints a one-operation RFC 6902 JSON Patch that adds the approval at the pointer, and `--format conductor-patch` the patch Contain's tooling applies, at the cluster value `clusterType.talosConfig.approvedReboot`, [contain.md][contain] section 2.
    An `add` needs the object it adds to, so the parent of the pointer must already exist; the command does not create it.

1. Open a pull request, have it reviewed, and merge it.
   Flux applies the manifest and the rollout continues: drain, staged apply, and a reboot only once the node's persisted configuration is read back as the desired one.

The approval covers every node of that rollout, one node at a time under the disruption budget.
It names one digest.
A new revision changes the digest, and the old approval no longer applies.
Remove `approvedReboot` in a later change once the rollout has completed.

An approval applies to one run of the rollout.
Before the first drain, Talos upgrade or Kubernetes step under the approval, the controller records the run in `status.rollout.approval` and on every node, in the node's META partition under key `0x0e`.
A resume continues the same run.
When the same digest is due again later, as after drift, the rollout stops at `AwaitingApproval` and `ApprovalRequired` has the reason `ApprovalUsed`, naming the earlier run and a node that records it.
Approve the new run with a new `id`, reviewed like any approval.
The `approval` command prints it: the same digest with a new ID.

The record on the nodes is what keeps a restored management cluster from reusing an approval.
After an etcd restore of the cluster the controller runs in, an approval the nodes record as used asks for a new `id` again, even though the restored status does not know of the use.
To read the records on a node:

```shell
talosctl -n <address> get metakeys 0x0e -o yaml
```

The key belongs to the controller.
A node whose key holds a value the controller did not write pauses with `ApprovalRecordUnavailable`; the controller never overwrites it.
Free the key, or remove that value with `talosctl -n <address> meta delete 0x0e` if it is stale, and resume as in section 6.
After a cluster is rebuilt from scratch, its nodes keep no record, so remove every approval from Git before the controller reconciles it.

With `rebootPolicy: Never`, a change that needs a reboot pauses the rollout and no approval is accepted.

## 5. Approve with the break-glass annotation

When a reboot cannot wait for a merge, annotate the live object with the digest, and for a run whose approval was used, a new ID after a slash:

```shell
kubectl -n talos-system annotate mcs workload \
  talos.netic.dk/approve-reboot=sha256:<digest>/<id>
```

The controller accepts it and reports that the break-glass path was used.
Follow up with the same digest committed to Git as in section 4, and remove the annotation afterwards:

```shell
kubectl -n talos-system annotate mcs workload talos.netic.dk/approve-reboot-
```

## 6. Resume a paused rollout

A rollout pauses on a failed health check, a blocked drain, a node that does not return, or anything else it will not decide on its own.
Find the cause in the node message and the events, and fix it.
Then set the resume annotation to a new value:

```shell
kubectl -n talos-system annotate --overwrite mcs workload \
  talos.netic.dk/resume="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
```

The controller acts on a value once, and records it in `status.lastHandledResume`.
Any new value works.

A rollout with `status.rollout.hold` set is held, not paused: it does not continue on its own when the cause clears, and only a resume ends it.
The hold names its reason and since when; sections 16 and 17 describe the holds.

### 6.1. A newer revision replaces a paused rollout

A rollout that pauses for a reason its own configuration causes is replaced by a newer revision once one is in the source, without a resume.
The reasons are `DryRunRejected`, `KubernetesDowngrade`, `TalosDowngrade`, `UnsupportedVersionStep`, `UnsupportedKubernetesVersion`, `KubernetesVersionSkip`, `KubernetesWithTalosUpgrade`, `InstallerNotPinned` and `IntermediateConfigFailed`.
Commit the fix; the controller ends the paused rollout with the event `RolloutReplaced`, and the next reconcile starts the rollout of the new revision.

A rollout with a node in the middle of a change is never replaced: a node tried, staged, drained, upgraded or rebooted, or cordoned by the controller, that is not back to a committed state, or one with an installer pull or install still running, `status.nodes[].operation`.
Its message says which node holds the newer revision back.
Finish it with a resume, or wait for it to fail, then the newer revision follows.
Other pauses, such as `RebootDisabled` or `EtcdQuorum`, need a person and a resume as above, and a rollout waiting for an approval is not replaced either; [decisions.md][decisions] entry 34 lists them.

## 7. Suspend and unsuspend

`spec.suspend: true` stops all reconciliation of the set, including drift detection.
Commit the change to the manifest in the repository Flux applies it from.
A `kubectl patch` on the live object lasts only until Flux reconciles the manifest again.

A suspended set keeps its status and its pinned rollout.
Set `suspend` back to `false` to continue.

## 8. A node is Failed

A node in phase `Failed` stops the rollout.
Nothing else in that cluster is touched until an operator resumes.
The controller never retries a failed apply in another mode, and never reboots on an error.

1. Read the node message and the events of the set, as in section 1.
1. For a node that did not return after a reboot, check it over the Talos API.
   A reboot whose call failed twice, with the node still on its old boot two minutes later, fails at once with the error, without waiting for `rebootTimeout`.

    ```shell
    talosctl -n <address> health
    talosctl -n <address> dmesg
    talosctl -n <address> get machinestatus
    ```

1. For a failed try, commit, stage or verification, read `lastAction` and `persistedInSync` on the node, compare the digests in status, and read the controller log for the field paths it reports.
   A node that reverted its try runs its old configuration again; the rollout starts over from the dry run on resume.
1. For a blocked drain, the message names the pods that block it.
   Fix the PodDisruptionBudget, the pod or, for a KubeVirt virtual machine, its live migration.
   The controller never force-deletes a pod.
1. Once the cause is fixed, resume as in section 6.

A node the controller cordoned stays cordoned while the rollout is paused.
The controller uncordons only nodes it cordoned itself, and records that in `cordonedByController`.

## 9. A single control plane on the controller's own cluster

When the cluster the controller runs on has one control-plane node, the controller never reboots that node.
A cluster the controller reaches through a kubeconfig is different: its only control plane is drained, staged and rebooted with the rollout's approval, and its Kubernetes API is down while it does, as section 17 describes.
The controller and the Kubernetes API it depends on would go down together.
A rollout that needs a reboot of it always pauses before the reboot, and the node message says why.

The operator reboots that node by hand and the controller then verifies it like any other node.
How the configuration reaches the node for that reboot is open: the controller may stage it before it pauses, or the operator may apply it.
This section gets its steps once the implementation settles that.

Changes to that node that need no reboot are applied as usual.

## 10. Health check permissions

Health checks against the management cluster run with the controller's own service account.
`config/rbac/health_check_role.yaml` grants it `get` and `list` on DaemonSets, Deployments and StatefulSets, which covers the samples.
A check on any other kind fails with Forbidden until a ClusterRole or Role granting `get` and `list` on that kind is bound to the `talos-machineconfig-controller` service account in `talos-system`.
A failing check holds every rollout in preflight, so add the binding in the same change as the check.

Checks against a remote cluster run with the kubeconfig in its `TalosCluster`, so that credential's permissions apply instead.

## 11. Holds

A rollout holds while tuppr upgrades the cluster.
Any `TalosUpgrade` or `KubernetesUpgrade` in the target cluster in a phase other than `Completed` or `Failed`, and not suspended, stops every new step, and the rollout message and the node message both start with `held:` and name it.
A node mid-try is still committed and a node mid-reboot is still recovered; nothing else moves until the upgrade finishes.

A node whose Talos version is not the one its configuration was composed for waits in `Preflight` with the message `node runs Talos <version> and the configuration was composed for <version>; waiting for the upgrade`.
`status.nodes[].talosVersion` shows what the node reported.

With `spec.rollout.talosUpgrade: Controller`, the supported upgrade path, the controller upgrades such a node itself instead of waiting, when Git names a newer version.
Before the first drain of the rollout it pulls the installer on every node that needs it; a pull that fails three times pauses the rollout with reason `InstallerPullFailed` and upgrades no node.
The upgrade needs the same approval as a reboot: the node waits in `AwaitingApproval`, and `RebootRequired` names `machine.install.image` or `UnattendedInstallConfig/installer.image`.
Once approved, the node is drained, `Upgrading` installs the new version into the inactive boot slot, and the node reboots into it.
Back on the new version, it returns to `Preflight` still cordoned, and the configuration composed for that version is dry-run and applied like any other change; a change that needs a reboot reboots it a second time.
`status.nodes[].upgrade` shows the versions, whether the installer was pulled and installed, and the last pull error.
While a pull or an install runs, `status.nodes[].operation` shows it with its progress, and the set keeps its disruption lease however long the call takes.
If the controller restarts or loses leadership during a pull or an install, the call stops, and the controller that takes over pulls or installs again; an install goes into the inactive boot slot, so repeating it is safe, and the node still reboots once.
An interrupted install holds the rollout with `TakeoverUnverified` first, section 17, and is repeated after the resume.
An install that Talos refuses because another is in progress on the node is waited for, not counted as a failed attempt.
An older version in Git pauses the node with reason `TalosDowngrade`.

Before any installer is pulled, the controller checks every node of the rollout that needs an upgrade, and pauses the rollout on the first refusal, naming the node:

| Reason | Cause | Fix in Git |
| :--- | :--- | :--- |
| `InstallerNotPinned` | The installer reference names no digest. The message names the reference. | Render the installer as `<repository>:<tag>@<digest>`. |
| `UnsupportedVersionStep` | The step skips a minor release, such as 1.14 to 1.16, and the message names the skipped minor; or Talos's support matrix refuses the step; or the matrix the controller is built with does not know the target release. | Upgrade through each minor release, or upgrade the controller first. |
| `UnsupportedKubernetesVersion` | A Kubernetes version the configuration names, or one the node runs now, is outside what the target Talos release supports. The message names the Kubernetes and the Talos version. | Move Kubernetes into the range of both Talos releases first, or name a Kubernetes version the target supports. |

The controller pulls and installs the installer as `<repository>@<digest>`, dropping the tag: Talos stores a pulled image under that reference and looks the install up by the exact reference it was given.
The tag still gives the Talos version.

An installer that exits non-zero, or a node that comes back on its old version, fails the node, which stays cordoned.
The replica on a node never upgrades it: it hands the node over to the other replica first, section 16.
The controller never upgrades a control plane of a cluster with one or two etcd members.

The same holds for Kubernetes, against the versions in the tags of the composed component images.
The kubelet is compared with the version the node's Kubernetes `Node` reports, and on a control plane `kube-apiserver`, `kube-controller-manager` and `kube-scheduler` are compared with the image of the node's own `kube-apiserver` pod.
Where Kubernetes reports no version, the version the node's active configuration names is used instead.
A configuration that names a newer version waits in `Preflight` with a message that ends `waiting for the Kubernetes upgrade`, until tuppr's `KubernetesUpgrade` has reached the node.
One that names an older version pauses the node and the rollout: `Stalled` is `True` with reason `KubernetesDowngrade`, and the message names each component, the version in Git and the version running.
A configuration that names no image for a component, while the node's active configuration names one, pauses the same way, since applying it would replace the image `talosctl upgrade-k8s` wrote with Talos's default.
The pause is re-evaluated on every reconcile and lifts by itself once the versions agree.
Whatever `talosUpgrade` says, a configuration that names a Kubernetes version its own Talos release does not support, or the node's when it names none, by the support matrix the controller is built with, pauses with reason `UnsupportedKubernetesVersion` before its dry run.
A Talos release that matrix does not know holds nothing here.
A revision that sets the Kubernetes version in Git to the one the nodes run waits for the active rollout like any other revision; [plan.md](plan.md) section 17 lists that gap.

The `try` block of a node's status records the try in flight: when it started, the boot ID it was issued on, and `commitDeadline`, the last moment the controller commits.
Past that moment the node is `Failed` with the message that the commit window closed; the node reverts on its own, and a resume starts a new try.

## 12. A configuration fails validation

The controller validates each node's resolved configuration in strict mode before it observes or applies anything.
A configuration that fails stalls the set: `Ready` and `Stalled` carry the reason `InvalidConfiguration`, and the message names the revision, the node and each problem, at most five.

```text
Revision main@sha1:..., node worker-1: the resolved machine configuration fails validation: UnattendedInstallConfig: provisioning.diskSelector.match is required
```

Each problem starts with the document kind, followed by Talos's message.
Talos messages often quote the rejected value, which after resolution may be a secret, so quoted text is shown as `"..."`, and a message that would still show part of a value reads `a field fails validation; the message quotes a configuration value and is withheld`.
When anything was hidden, the message ends with the bootstrap secrets substituted into the configuration, which is where a value from outside Git comes from.
To see the full message, resolve the configuration on a workstation that may hold the secrets and run `talosctl validate --mode metal --strict` on it.
Decision 28 in [decisions.md](decisions.md) records the rules.

## 13. Hold a node out of rollouts

To keep one node out of every rollout, while it is repaired or investigated, list it in the manifest:

```yaml
spec:
  rollout:
    heldNodes:
      - worker-3
```

When the hold cannot wait for a merge, annotate the live object instead, with a comma-separated list of node names:

```shell
kubectl -n talos-system annotate --overwrite mcs workload talos.netic.dk/hold-nodes=worker-3
```

The annotation adds to `heldNodes`; it does not lift a hold set there.
Commit the hold to Git as well when it is to last, and remove the annotation afterwards:

```shell
kubectl -n talos-system annotate mcs workload talos.netic.dk/hold-nodes-
```

A held node is `Held`, and its message names the hold and the number of paths that differ.
The controller does not dry-run, apply, drain or reboot it, and the rollout goes on with the next node.
A node in the middle of a try or a reboot finishes that step first and is held afterwards.
The rollout completes without the held node, and its message ends `held, waiting for the hold to be removed:` with the node names; `Ready` lists them too.
A held node that is unavailable still counts against the disruption budget.

Remove the node from `heldNodes`, or from the annotation, to release it.
A node released during a rollout rejoins it; one released afterwards starts a new rollout of the same revision, which needs a new approval only if the digest changed.
Decision 29 in [decisions.md](decisions.md) records why the hold is set on the `MachineConfigSet`.

## 14. A node in maintenance mode

A Talos node without a machine configuration, freshly booted or reset, runs in maintenance mode.
The controller recognises it by asking the node, decision 30 in [decisions.md](decisions.md), and never applies to it or reboots it.

A node in maintenance mode is `Maintenance`, with the message `Talos maintenance mode: the node has no machine configuration; the controller sends it nothing until it is installed`.
A rollout goes on without it, and its message and `Ready` list it as `in maintenance mode`.
A node that was running before raises a warning event with reason `NodeInMaintenance`: it was reset or lost its configuration.
A node found in maintenance mode in the middle of a change fails and pauses the rollout.

Install the node as for a new node, for example with `talosctl apply-config --insecure` and the configuration composed for it.
Once it answers with a configuration, the controller compares it with Git like any other node; resume a paused rollout as in section 6.

## 15. Upgrade Kubernetes

With `spec.rollout.kubernetesUpgrade: Controller` the controller upgrades the Kubernetes components itself, from the image tags in Git, [decisions.md](decisions.md) entry 31.
Do not use it on a cluster where tuppr's `KubernetesUpgrade` runs.

1. Upgrade Talos first, if the new Kubernetes version needs it, in its own revision.
   A revision that changes both versions pauses with reason `KubernetesWithTalosUpgrade` before anything changes.
1. Change the Kubernetes version in Git to the next minor release, or a patch release of the current one.
   A version more than one minor release ahead pauses with reason `KubernetesVersionSkip`.
   In `DiffOnly`, `status.nodes[].changes` shows the image paths with class `KubernetesVersion`.
1. In `Reconcile` mode the rollout starts, sets `status.rollout.kubernetesStep`, dry-runs the first node's intermediate configuration, and stops with phase `AwaitingApproval`.
   The condition `ApprovalRequired` says `approve rollout digest <digest> ... to upgrade Kubernetes`, and the node message names the component and version.
   Nothing is applied before the approval.
1. Approve the digest as in section 4: set `spec.rollout.approvedReboot.digest` in the manifest, have the pull request reviewed, and merge it.
   The same approval covers any reboot the rest of the revision needs.
1. Watch the steps:

    ```shell
    kubectl -n talos-system get mcs workload -o jsonpath='{.status.rollout.kubernetesStep}{" "}{.status.rollout.message}{"\n"}'
    kubectl get events -n talos-system --field-selector reason=KubernetesUpgradeStep
    kubectl get nodes -o custom-columns=NAME:.metadata.name,KUBELET:.status.nodeInfo.kubeletVersion
    ```

    The steps are `APIServer`, `ControllerManagerScheduler` and `Kubelet`, then `Configuration` for the rest of the revision.
    Each node takes a step as a live change: try, verify, commit, with no drain or reboot.
    Verification waits for the node's API server or kubelet to report the new version and for the health gate.
    Before the controller managers, schedulers or kubelets move, every control plane has to report the new API server; until then the node message starts `waiting for every API server to run`.
    The rollout message starts with `Kubernetes upgrade, <step> step:`, and a `NodeCompleted` event names each component a node now runs.
1. The rollout completes like any other, and `lastAppliedDigest` is the approved digest.
   Remove `approvedReboot` in a later change.

A node that fails or pauses stops the step, as any rollout stops.
Its message says why, and section 6 resumes it.
A node whose intermediate configuration cannot be built pauses with reason `IntermediateConfigFailed`: Git names the image in a component document, such as `KubeletConfig`, that the node's configuration lacks.
Apply that document without the version change first.
An older version in Git still pauses with `KubernetesDowngrade`.

## 16. The node the controller runs on

The controller runs two replicas on different nodes, and one of them leads.
When a rollout of the cluster the controller runs in reaches the node the leader runs on, the leader hands the rollout over to the other replica before the drain, and that replica drains and reboots the node.
The handover shows in `status.rollout.handover` and in the events:

```shell
kubectl -n talos-system get mcs workload -o jsonpath='{.status.rollout.handover}{"\n"}'
kubectl -n talos-system get events --field-selector reason=HandingOver
kubectl -n talos-system get events --field-selector reason=HandoverAccepted
```

The record names the rollout digest, the node, the leader's identity, the `successors` that were running on other nodes, when it was recorded and its deadline.
An identity is the pod name and a suffix unique to the process.
While the leader steps down, the node message reads `handing the rollout over to another replica of the controller before draining the node it runs on`.
The leader's process exits, and its container restarts in the same pod.
Until a successor takes the leader-election Lease or the deadline passes, the restarted process logs `waiting for a successor to take over before joining the leader election` and does not campaign; its pod is not ready meanwhile.
Once a successor verifies the handover, `acceptedBy` names it; the record is cleared when the node completes.
The replicas announce themselves in Leases named `talos-replica-<pod>`:

```shell
kubectl -n talos-system get leases -l talos.netic.dk/replica=true \
  -o custom-columns=NAME:.metadata.name,HOLDER:.spec.holderIdentity,NODE:.metadata.annotations.talos\.netic\.dk/node
```

Three outcomes need an operator:

- The node pauses with reason `ControllerNode` and a message that no other replica runs on another node.
  Make the second replica schedulable: it needs a node other than the leader's.
  The rollout continues by itself once that replica runs.
- The node waits with a message naming other sets mid-disruption, or nodes with Talos calls in flight.
  The leader does not hand over while another set drains or reboots a node, or while it pulls or installs a Talos installer for any set; it continues once they finish.
- The rollout is held with reason `HandoverUnverified`.
  The replica that took over was not one of the recorded successors, or took leadership after the deadline, so the handover may have been interrupted by an outage.
  When no successor took over by the deadline, this is the leader's own restarted process.
  Check that no node is half drained and the cluster is healthy, then resume as in section 6.
  The node goes through its gates again and is drained by the replica now leading, unless that replica runs on it, in which case it is handed over again.

The only control plane of the cluster the controller runs on is never handed over: section 9 still applies.

## 17. A rollout held after an outage or a restart

The controller holds a rollout when it cannot see what happened to a node in progress.
The rollout phase is `Paused`, `Stalled` is true with the hold's reason, and `status.rollout.hold` says since when:

```shell
kubectl -n talos-system get mcs workload -o jsonpath='{.status.rollout.hold}{"\n"}'
```

| Reason | Means |
| :--- | :--- |
| `KubernetesAPIOutage` | The cluster's Kubernetes API did not answer for 30 seconds while a node was being tried, drained, staged, upgraded, rebooted or verified. The rollout stays held after the API returns. |
| `TakeoverUnverified` | The controller process changed while a node was being drained, staged, upgraded, rebooted or brought back, as after a restart, a rolling update of the controller, or an outage of the management cluster's own API. The new process cannot tell whether the old one was cut off. |
| `HandoverUnverified` | Section 16. |

Nothing is sent to any node while the rollout is held, and a node the controller cordoned stays cordoned.
To continue:

1. Find the node in the message, and its phase and `lastAction` in `status.nodes[]`.
1. Check that the cluster's Kubernetes API answers and the cluster is healthy:

    ```shell
    kubectl --kubeconfig <cluster kubeconfig> get nodes
    talosctl -n <address> health
    ```

1. Check the node against its phase.
   A node in `Draining` still has pods to move; the drain continues where it stopped.
   A node in `Staging`, `Upgrading` or `Rebooting` may have rebooted already; compare `talosctl -n <address> get machinestatus` and the boot ID with `status.nodes[].bootID`.
   A node that will not come back needs the recovery in section 8 first.
1. Resume as in section 6.
   Every node in progress gets its full phase timeout again, counted from the resume, and goes on from its phase: a reboot that already happened is recognised by the new boot ID and is not issued again.

The controller continues without a resume in two cases.
A handover it verifies, section 16, and the reboot of the only control plane of a cluster it reaches through a kubeconfig.
While that node reboots and recovers, its cluster's API is down, and the controller expects that until the node's reboot or health timeout; a controller process that starts meanwhile waits for the node and continues once it runs the target configuration and Talos version.
An outage shorter than 30 seconds, such as a virtual IP moving between control planes, holds nothing.

Upgrade the controller itself between rollouts: a rolling update of its Deployment while a node is drained or rebooted holds that rollout.

## 18. Limit disruptive operations to an upgrade window

`spec.rollout.window` limits when a node operation that disrupts the cluster starts: a drain with its reboot or Talos upgrade, and a step of a Kubernetes upgrade.
Live changes still apply at any time.
Without a window, operations start whenever the gates pass.
Decisions 40 and 41 in [decisions.md](decisions.md) record the rules.

```yaml
spec:
  rollout:
    window:
      timeZone: Europe/Copenhagen   # IANA name, UTC by default
      recurring:
        - days: [Tuesday, Thursday]
          start: "22:00"           # wall-clock time in timeZone
          duration: 4h             # elapsed time
      ranges:                      # fixed windows, such as a planned change
        - start: "2026-12-12T08:00:00Z"
          end: "2026-12-12T16:00:00Z"
```

The window is open while any of its entries is open, and entries that overlap or touch count as one.
A recurring window belongs to the day it opens, so `22:00` for `4h` on Thursday closes at 02:00 on Friday.
Its duration is elapsed time: a window that spans a clock change closes an hour earlier or later on the wall clock.
A start time that the clocks skip forward over starts as late as the clocks skipped, so `02:30` on such a day is `03:30`; a time that occurs twice is its first occurrence.

The window lives in the `MachineConfigSet` manifest in Git, like the approval, and a change to it is reviewed like any other.
A change takes effect at the next reconcile and does not start a new rollout.

Read the state of the window:

```shell
kubectl -n talos-system get mcs workload -o jsonpath='{.status.window}{"\n"}'
```

`open` says whether it is open now, `closesAt` when the open window closes, and `nextOpening` when it next opens.
The controller looks 14 days ahead for recurring windows; a range further ahead is still found.

An operation starts only when the window stays open long enough for it to finish within the configured timeouts:

| Operation | Needs, with the defaults |
| :--- | :--- |
| Drain and reboot | `drain.timeout` + `rebootTimeout` + three times `healthChecks.timeout`, 80 minutes. |
| Drain and Talos upgrade | `drain.timeout` + twice `rebootTimeout` + `healthChecks.timeout`, 80 minutes. |
| Kubernetes upgrade step | The try timeout: twice `healthChecks.timeout` + `stabilizationPeriod` + 2 minutes, 22.5 minutes. |

Until then the node waits in `Preflight`, and its message starts `waiting for the upgrade window:` and names the time it can start.
The dry run, the installer pull and the request for an approval still happen outside the window, so a rejected configuration or a missing approval shows before it opens.
A node that waits does not take the cluster's disruption lease.
Shorter timeouts let more nodes start in one window.

When no window in the next 14 days, nor any range, is long enough, the node pauses with reason `UpgradeWindowTooShort`.
When the window cannot be read, such as an unknown time zone, `status.window.message` says why and the node pauses with reason `InvalidUpgradeWindow`.
Both pauses lift on their own once the window is fixed.

When the window closes before a drained node's reboot or upgrade could finish, the controller looks at whether the node's next boot has changed:

- The stage or the install has not started: the drain stops, the controller uncordons the node if it cordoned it, and the node returns to service unchanged. An event with reason `UpgradeWindowClosed` says so, and the node waits in `Preflight` for the next window, where it is drained again.
- The stage or the install has started: the node finishes its reboot and verification, whatever the time.

A node that fails, or does not come back, stays `Failed` and cordoned for an operator whether the window is open or not; section 8 covers it.
A resumed node waits for the window like any other.

## 19. Events and notifications

The controller records Kubernetes events on the `MachineConfigSet`, with the action `Reconcile` and a stable reason.
An event message carries node names, revisions, digests and configuration paths, never a value.
Read them with:

```shell
kubectl -n talos-system get events --field-selector involvedObject.kind=MachineConfigSet,involvedObject.name=workload
```

| Reason | Type | Raised when |
| :--- | :--- | :--- |
| `RolloutStarted` | Normal | A rollout is pinned to a revision and digest. |
| `RolloutCompleted` | Normal | Every node of the rollout runs the revision. The message names nodes left out: not installed, in maintenance mode or held. |
| `RolloutResumed` | Normal | The resume annotation restarted a paused rollout. |
| `ApprovalRequired` | Normal | A node starts waiting for an approval. The message carries the digest to approve. Raised once per wait. |
| `BreakGlassApproval` | Warning | The approval came from the `talos.netic.dk/approve-reboot` annotation. |
| `NodeDraining` | Normal | A node is drained for a reboot. Warning when a node was uncordoned by someone else and is drained again. |
| `NodeRebooting` | Normal | A node is rebooted. |
| `RebootReissued` | Warning | A reboot Talos never acknowledged is issued a second time. |
| `NodeUpgrading`, `NodeUpgraded` | Normal | A Talos upgrade is installed on a node, and the node runs the new version. |
| `KubernetesUpgradeStep` | Normal | A Kubernetes upgrade moves to its next step. |
| `EtcdLeadershipForfeited` | Normal | A control plane handed over etcd leadership before its reboot. |
| `NodeCompleted` | Normal | A node runs the desired configuration. |
| `NodeFailed` | Warning | A node failed and the rollout stops, section 8. |
| `NodeHeld`, `NodeReleased` | Normal | A hold was set on a node or removed, section 13. |
| `NodeInMaintenance` | Warning | A node that was running is in maintenance mode, section 14. |
| `NodeRemoved` | Normal | A node is no longer in the source. |
| `ActionFailed` | Warning | An action failed, such as a Talos call that got no answer. Decide retries or fails the node. |
| A pause reason | Warning | The rollout or a node paused. The reason is the one the `Stalled` condition carries, such as `DryRunRejected`, `EtcdQuorum` or `SingleControlPlane`; [metrics.md][metrics] section 3.1 lists them. Raised when the pause starts or its message changes. |
| A stall reason | Warning | The set cannot be reconciled and nothing changes until someone acts: `ConflictingSet`, `ClusterNotFound`, `SourceNamespaceNotAllowed`, `InvalidConfiguration`, `SnapshotNotFound`, `SecretNotFound` or `SecretInvalid`. Raised when the stall starts or its reason changes. |

A source that is not ready yet raises no event; the `SourceReady` condition and the `TalosMachineConfigSourceNotReady` alert report it.

### 19.1. Routing events and alerts

The Flux notification-controller cannot route these events.
Its `Alert` accepts event sources of the Flux kinds only, such as `GitRepository` and `Kustomization`: the `kind` of `spec.eventSources` is an enum in the API.
It also does not read Kubernetes events from the API server; Flux's own controllers post their events to its receiver.
An `Alert` on the `Kustomization` that applies the `MachineConfigSet` reports that the manifest was applied, not what the rollout did.

Route the rollout's state through one of these instead:

- The metrics and the `PrometheusRule` in `config/prometheus/`, through Alertmanager. They cover a paused rollout, a failed node, an approval left waiting, a source that is not ready, drift in `DiffOnly`, and a controller that stopped reconciling. [metrics.md][metrics] describes them. This is the supported path.
- A Kubernetes event exporter that watches events and forwards them to a chat or webhook receiver, filtered on `involvedObject.kind: MachineConfigSet` and the reasons above. Every event is then delivered, including the normal ones such as `NodeCompleted`.

Decision 42 in [decisions.md](decisions.md) records why the controller does not post to the notification-controller itself.

[contain]: contain.md
[decisions]: decisions.md
[metrics]: metrics.md
[samples]: ../config/samples/
