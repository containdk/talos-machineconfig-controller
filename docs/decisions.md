# Decisions

This document records the implementation decisions taken in this repository, one entry per decision.
Platform decisions belong in the contain-iaas decision records.
[plan.md][plan] holds the design these decisions implement.

## 1. Secrets travel as tokens in Git

**Context.**
The configuration that reaches a node holds the cluster's Talos PKI and bootstrap secrets.
Git is the desired state, and no secret may be stored in Git.

**Decision.**
Every secret-bearing field is written to Git as a token.
`${talos-secret:<path>}` stands for a field of the Talos secrets bundle and is set by field path, not by searching values.
`${bootstrap-secret:<group>.<key>}` stands for a value from `bootstrap-secrets.yaml`, as bob already defines it.
The controller resolves both in memory from the cluster Secret.
Tokenization and resolution share one list of field paths in `pkg/machineconfig`.

**Consequences.**
The pull request diff shows the exact per-node change without exposing a secret.
An unresolved token after resolution is an error.
A secret-bearing field missing from the path list would reach Git in clear, so the list is part of the contract and changing it is a breaking change.

## 2. The composer runs in the pipeline with a placeholder bundle

**Context.**
On day 2 nothing composes the configuration; `bob build cluster-config` runs on a workstation and needs the real secrets.
The enablement pipeline must not hold Tier 0 secrets.

**Decision.**
A composer task runs after `conductor enable` in the enablement pipeline.
It generates the base configuration from a fixed, committed placeholder secrets bundle, applies the rendered patches, validates in strict mode, tokenizes, and writes `machineconfig.yaml` and `node.yaml` per node.
bob runs the same package at bootstrap for the Git copy.
The binary is `/compose` in the controller image.

**Consequences.**
The output is deterministic, so a bootstrap build and a pipeline run of the same inputs produce identical files.
The merge gate proves that the configuration composes and validates.
Any step bob adds outside the patches has to move into the shared package or a cluster type patch, or day 2 would remove it.
The pipeline can only run once the inputs bob injects before Conductor are available to it, as [plan.md][plan] section 3.0 describes.

## 3. The controller has its own GitRepository

**Context.**
The existing `rollout` `GitRepository` checks out one cluster's `.generated` tree.
The controller needs every managed cluster's `talos/` directory.

**Decision.**
The controller reads from its own `GitRepository`, `talos-machineconfig`, on the same Forgejo repository and branch, with a sparse checkout of each cluster's `.generated/talos` directory.

**Consequences.**
The controller's source carries only machine configuration.
Adding a Hypervisor Cluster means adding its path to the sparse checkout.

## 4. The Talos API is reached with the mTLS talosconfig

**Context.**
Talos offers access to its API from inside Kubernetes as well as directly with a client certificate.
The controller has to reach Hypervisor Clusters whose Kubernetes API may be down while their Talos API is up.

**Decision.**
The controller uses only the mTLS `talosconfig` bob already writes for each cluster.
There is no Kubernetes-side Talos API access and no insecure mode.

**Consequences.**
Talos connectivity never depends on the target cluster's Kubernetes API.
One credential per cluster, with one custody model.
That credential is `os:admin`.

## 5. No automatic reboots; approval by digest committed to Git

**Context.**
Some configuration changes take effect only after a reboot.
An unattended reboot of Tier 0 compute is the autonomous remediation the platform principles rule out, and the accepted decision record wants disruptive operations to be explicit GitOps commits.

**Decision.**
`rebootPolicy` is `Never` or `Manual`, default `Manual`.
There is no `Automatic`.
Under `Manual`, a rollout that needs a reboot waits for `spec.rollout.approvedReboot.digest` to equal its rollout digest.
The approval is a reviewed commit to the reconciliation repository.
The annotation `talos.netic.dk/approve-reboot` is accepted as a break-glass path and reported as such.

**Consequences.**
Every reboot has an audit trail that names the exact change it covers.
A new revision changes the digest and invalidates an older approval.
Reboot-requiring changes wait for a human; that is intended.

## 6. The controller classifies reboot-requiring changes itself

**Context.**
The design assumed Talos would report when a change needs a reboot.
In Talos v1.14.1, `internal/app/machined/internal/server/v1alpha1/v1alpha1_server.go` rewrites the `AUTO` apply mode to `NO_REBOOT`, and `NO_REBOOT` persists and activates any configuration.
A change that Talos only picks up at boot is accepted and silently deferred.

**Decision.**
The controller compares the desired and active configuration and classifies every changed path as live, ignored, or needing a reboot, in `internal/diff`.
A path the classifier does not know needs a reboot.
[reboot-classification.md][reboot-classification] holds the classification.

**Consequences.**
The classifier is the only thing between a Git change and an unannounced reboot requirement.
An unknown path causes an unnecessary approval rather than a silent deferral.
The classification has to be reviewed against each Talos minor version.

## 7. One node at a time

**Context.**
A disruption budget allows more than one unavailable node, but each node's change has to pass the health gate before the next is trusted.

**Decision.**
A rollout handles one node at a time, workers before control planes and by name within each role.
The budget counts nodes that were already unavailable, and a per-cluster Lease allows one disruptive operation per cluster.

**Consequences.**
Rollouts on large Hypervisor Clusters are slow, particularly with VM migration during drains.
A bad configuration stops at the first node.

## 8. Snapshots in ConfigMaps hold tokenized configuration only

**Context.**
A rollout has to finish with exactly what it started with, also after a restart.
source-controller garbage-collects older artifacts, so a re-fetch by digest can fail.

**Decision.**
When a rollout starts, the controller saves the tokenized configuration of every node in a ConfigMap owned by the `MachineConfigSet`, and records its name in status.
Tokens are resolved again on each reconcile.

**Consequences.**
The snapshot stores no secret; its content is what is already in Git.
A restarted controller continues from the snapshot and never from a newer revision.
A missing snapshot stalls the rollout.
How a Secret rotated during a rollout affects the pinned digests is open.

## 9. Stage and reboot are one action pair

**Context.**
The disruptive path stages the configuration and then reboots.
Talos offers no cheap read of a staged configuration, so the controller cannot later tell whether a stage happened.

**Decision.**
`rollout.Decide` always emits `ApplyStaged` immediately followed by `Reboot` in one decision.
The reboot runs only if staging succeeded.
The boot ID is recorded before the reboot, and `Decide` never emits a reboot twice for one node in one rollout.

**Consequences.**
There is no persisted state between staging and rebooting that would need a staged-config read to verify.
A failed stage leaves the node running its current configuration and pauses the rollout.

## 10. Drain never forces and reports unmanaged pods as blocking

**Context.**
`kubectl drain` evicts a pod without a controller only with `--force`, which deletes it for good.
On a hypervisor, an eviction of a KubeVirt VM with a live-migration strategy triggers a migration.

**Decision.**
The drain evicts through the Eviction API only, respects PodDisruptionBudgets and the pods' own grace periods, and skips DaemonSet and mirror pods.
It never deletes a pod directly.
A pod without a controller is reported as blocking the drain.

**Consequences.**
A drain can stall on a PodDisruptionBudget, a migration or an unmanaged pod.
The rollout then pauses with the blocking pods named, and an operator decides.

A drain is also not done while a VolumeAttachment for the node remains, other than volumes of pods that stay.
Pods leaving does not mean their storage has: the CSI attacher detaches afterwards.

## 11. Disruptive steps require etcd quorum

**Context.**
Draining a worker moves load onto the rest of the cluster, and rebooting a control plane takes an etcd member away.

**Decision.**
Every disruptive step waits until etcd has quorum, whichever node it targets.
Rebooting an etcd member also requires quorum without it, counting the member only if it is healthy itself.

**Consequences.**
A cluster that has lost quorum gets no reboot from the controller until it recovers.
An unhealthy member can be rebooted when the healthy members keep quorum, which is often how it recovers.

## 12. Action intent is persisted, and recovery comes from observation

**Context.**
The controller persists status before it runs the actions of a decision.
A crash between the two leaves a phase whose action never ran.

**Decision.**
Each node records its last Talos action in `status.nodes[].lastAction`: the type, the attempt, when it was issued, whether Talos acknowledged it, and any error.
The node's own state decides what happened.
A live apply is idempotent, so it is issued again while the node is not in sync, at most three times, 15 seconds apart.
A stage and reboot is issued again only once, and only when Talos never acknowledged it, the node still runs the boot recorded before it, its stage is running and healthy rather than shutting down, and two minutes have passed.
Even then the node goes back to Draining rather than rebooting directly, so the drain, volume detachment, approval, lease, budget, etcd quorum and controller-node checks all run again before the second reboot.
An acknowledged reboot is never issued again.

**Consequences.**
An interrupted live apply recovers within seconds instead of failing at the health timeout.
A double reboot would need every one of those signals to be wrong at once.
A reboot Talos accepted but did not perform still fails at the reboot timeout, for an operator to look at.

[plan]: plan.md
[reboot-classification]: reboot-classification.md
