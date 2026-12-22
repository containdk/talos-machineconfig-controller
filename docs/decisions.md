# Decisions

This document records the implementation decisions taken in this repository, one entry per decision.
[plan.md][plan] holds the design these decisions implement.
Where a decision follows from how the Contain deployment works, the entry says so; [contain.md][contain] describes that deployment.

## 1. Secrets travel as tokens in Git

**Context.**
The configuration that reaches a node holds the cluster's Talos PKI and bootstrap secrets.
Git is the desired state, and no secret may be stored in Git.

**Decision.**
Every secret-bearing field is written to Git as a token.
`${talos-secret:<path>}` stands for a field of the Talos secrets bundle and is set by field path, not by searching values.
`${bootstrap-secret:<group>.<key>}` stands for a value from `bootstrap-secrets.yaml`, a second file in the cluster Secret.
The controller resolves both in memory from the cluster Secret.
Tokenization and resolution share one list of field paths in `pkg/machineconfig`.

**Consequences.**
The pull request diff shows the exact per-node change without exposing a secret.
An unresolved token after resolution is an error.
A secret-bearing field missing from the path list would reach Git in clear, so the list is part of the contract and changing it is a breaking change.

## 2. The composer runs without secrets, from a placeholder bundle

**Context.**
Composing a Talos configuration normally needs the cluster's secrets bundle, so it usually runs on a workstation that holds it.
A CI pipeline that composes and checks every change should not hold the administrative secrets of the clusters it composes for.

**Decision.**
The composer generates the base configuration from a fixed, committed placeholder secrets bundle, applies the rendered patches, validates in strict mode, tokenizes, and writes `machineconfig.yaml` and `node.yaml` per node.
Every composition, at installation or in a pipeline, goes through the same package.
The binary is `/compose` in the controller image.
The Contain deployment runs it as a task in its CI pipeline and from its bootstrap tool.

**Consequences.**
The output is deterministic, so a composition at installation and a pipeline run of the same inputs produce identical files.
A CI gate that runs the composer proves that the configuration composes and validates.
Any step an installation tool adds outside the patches has to move into the shared package or into a patch, or the next composition would remove it.

## 3. The controller has its own GitRepository

**Context.**
A `GitRepository` that serves Flux Kustomizations checks out what they need; in the Contain deployment, one cluster's generated tree.
The controller needs every managed cluster's `talos/` directory.

**Decision.**
The controller reads from its own `GitRepository`, `talos-machineconfig`, which can point at the same repository and branch, with a sparse checkout of each cluster's directory.

**Consequences.**
The controller's source carries only machine configuration.
Adding a cluster means adding its path to the sparse checkout.

## 4. The Talos API is reached with the mTLS talosconfig

**Context.**
Talos offers access to its API from inside Kubernetes as well as directly with a client certificate.
The controller has to reach remote clusters whose Kubernetes API may be down while their Talos API is up.

**Decision.**
The controller uses only the mTLS `talosconfig` of each cluster, the client configuration a Talos cluster is installed with.
There is no Kubernetes-side Talos API access and no insecure mode.

**Consequences.**
Talos connectivity never depends on the target cluster's Kubernetes API.
One credential per cluster, with one custody model.
That credential is `os:admin`.

## 5. No automatic reboots; approval by digest committed to Git

**Context.**
Some configuration changes take effect only after a reboot.
The clusters this controller manages are often the ones the rest of a platform runs on, and a reboot of their nodes disrupts everything on them.
An unattended reboot there is autonomous remediation on the most privileged infrastructure, and a disruptive operation should be an explicit, reviewed commit instead.
The Contain deployment's platform principles rule out autonomous remediation for this reason.

**Decision.**
`rebootPolicy` is `Never` or `Manual`, default `Manual`.
There is no `Automatic`.
Under `Manual`, a rollout that needs a reboot waits for `spec.rollout.approvedReboot.digest` to equal its rollout digest.
The approval is a reviewed commit to the repository Flux applies the `MachineConfigSet` from.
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
Rollouts on large clusters are slow, particularly with VM migration during drains.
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

## 9. The persisted slot is read before a reboot

**Superseded text.**
This entry first said that stage and reboot are one action pair: `Decide` emitted `ApplyStaged` immediately followed by `Reboot` in one decision, because Talos offered no cheap read of a staged configuration.
That premise was wrong.
Talos keeps the staged configuration in the `MachineConfig` resource with ID `persistent`, and the client reads it the same way it reads the active one.

**Context.**
The disruptive path stages the configuration and then reboots.
A reboot issued on a node whose stage did not land boots the old configuration, and the rollout only learns that in `Recovering`.

**Decision.**
`ApplyStaged` and `Reboot` are separate actions in separate decisions.
After the stage, `Decide` reads `PersistedInSync` from the observation and emits `Reboot` only once the persisted slot equals the desired configuration.
A stage that did not land is issued again like any other idempotent action; a stage that never lands fails the node at the health timeout.
The boot ID is recorded before the reboot, and `Decide` never emits a reboot twice for one node in one rollout unless the first provably never reached the node, see entry 12.

**Consequences.**
`Staging` is a phase in status, with a verified exit.
A reboot never runs on an unstaged node.
Reading the persisted slot needs `os:admin`, like the active one.

## 10. Drain never forces and reports unmanaged pods as blocking

**Context.**
`kubectl drain` evicts a pod without a controller only with `--force`, which deletes it for good.
On a node that runs KubeVirt, an eviction of a VM with a live-migration strategy triggers a migration.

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
Decision 39 makes one exception: the only member of a cluster the controller reaches from outside may be rebooted, since there is no quorum without it to keep.

## 12. Action intent is persisted, and recovery comes from observation

**Context.**
The controller persists status before it runs the actions of a decision.
A crash between the two leaves a phase whose action never ran.

**Decision.**
Each node records its last Talos action in `status.nodes[].lastAction`: the type, the attempt, when it was issued, whether Talos acknowledged it, and any error.
The types are `DryRun`, `ApplyTry`, `Commit`, `ApplyStaged` and `Reboot`.
The node's own state decides what happened.
A dry run changes nothing, so one that got no answer is issued again, at most three times, 15 seconds apart; one the node rejected pauses the node, see entry 15.
A try is issued again only while the active configuration differs from the desired one, which means no try is in effect; the same cap and delay apply.
A commit and a stage are idempotent and follow the same rule, with the persisted slot as the evidence.
A reboot is issued again only once, and only when Talos never acknowledged it, the node still runs the boot recorded before it, its stage is running and healthy rather than shutting down, and two minutes have passed.
Even then the node goes back to Draining rather than rebooting directly, and only once the approval, lease, budget, etcd quorum and controller-node gates pass again, because the drain itself evicts pods; the same gates and the volume detachment are checked once more before the second reboot.
The same holds for every drain step: the gates are checked before each eviction, so an approval withdrawn or a lease lost mid-drain stops the drain where it is, with the node still cordoned, and a staged node that was uncordoned is drained again only behind the gates.
A pause for a rejected configuration is latched: the other pauses are gates re-evaluated every reconcile, but a rejection cannot clear itself, so the node stays paused until a resume or a new revision.
An acknowledged reboot is never issued again.

**Consequences.**
An interrupted dry run, try or commit recovers within seconds instead of failing at the health timeout.
A double reboot would need every one of those signals to be wrong at once.
A reboot Talos accepted but did not perform still fails at the reboot timeout, for an operator to look at.
The error of a rejected dry run is the sanitised message from the node: the first line, with quoted spans removed, so it never carries a configuration value.

## 13. Live changes are tried, verified, then committed

**Context.**
A `no-reboot` apply persists and activates in one step.
A live change that breaks the node, say a network change that cuts it off from the API, survives a reboot, and the controller cannot reach the node to undo it.
Talos has a `TRY` mode that activates a configuration without persisting it and reverts to the persisted one when a timer expires, unless another apply follows.

**Decision.**
A live change is applied in `TRY` mode with a timeout that covers the apply, the verification and the stabilisation period, with a margin.
Once the node has been healthy for the stabilisation period, the same bytes are applied in `no-reboot` mode, which persists them and cancels the timer.
The controller never issues a second try while the first may be active: Talos would take the tried configuration as the revert target.
A try is only repeated while the active configuration differs from the desired one.
Nor is a staged apply ever issued while a try may be active: in Talos v1.14.1 every apply other than a try or a dry run cancels the revert timer, so a staged apply during a try would leave the tried configuration active with no revert coming.
The disruptive path never tries, and a node found with an active but unpersisted configuration, such as a try the controller lost track of, is verified and held healthy for the stabilisation period before it is committed, never committed on sight.

**Consequences.**
A node that loses its network under a tried change reverts on its own and comes back with its old configuration.
A node that reverted before the commit fails the rollout with that message, rather than persisting something that was never verified.
A commit that landed after the controller died is recognised through the persisted slot on the next reconcile, and the node completes without a second write.
The try timeout is derived from the health timeout and the stabilisation period, so a policy with a long health timeout keeps a tried configuration longer.

## 14. Sets start in DiffOnly

**Context.**
The first `MachineConfigSet` for a cluster meets nodes installed from an ISO or another installation path, with a configuration composed outside Git.
If the tree in Git does not reproduce them, the first reconcile would start rewriting every node.

**Decision.**
`spec.mode` defaults to `DiffOnly`.
In that mode the controller compares, reports each node's differing paths and their class in `status.nodes[].changes`, with `changeCount` and `persistedInSync`, and issues no Talos write.
An operator switches the set to `Reconcile` once the changes are the ones expected.
A set switched back to `DiffOnly` during a rollout pauses it.

**Consequences.**
The first run on a cluster proves that Git reproduces the nodes before anything is applied.
Every new set needs one deliberate commit to start applying.
`changes` lists paths and classes only, never values, and is capped at 32 entries; `changeCount` is the full number.

## 15. A dry run precedes every change

**Context.**
Strict validation in the controller catches what the machinery can check without a node.
The node checks more: its own hardware, its installed version, and the state a change starts from.
A configuration that fails there would otherwise be found out by a try, or worse by a staged apply and a reboot.

**Decision.**
Every node passes a dry run in `Preflight` before any gate, approval or action.
The dry run sends the resolved bytes with `dryRun` set, so nothing on the node changes.
A rejection, which Talos answers as `InvalidArgument`, pauses the node with the reason `DryRunRejected` and the node's sanitised message; a new revision or a resume after a fix retries it.
The controller records a rejection as `lastAction.rejected`, apart from any other failure: a transport failure is retried like an unanswered dry run, since only the node's own refusal says the bytes are wrong.
The same distinction holds for a try, a commit and a staged apply, where a rejection pauses with `ConfigRejected` and a transport failure is retried.
A dry run is only issued in `Preflight`, so it never runs while a try is active.

**Consequences.**
An invalid configuration never drains a node or asks for an approval.
A reboot-requiring change is validated before the operator is asked to approve it.
The dry run costs one request per node per rollout.

## 16. etcd learners do not vote, alarms count as unhealthy, and a control plane is verified by its API server

**Context.**
Quorum is counted over voting members.
A learner is listed as a member while it catches up, and counting it would overstate the margin a reboot has.
An etcd member with an alarm raised, such as `NOSPACE`, answers but cannot take writes.
A control plane whose kubelet is Ready may still run no API server.

**Decision.**
The member counts passed to `Decide` leave learners out, and a learner is marked on its node so its absence costs no vote.
A member is healthy only when its status reports no errors and no alarm is raised for it.
A control plane is verified only when a `kube-apiserver` pod on it is running and ready, read through the target cluster's Kubernetes API; without that API the check is false.
Between nodes the rollout waits for `spec.rollout.cooldown`, one minute by default, after a node completes before the next one starts.

**Consequences.**
A cluster with a joining learner does not get a reboot approved on the strength of that learner.
A control plane whose API server did not come back after a reboot fails the health gate rather than passing on node readiness.
The cooldown gives the cluster time to settle between nodes, and a rollout of n nodes takes at least n minus one cooldowns.

## 17. A commit has a deadline and a precondition

**Context.**
Talos applies a `no-reboot` apply unconditionally.
A node that reverted a try, because the change cut it off, would take a commit that arrives afterwards and persist the reverted configuration without any check.
Omni (siderolabs/omni, Business Source License, read for its behaviour only) guards the same race with a confirm deadline and a check of the boot ID and the active configuration before the confirming apply.

**Decision.**
The try is recorded in `status.nodes[].try` with its start, the node's boot ID and a commit deadline, the try timeout minus a margin.
`Decide` fails the node instead of committing once the deadline has passed, in Verifying as well as in Committing.
The commit action carries the deadline and the boot ID.
Right before the call the controller re-reads the boot ID and the active configuration, and sends nothing when the boot ID changed or the active configuration is not the desired one.
The call runs under the deadline as its context deadline.
A try the controller adopted rather than issued has no known timer, so its commit carries the boot ID check only.

**Consequences.**
A commit can no longer land after a revert.
A controller that was down for longer than the try window fails the node, and a resume starts a new try.

## 18. etcd leadership is forfeited before a control-plane reboot

**Context.**
Rebooting the etcd leader forces a leader election while the member is going down.
Omni forfeits leadership before it reboots a control plane when the cluster has more than one.

**Decision.**
The reboot action of an etcd member in a cluster with more than one member carries a forfeit flag.
The controller asks the member to forfeit leadership, with a one-minute timeout, and only then reboots.
A failed forfeit stops the reboot and is recorded on the node like a transport failure, so the re-issue rules apply.

**Consequences.**
The leader moves before the reboot instead of during it.
A member that does not lead forfeits nothing and reboots as before.

## 19. Rollouts hold while tuppr upgrades and for nodes on another Talos version

**Status.**
The hold on tuppr's upgrades applies under every `talosUpgrade` policy.
The Talos version hold applies under `External`; under `Controller`, entry 24 turns it into the trigger of an upgrade.

**Context.**
tuppr upgrades Talos and Kubernetes on the same nodes, and neither controller knows of the other.
Omni never holds its upgrade and configuration locks on a machine at once, and never applies configuration to a machine whose version is out of sync.

**Decision.**
The controller lists tuppr's `TalosUpgrade` and `KubernetesUpgrade` objects in the target cluster.
Any one in a phase other than none, `Completed` or `Failed`, and not suspended, holds the rollout: nothing is dry-run, tried, drained, staged or rebooted until it finishes.
A node already mid-try is still committed, and a node already rebooting is still recovered.
A cluster without tuppr has no such kinds and no hold; a listing that fails for another reason holds, since an upgrade may be running.
A node whose Talos version differs from the one its configuration was composed for, read from the installer image tag, waits in Preflight for the upgrade.
Both holds show in the node message and the rollout message.

**Consequences.**
A configuration rollout and a Talos upgrade no longer touch a node at the same time.
A configuration composed for the next Talos version reaches a node only after tuppr has taken it there.

## 20. Talos upgrades stay with tuppr, and the version is one input in Git

**Status.**
Superseded by entry 24.
The controller now upgrades Talos itself, and tuppr remains one choice under `talosUpgrade: External`.
The text below is the decision as it was taken.

**Context.**
The Contain deployment gave Talos and Kubernetes version upgrades to tuppr before this controller existed.
Now that the controller applies machine configuration over the same Talos API, the split was reviewed against tuppr and kangal-patch, two community controllers that upgrade Talos.
We do not maintain what the community already maintains.

**Decision.**
Talos OS upgrades stay with tuppr, and this controller does not upgrade Talos.
tuppr handles the A/B partition switch, pre-pulls the installer, runs each upgrade from a node other than the one it upgrades, and has maintenance windows, hooks and Alertmanager silences.
It is actively maintained.

The Talos version is one input in Git.
The rendering step writes it into the composed installer image and into the `TalosUpgrade` alike, so the two cannot disagree.
tuppr takes the installer image from the node, from `UnattendedInstallConfig` when present and from `machine.install.image` otherwise, and replaces only its tag.
The controller applies both documents as ignored changes, so the installer repository named in Git is on the node before tuppr reads it.
Decision 19 orders the two: tuppr upgrades a node, then the controller applies the configuration composed for the new version.

Kubernetes component upgrades stay with tuppr for now.
Whether this controller takes them over is open in [plan.md][plan] section 17; entry 31 lets a set opt in.

**Consequences.**
A `KubernetesUpgrade` runs `talosctl upgrade-k8s`, which rewrites the kubelet and control-plane images in every node's machine configuration outside Git.
When it completes, the hold lifts, and a Git copy that still names the old images would be applied as a live change, downgrading the kubelet and the control plane.
The controller therefore needs a Kubernetes version hold beside the Talos one, [plan.md][plan] section 9.5, and the Kubernetes version has to be one input in Git as well.

Coordination runs one way.
tuppr holds for nothing outside itself and can start an upgrade during a drain or a reboot by this controller.

Moving Kubernetes upgrades into this controller would change that split in the Contain deployment as well.

## 21. A missing persisted configuration is the one the node booted with

**Context.**
The controller read a missing `persistent` MachineConfig as maintenance mode and so as out of sync.
The end-to-end test on QEMU showed otherwise: an installed Talos 1.14 node has no such resource after it boots.
Talos creates it on a `no-reboot` or `staged` apply, and its configuration acquisition skips it when the STATE partition is the only source.
A `try` apply changes only the active resource.
A node in maintenance mode has no active configuration either, and the controller already stops at reading the active one.
Every freshly installed node would have stayed `OutOfSync` for good.

**Decision.**
The observation records that the resource is missing, and `Decide` settles `PersistedInSync` before it does anything else.
Without the resource, the persisted configuration is the one the node booted with, and only a try has changed the active configuration since.
`PersistedInSync` is therefore true when the active configuration matches and this controller has no try outstanding on the node, and false otherwise.

**Consequences.**
A newly installed node is in sync once its active configuration matches Git.
The controller's own try is still committed, because its recorded try keeps `PersistedInSync` false.
A try someone else issues by hand after a boot is not seen; the controller treats the node as in sync until the try reverts on its timer, and then sees drift.
Entry 9 is unaffected: a staged apply always creates the resource, so the check before a reboot reads it as before.

## 22. Rollouts hold for nodes on another Kubernetes version

**Status.**
Applies under `kubernetesUpgrade: External`, the default.
Under `kubernetesUpgrade: Controller`, entry 31 turns it into the trigger of an upgrade.
Entry 34 lets a newer revision replace a rollout paused with `KubernetesDowngrade`.

**Context.**
Entry 20 leaves Kubernetes upgrades with tuppr.
Its `KubernetesUpgrade` runs `talosctl upgrade-k8s`, which rewrites the kubelet and control-plane images in each node's machine configuration outside Git.
Once the upgrade completes, the tuppr hold of entry 19 lifts, and a Git copy that still names the old images would reach the node as a live change and downgrade it.
The Talos version hold of entry 19 does not cover this: the installer image is unchanged.

**Decision.**
The controller reads the Kubernetes versions a configuration names from the tags of its component images: `machine.kubelet.image` or the `KubeletConfig` document, and on a control plane `cluster.apiServer.image`, `cluster.controllerManager.image` and `cluster.scheduler.image` or the `KubeAPIServerConfig`, `KubeControllerManagerConfig` and `KubeSchedulerConfig` documents.
It reads the documents as written; Talos's typed accessors fill in a default image, which would report a version nobody chose.

It compares the kubelet version with `status.nodeInfo.kubeletVersion` of the node's Kubernetes Node.
It compares the three control-plane versions with the image tag of the node's own `kube-apiserver` mirror pod, the pod it already reads to verify the control plane.
`upgrade-k8s` moves the three components together, and the per-node pod shows a control plane that has not been upgraded yet, where the discovery `/version` endpoint answers for whichever API server the load balancer picks.

A newer version in Git waits in Preflight, since the upgrade is expected from tuppr.
An older one pauses the node with the reason `KubernetesDowngrade`, since applying it would downgrade the component.
The pause is re-evaluated on every reconcile, like the other pauses but the rejections, and lifts once the versions agree.
Versions that cannot be ordered pause the same way.

A configuration without an image, or with an image whose tag names no version, runs Talos's default for the node's Talos release, which the controller cannot know.
It holds nothing, unless the node's active configuration names a version for that component, as `upgrade-k8s` writes one.
Applying it would then replace the upgraded image with the default, so the node pauses with `KubernetesDowngrade` as well.
A version the controller cannot observe holds nothing, as for Talos.
The Kubernetes API that reports it is the one tuppr's upgrades are listed from, and a failed listing holds the cluster, so a version is unknown without a hold only for a node that has not registered or a control plane without a `kube-apiserver` pod.

**Consequences.**
A configuration that names a new Kubernetes version reaches a node only after tuppr has upgraded it, and a Git copy that lags an upgrade stalls the rollout instead of downgrading Kubernetes.
The Kubernetes version has to be one input in Git that the rendering step writes into the component images and the `KubernetesUpgrade` alike, as entry 20 does for Talos.
A site that leaves the images out of its configuration has no hold before an upgrade, and after one its rollouts pause until Git names the versions `upgrade-k8s` wrote.
The configurations `cmd/compose` writes always name every image, since the composer requires a Kubernetes version.
A rollout pinned before a Kubernetes upgrade that pauses after it cannot take the revision that fixes Git, which waits for the pinned rollout; [plan.md][plan] section 17 records that as open.

## 23. Prototype: Talos upgrades in the controller

**Status.**
A spike behind `spec.rollout.talosUpgrade: Controller`, default `External`.
Entry 24 makes it the supported upgrade path.
Entries 35 and 36 move the pull and the install out of the reconcile.

**Context.**
Entry 20 leaves Talos upgrades to tuppr.
A security review of tuppr found node annotations that steer the installer target, an `os:admin` Secret reachable from hook Jobs, broad default RBAC and an AGPL-3.0 licence.
The controller already holds `os:admin`, already drains and reboots under an approved digest, and already holds a node whose Talos version differs from the one its configuration was composed for, entry 19.
Talos 1.14 offers `LifecycleService.Upgrade`, which installs into the inactive A/B slot and streams progress, and `ImageService.Pull`; `MachineService.Upgrade` is deprecated and goes in Talos 1.18.
Talos 1.13 and later no longer check etcd before an upgrade.

**Decision.**
Under `Controller`, the Talos version hold of entry 19 becomes the trigger for a newer version; an older one, or one that cannot be ordered, pauses the node with `TalosDowngrade`.
The installer image is the one the desired configuration names, so the Talos version stays one input in Git.
The classifier reports an installer tag that names another version as `Upgrade`, above `Reboot`, for review in `DiffOnly`; the rollout plans from the node's version, not from the class.
The upgrade needs the approval of a reboot, and passes the same gates: approval, controller node, single or two-member etcd, budget, quorum and lease.
Before the first drain, the installer is pulled on every node of the rollout that needs it; three failed pulls pause the rollout before any node is disrupted.
The upgrade runs after the drain, as its own action with its intent in `lastAction`, then the reboot of entry 9 with its boot ID and re-issue rules.
Talos reports a failed install as a non-zero exit code in the stream, not as an error; the controller records it as a rejection and fails the node without retrying.
A broken stream is a transport failure and is retried up to three times, since the inactive slot holds nothing the node uses.
Back on the new version, the node returns to `Preflight`, still cordoned, and the configuration composed for that version is dry-run and applied by the live or disruptive path.
A node that boots its old version fails.

The configuration is not dry-run before the upgrade, since the old version may not know its fields.
The configuration and the upgrade are not combined into one reboot: staging a configuration for a version the node does not yet run would be validated by the wrong version.
A node with a reboot-class change therefore reboots twice in the rollout, both under the one approval.

**Consequences.**
The controller gains no new credential, RBAC or workload: the pull, the install and the reboot are calls on the Talos API it already uses.
The pull and the install run inside the reconcile, for up to 10 and 15 minutes, which holds that set's reconcile and approaches the 15-minute disruption lease.
Kubernetes component upgrades, approval consumption, silences and metrics are not part of this prototype; [plan.md][plan] section 17 lists them.
Entries 25 to 27 add the pinned installer and the support-matrix checks.

## 24. The controller upgrades Talos, and External serves other upgrade tools

**Status.**
Supersedes entry 20.
Makes the prototype of entry 23 the supported upgrade path.

**Context.**
Entry 20 left Talos upgrades to tuppr, and entry 19 made the controller hold while tuppr works.
Coordination ran one way: tuppr holds for nothing outside itself, and can start an upgrade during a drain or a reboot by this controller.
Entry 23 recorded a security review of tuppr: node annotations steer the installer target, hook Jobs can reach an `os:admin` Secret, the default RBAC is broad, and the licence is AGPL-3.0.
The controller already holds `os:admin`, drains and reboots under an approved digest, waits for etcd quorum, and recovers by observing the node.
From Talos 1.14 an upgrade is three calls on the Talos API it already uses: `ImageService.Pull`, `LifecycleService.Upgrade` and a reboot.
The prototype of entry 23 passed its unit tests and the end-to-end tests on Talos in QEMU, where it upgraded both workers from Talos 1.14.5 to 1.14.7.
Netic's Contain platform chose this path for its bare-metal clusters; [contain.md][contain] describes that deployment.

**Decision.**
`spec.rollout.talosUpgrade: Controller` is the supported way to upgrade Talos.
The controller upgrades a node when the installer image in Git names a newer Talos version than the node runs, under the approval and gates of entry 23.
One controller then owns both the configuration and the version of a node, so no two controllers act on it at once.

`External` stays, for users who upgrade Talos with another tool such as tuppr.
Under `External` the holds of entries 19 and 22 apply as before.
`External` remains the default, so installing the controller next to an existing upgrade tool changes nothing until a set opts in.

The controller will also upgrade Kubernetes.
A Kubernetes upgrade is a change of the kubelet and control-plane images in Git.
Today the controller applies such a change live without an approval, which is not safe for an upgrade.
It becomes a disruptive rollout that waits for an approval, and changes one component at a time across the cluster, in the order the Kubernetes version skew policy requires: `kube-apiserver` on each control plane, then `kube-controller-manager` and `kube-scheduler`, then the kubelet on each control plane and each worker.
Until that is built, the hold of entry 22 applies, and Kubernetes upgrades need another tool.

**Consequences.**
Talos upgrades are no longer out of scope, and [plan.md][plan] sections 9.5, 16 and 17 say so.
The questions of how tuppr learns that the controller is disrupting a node apply only under `External`.
The open items of entry 23 remain open: approval consumption, a check against the Talos and Kubernetes support matrix, silences and metrics.
The project maintains the upgrade logic itself instead of relying on a community controller.

## 25. The installer is pulled and installed by digest

**Context.**
Under `talosUpgrade: Controller` the installer comes from the desired configuration, `machine.install.image` or `UnattendedInstallConfig` `installer.image`.
A tag can be moved in the registry, so the bytes a node installs could differ from those the rollout was reviewed with, and from node to node.
The Contain rendering step writes `<repository>:<tag>@<digest>`.
Talos stores a pulled image under `<repository>@<digest>` and looks an install up by the exact reference it was given, so `LifecycleService.Upgrade` with `<repository>:<tag>@<digest>` fails after a successful pull with "not found in containerd store".

**Decision.**
The Talos version still comes from the tag.
`ImageService.Pull` and `LifecycleService.Upgrade` get `<repository>@<digest>`, the tag dropped.
An upgrade to an installer without a digest pauses the rollout with `InstallerNotPinned`, naming the reference, before any installer is pulled on any node.
The action refuses such a reference as well, so a tag never reaches a node even if `Decide` let one through.
A node that needs no upgrade is not checked: its installer is never pulled.

**Consequences.**
Every node of a rollout installs the same bytes, the ones in Git.
A site that renders a tag only cannot use `talosUpgrade: Controller` until it adds the digest; under `External` nothing changes.
A rollout paused this way is pinned, so the revision that adds the digest waits for it, the gap [plan.md][plan] section 17 records for `KubernetesDowngrade`.

## 26. A Talos upgrade moves at most one minor release

**Context.**
Talos's own support matrix, in the `compatibility` package of the Talos machinery, allows an upgrade to skip a minor release: 1.14 accepts hosts from 1.12.
Sidero writes upgrade notes and migrations per minor release, and a skipped one is a path few run.
The matrix in the machinery version the controller is built with knows releases up to its own, and a newer target is unknown to it.

**Decision.**
Under `talosUpgrade: Controller`, a step that skips a minor release pauses with `UnsupportedVersionStep` before any installer is pulled, and the message names the skipped minors.
A step the machinery's `UpgradeableFrom` refuses pauses the same way, with Talos's reason.
A target release the matrix does not know pauses too, asking for a newer controller: the controller cannot check what it does not know, and its configuration loader may not know the new release's documents either.
A change of major version goes through the matrix only.
An older version still pauses with `TalosDowngrade`, checked first.
Under `External` none of this applies: the node waits for the other tool, which has its own checks.

**Consequences.**
Each Talos minor release needs a controller built with the machinery of that release before the controller upgrades nodes to it.
Renovate bumps the machinery with Talos, so this is a release of the controller, not a code change.

## 27. Kubernetes versions are checked against the target Talos release

**Context.**
Each Talos release supports a range of Kubernetes versions, and the machinery's `compatibility` package carries it.
A configuration composed with a Kubernetes version its Talos release cannot run passes the dry run and fails only once applied.
During an upgrade by the controller, the node boots the new Talos release with the kubelet and control plane it runs now; the new configuration applies after that boot.

**Decision.**
`Decide` checks every Kubernetes version the configuration names against the Talos release the configuration names, or the node's when it names none, using `KubernetesVersion.SupportedWith`.
For an upgrade under `talosUpgrade: Controller`, the kubelet and API server versions the node runs now are checked against the target too.
A version outside the range pauses with `UnsupportedKubernetesVersion`, and the message names the Kubernetes and the Talos version.
The check runs in `Preflight` after the version holds and before the dry run, and for an upgrade on every node of the rollout before any installer is pulled.
A Talos release the matrix does not know holds nothing here: an upgrade to one is refused by entry 26, and a node another tool took there is not this check's to stop.
The matrix is read from the machinery, not kept in this repository.

**Consequences.**
An upgrade that would leave a node on a Kubernetes version its new Talos release does not support stops before any node is disrupted; the operator moves Kubernetes first.
The check applies under `External` too, which closes the support-matrix item of [plan.md][plan] section 17.

## 28. A validation error names the document and field, never a value

**Context.**
Talos validates a configuration with free-text messages, collected per document into a list, and many of them quote the rejected value.
After resolution a value can be a secret, so the controller dropped the message and reported only that validation failed, with the bootstrap secrets it had substituted.
An operator then had no field to look at.

**Decision.**
The controller splits the validation error into its problems and reports each as the document kind and Talos's message, such as `UnattendedInstallConfig: provisioning.diskSelector.match is required`.
The name of a named document is left out, since it is a value too.
A message keeps its first line, with every span in double quotes or backticks replaced by `"..."`.
It is shown only when no word of it, and no part of a longer word, matches a word of any value in the resolved configuration; fragments shorter than three characters, such as `1` or `on`, are not compared.
A problem whose message fails that check is reported by document kind alone, with the note that its message is withheld.
When anything was replaced or withheld, the substituted bootstrap secrets are listed as before.
At most five problems are listed.

**Consequences.**
The `InvalidConfiguration` condition and the log name the field for most problems: Talos messages mostly name field paths and rules.
The check compares against every value in the configuration, not only secrets, so a message that happens to repeat a word of a harmless value, such as a machine type, is withheld too.
A validator that printed a value transformed beyond its words, such as a decoded secret, would pass the check; none of the Talos 1.14 validators does.
Errors from loading the configuration, before validation, are still reported without the loader's message, since the YAML decoder quotes truncated values the check cannot recognise.

## 29. An operator holds a node out of rollouts by name, in the spec or by annotation

**Context.**
Omni can lock a machine so that no update touches it.
An operator who is repairing a node, or who does not trust one, needs the same here: every rollout leaves that node alone and goes on with the others.
`spec.suspend` stops the whole set, and a pause stops a whole rollout.

**Decision.**
`spec.rollout.heldNodes` lists node names to hold, and the annotation `talos.netic.dk/hold-nodes` on the `MachineConfigSet`, a comma-separated list, adds to it.
The spec is the normal path: the hold is a reviewed commit with an audit trail, like an approval, entry 5.
The annotation is the break-glass path, operable with `kubectl annotate` without waiting for a merge; a hold only ever stops changes, so it cannot be abused to cause one.
Like the break-glass approval, it survives a Flux reconcile as long as the manifest in Git does not set that annotation, since Flux applies with server-side apply and leaves fields it does not manage alone.
A list of names on the `MachineConfigSet` was chosen over an annotation on the Kubernetes `Node`: it lives on the management cluster beside the approvals, needs no write access to the target cluster, and works for a node that has no `Node` object, such as one that never joined or whose kubelet is broken.

A held node is `Held`.
It is not dry-run, applied, drained or rebooted, and its message says who holds it and how many paths differ.
A node takes the hold in `Pending`, `Preflight`, `AwaitingApproval` or `Paused`, provided no try is in flight and no reboot is recorded; one further along finishes its step first, since leaving it would strand a try that reverts on its own or a reboot the controller can no longer recover.
A held node counts as finished for the rollout, so it is never the node in progress and the next node starts without it.
It occupies no place in the rollout; when it is unavailable, it still counts against the disruption budget, which measures how many nodes are down, not why.
The rollout completes around it, and its message names the held nodes as waiting for the hold to be removed.
A held node that differs from Git starts no rollout, and `status.lastAppliedRevision` does not move while one differs.
When the hold is removed, a node in an active rollout returns to `Pending`, and a node that still differs after the rollout starts a new one.

**Consequences.**
A held node can stay out of sync for as long as the hold lasts, and later revisions still reach every other node.
A rollout does not stay open waiting for a held node, which would hold back every later revision behind the pinned snapshot, section 7 of [architecture.md][architecture].
A node held while it was cordoned by the controller stays cordoned until it rejoins a rollout and completes.

## 30. A node in maintenance mode is recognised by asking it, without credentials

**Context.**
A Talos node without a machine configuration, freshly booted or reset, runs in maintenance mode.
Talos 1.14 then serves its API with a certificate from a maintenance CA of its own, does not ask for a client certificate, and allows reads only.
The controller's mTLS connection fails the handshake against such a node, so it read no configuration and acted on nothing, but it reported only a failed read, and nothing but that failure kept it from applying.
Omni checks for maintenance mode explicitly.

**Decision.**
When the read of a node's active configuration fails for a reason other than an unreachable node, the controller asks the node whether it is in maintenance mode.
It opens a separate connection, as `talosctl --insecure` does: it does not verify the server and presents no client certificate, and it reads only the `MachineStatus` resource.
A stage of `maintenance` marks the node `Maintenance` in the observation, with `TalosReachable` false; any other answer, or an error, leaves the failed read as it was.
`Decide` sends such a node nothing.
A node that has not started a change, or has finished one, goes to the phase `Maintenance` and the rollout goes on without it, as with a node not yet installed.
A node found in maintenance mode in the middle of a change, from the try to the uncordon, or with a reboot recorded, fails and pauses the rollout: its configuration disappeared under the controller.
A node that was running before and is now in maintenance mode raises a warning event.
Once the node has a configuration again, it rejoins like a node that was installed late.

**Consequences.**
The probe is the one call that does not verify the server, which section 2 of [security.md][security] otherwise requires.
It is safe because of what crosses it and what its answer can do: no credential, no configuration and no write cross it, and the only effect of a `maintenance` answer is that the controller leaves the node alone.
An attacker who can answer in the node's place can make the controller skip that node, and could already do so by refusing the connection.
A running node is never probed, since its authenticated read succeeds; an unreachable node is not probed either.
The check is exercised against a fake client and a TLS server in the unit tests; the end-to-end tests do not yet boot a node into maintenance mode.

## 44. Without a stored bundle, the controller recovers a cluster's Talos secrets from a control plane

**Context.**
Resolving the tokens needs the cluster's secrets bundle, and the cluster Secret was its only source, so every cluster's Talos and Kubernetes CAs and keys had to be copied into the management cluster and kept there.
The controller already holds `os:admin` on every cluster it manages, and a control plane's active configuration carries every value of the bundle.
A stored copy therefore gives nothing the controller could not read, and adds a place the keys can leak from.

**Decision.**
`talos-secrets.yaml` is optional.
Without it, the set reconciler reads the active configuration of the first control plane the set names that answers, derives the bundle as `talosctl gen secrets --from-controlplane-config` does, and keeps it in memory, keyed on the Talos credential's version.
A bundle in the Secret still wins.
When no control plane answers, `SourceReady` is `False` with `TalosSecretsUnavailable`, the reconcile backs off, and nothing is decided.

**Consequences.**
No copy of the cluster's keys outside the cluster for upgrades.
The running cluster's keys are the ones the configuration resolves with, so a CA or key change in Git is not rolled out; it stays a procedure of its own.
A credential that renews, as a Talos-issued service account credential does every few hours, refreshes the bundle, so a rotation done on the cluster is picked up.
Recovery needs a reachable control plane; a cluster whose control planes are all down cannot be resolved, and it cannot be rolled out to either.
`bootstrap-secrets.yaml` still comes from the Secret: values that are not Talos's own have no copy on the nodes to recover.

[architecture]: architecture.md

## 31. Kubernetes upgrades in the controller, one component at a time

**Context.**
Entry 20 left Kubernetes component upgrades with tuppr, and [plan.md][plan] section 17 asked whether this controller should take them over.
The component images are machine configuration already in Git, and `talosctl upgrade-k8s` rewrites them on the nodes outside Git, which is why entry 22 needed a hold.
The classifier called `machine.kubelet`, `cluster.apiServer`, `cluster.controllerManager`, `cluster.scheduler` and the `Kube*Config` documents `Live`.
A version change there reached a node through the live path whenever the controller could not see the running version, with no approval and in no particular order.
The [version skew policy][skew] allows no kubelet, controller manager or scheduler newer than an API server it reaches, and the API server moves one minor version at a time.

**Decision.**
An image of a Kubernetes component whose tag names another version is classified `KubernetesVersion`, above `Live` and below `Reboot`.
Every other change under those prefixes stays `Live`: it restarts the component on the version it already runs, which needs no order and no approval.

`spec.rollout.kubernetesUpgrade` chooses who upgrades, `External` by default.
`External` keeps the hold of entry 22.
When Kubernetes reports no version for a component, the version the node's active configuration names stands in, so a version change between Git and the node waits or pauses instead of going live.

Under `Controller` the rollout upgrades Kubernetes itself, in steps, recorded in `status.rollout.kubernetesStep`:

1. `APIServer`: `kube-apiserver` on each control plane.
1. `ControllerManagerScheduler`: `kube-controller-manager` and `kube-scheduler` on each control plane.
1. `Kubelet`: the kubelet on each control plane, then on each worker.
1. `Configuration`: the rest of the revision, through the usual live or disruptive path.

A step needed by no node is skipped.
Every node passes through every step one at a time, and a node a step changes nothing on passes at once.
A node that needs an earlier step than the rollout is in, such as a control plane installed late, sends the rollout back to that step before anything moves past it.

In a step, the controller builds each node's intermediate configuration from the node's active configuration, with the images of the step's components and of every earlier step's set to those Git names.
It does not build it from the desired configuration with the later components held back.
That would carry the revision's other changes into a live apply, reboot-class ones included, without their gates.
From the active configuration the only change is images, which Talos applies live, and building it again from the tried configuration yields the same configuration, so the try, the revert check and the commit check work as they do for any live change.
The controller observes the node against that configuration and sends only it; an action that finds the rollout in another step than the one it observed sends nothing.
A component whose image Git names in its own document, where the node's configuration has no such document, pauses the node with `IntermediateConfigFailed` rather than add one that could conflict with the node's `v1alpha1` fields.

A step is a live apply, but it upgrades Kubernetes, so it needs the rollout's approval, the same `spec.rollout.approvedReboot.digest` a reboot uses, and the cluster's disruption lease.
`rebootPolicy: Never` does not stop it, since nothing reboots.
`Verifying` waits until the node's API server or kubelet reports the new version, as well as the usual health gate.
Before a step moves a controller manager, scheduler or kubelet, every control plane has to report an API server at least as new as the version it moves to.
A downgrade still pauses with `KubernetesDowngrade`.
A version more than one minor release ahead pauses with `KubernetesVersionSkip`.
A rollout that would upgrade both Talos and Kubernetes pauses with `KubernetesWithTalosUpgrade` before either starts: a node waiting for its Talos upgrade would hold every node's Kubernetes step, so the two go in separate revisions.

**Consequences.**
Under `Controller` nothing rewrites the images outside Git, so entry 22's case of a pinned rollout that pauses after an outside upgrade does not arise.
Under `External` it still does, and [plan.md][plan] section 17 keeps it open.
`upgrade-k8s` also upgrades kube-proxy and the other bootstrap manifests and checks for removed APIs; this controller does neither.
The controller manager and scheduler report no version, so their step is verified by the health gate and the configuration alone.
A set that holds only some of a cluster's control planes cannot order the others.
tuppr's `KubernetesUpgrade` and `Controller` must not be used on the same cluster; entry 19's hold still stops the rollout while one runs.

**Reconciliation with entries 26, 27, 29 and 30.**
Entries 26 and 27, the Talos step and support-matrix checks, and this entry's checks run in one order in `Preflight`, so a node pauses for one reason at a time and never for two that contradict each other.
After the Talos and Kubernetes downgrade checks, a rollout that upgrades both Talos and Kubernetes pauses with `KubernetesWithTalosUpgrade` before either version is checked against the support matrix, since the matrix is to be checked for the separate revisions.
A Talos upgrade is then checked for its installer digest, its step and the Kubernetes versions, entries 25 to 27.
Without a Talos upgrade, a Kubernetes step that skips a minor release pauses with `KubernetesVersionSkip` before the support matrix is consulted with `UnsupportedKubernetesVersion`, the same step-before-matrix order a Talos upgrade follows.
A node that is `Held`, entry 29, or in `Maintenance`, entry 30, takes no part in planning the steps and is not sent back to `Pending` when a step starts.
A control plane in maintenance mode runs no API server, so the check before a step moves a controller manager, scheduler or kubelet skips it, as it skips a control plane not yet installed.
A held control plane is not skipped by that check: while it runs an older API server, the steps after `APIServer` wait until the hold is removed.

**Amendment: why the controller does not call `talosctl upgrade-k8s`.**
The Talos API has no call that upgrades Kubernetes.
`talosctl upgrade-k8s` is client code, `Upgrade` in `github.com/siderolabs/talos/pkg/cluster/kubernetes`, that drives ordinary Talos and Kubernetes API calls.
It checks version compatibility and removed items, can pre-pull the new images, and for the API server, then the controller manager, then the scheduler, patches each control plane's running configuration with `ApplyConfiguration` in `NO_REBOOT` mode and waits for the static pod.
It then updates kube-proxy and the kubelets, and syncs the bootstrap manifests with server-side apply.
The controller orders the components the same way but does not call that code, for three reasons.
It patches whatever configuration each node runs, so the result differs from Git, which the controller would then report as drift or revert.
It runs as one blocking call, without the approval, gates, budget, lease, holds, pause and resume, and status that a rollout has.
And it lives in the main `github.com/siderolabs/talos` module, a much larger dependency than `pkg/machinery`.
What the controller adds is the intermediate configuration built from Git and the skew guard; the order is the smaller part.

Three parts of `upgrade-k8s` are worth reusing rather than writing again, and [plan.md][plan] section 17 tracks them:
the removed-items check, `NewChecks` in `github.com/siderolabs/go-kubernetes/kubernetes/upgrade`, a separate small module, which looks for API resources in use and for feature gates, admission plugins and flags that the target version removes, run in preflight before the approval;
pulling the new images on every node before the `APIServer` step, with the `ImageService.Pull` the Talos upgrade already uses;
and the bootstrap manifests, where Talos's `PerformManifestsSync` is one option and a GitOps tool applying them from Git is another.

## 32. An approval applies to one run, and the nodes record its use

**Context.**
An approval names a rollout digest, entry 5.
A rollout that completes and later becomes due again with the same digest, as after drift or a node rebuilt from an older configuration, matched the approval still in Git and rebooted the nodes again without anyone deciding so.
The record that an approval was used cannot live only in the `MachineConfigSet` status either.
When the etcd of the cluster the controller runs in is restored to a snapshot taken before the approval was used, the status forgets the use, the approval is still in Git, and a restarted controller would start the run again.
On the Management Cluster that manages itself, the target cluster's Kubernetes API is backed by that same etcd, so it is no better a place.

**Decision.**
`spec.rollout.approvedReboot` takes an optional `id` beside the digest, and the break-glass annotation takes `<digest>/<id>`.
An approval is the pair, and it applies to one run of its rollout.

Right before the first step an approval admits on a node, once every other gate has passed, `Decide` claims the approval for the run in `status.rollout.approval`: the digest, the ID and a run identifier taken from the time of the claim.
The run is named at the claim, not at the rollout's start, so a status restored from after the start but before the use does not match a record written later.
Before the controller runs any action that needs the approval on a node, it writes the claim to that node's META partition, key `0x0e`, the third key Talos reserves for users, and it stops when the write fails.
Those actions are the cordon, the drain steps, the staged apply, the Talos upgrade and the reboot, and the try and commit of a Kubernetes upgrade step.
An action that needs the approval and finds no claim in status is refused.
The first write also goes, best effort, to every other node that answers, so the record outlives the loss of some of them.

While an approval names the digest the nodes are compared with, the controller reads the key on every node and passes the records to `Decide`.
An approval that a node records as used by a run other than the claim in status is not an approval: the node waits in `AwaitingApproval`, and `ApprovalRequired` has the reason `ApprovalUsed` and names the run and the node.
An approval with a new ID approves the run.

The value is a header line and at most eight records, newest first, one per line: the digest, the run and the ID.
A value without the header, or with a line the controller cannot parse, belongs to someone else.
The controller never overwrites it, and the node pauses with the reason `ApprovalRecordUnavailable`.

**Consequences.**
A completed rollout that becomes due again asks for a new approval, which closes the drift item of [plan.md][plan] section 17.
After an etcd restore to before the use, the records on the nodes still show the approval as used, and the restarted controller waits for a new one.
META is a partition on each node's disk, apart from etcd and from the `STATE` partition, and an upgrade or a reboot keeps it.
On the Management Cluster that manages itself this holds the same way: an etcd restore does not touch the META partitions of its control planes.
The record needs no new infrastructure, credential or RBAC: META is written over the Talos API with the `os:admin` credential the controller already holds.
An approval without an ID keeps working for the first run of a digest, so existing manifests need no change.
A resume continues the same run under its claim, without a new approval.

The residual risks:

- A restore to a snapshot taken after the claim brings back the claim, so that run continues under its approval.
  Only nodes that still differ are touched; a node the run finished is in sync and takes no part.
- The use is lost when every node that records it is reset with its META partition wiped, reinstalled, or replaced, or does not answer while the controller looks.
  After a rebuild of a cluster from scratch, remove the approvals from Git before the controller reconciles it.
- Anyone with `os:admin` can delete the key, and could reboot the nodes directly as well.
- Only the newest eight records stay, so an approval of a digest last used nine approvals ago is not recognised as used.
- On Talos in Docker there is no META partition, so a rollout there cannot use an approval; the end-to-end tests stop short of that path on Docker anyway.

Alternatives not taken:
an approval that names the rollout's start or the status generation, which a restored status carries too;
a record in the target cluster's Kubernetes API, which on the self-managed Management Cluster is the restored etcd;
a write-back to Git, which needs a write credential and a pipeline;
and an expiry time on the approval, which narrows the window but does not close it.

## 33. Action results stop or fail a node at once where the evidence allows

**Context.**
[plan.md][plan] section 17 recorded that a failed apply or stage action failed the node only at the health or reboot timeout.
Entries 12 and 15 had since fed most results into `Decide` through `status.nodes[].lastAction`: a rejection is `rejected`, any other error is retried up to three times, 15 seconds apart.
Two gaps remained.
A failure on the last attempt waited one more retry delay before the node failed.
A reboot whose call failed on both attempts, such as a failed etcd leadership forfeit, waited for the reboot timeout, 20 minutes by default, although the node showed after two minutes that it had not rebooted.
And a rejected dry run, latched as entry 12 describes, reported the reason `ConfigRejected` from the second decision on.

**Decision.**
The results feed `Decide` like this:

| Action | The node refuses it | Another error |
| :--- | :--- | :--- |
| Dry run | The node pauses with `DryRunRejected`, latched. | Retried up to three times, 15 seconds apart, then `Failed`. |
| Try, commit, staged apply | The node pauses with `ConfigRejected`, latched. | Retried the same way, while the observation shows the action has not taken effect. |
| Talos upgrade | An installer that exits non-zero fails the node at once, entry 23. | A broken stream is retried the same way. |
| Reboot | Talos has no refusal of its own here. | Re-issued once through the drain and its gates, entry 12. |

A failure on the last attempt fails the node at once, without the retry delay.
A reboot that failed on its last attempt fails the node as soon as the evidence a re-issue needs is there: Talos never acknowledged it, the node still runs the boot recorded before it and is healthy, and two minutes have passed.
A reboot whose error was never recorded still waits for the reboot timeout, since nothing says it did not land.
The latched pause of a rejected dry run keeps the reason `DryRunRejected`.

A rejection stops the node at once as a pause, not as `Failed`, because nothing changed on the node and the revision is what is wrong, so a newer revision may replace the rollout, entry 34.
Drain steps, cordons and uncordons are Kubernetes API calls, not node verdicts; they are retried every reconcile, and the drain timeout bounds them.

**Consequences.**
A node whose reboot fails twice fails in about two minutes instead of twenty.
The upgrade stream keeps the rules of entry 23: the installer's own failure is final, a broken stream is not.
Nothing that changes a node is issued more often than before.

## 34. A newer revision replaces a rollout paused by its own configuration

**Context.**
A rollout is pinned to its revision, and a newer revision waits until it ends, section 7 of [architecture.md][architecture].
Entry 22 recorded that a rollout paused with `KubernetesDowngrade` after an outside Kubernetes upgrade cannot take the revision that fixes Git, and entry 25 the same for `InstallerNotPinned`.
A rollout paused by a dry run the node rejected is in the same position: the fix is a new revision, and the new revision waits for the rollout it fixes.
The only way out was a resume, which retries the same bytes.

**Decision.**
While a rollout is paused, the controller loads the source's newer revision, if there is one, resolves it and passes its revision and digest to `Decide`.
A newer revision that cannot be fetched, loaded or resolved is left waiting; it never stops the paused rollout's reconcile.

`Decide` replaces the paused rollout with a newer revision of another digest when both hold:

- The pause is one the revision causes: `DryRunRejected`, `KubernetesDowngrade`, `TalosDowngrade`, `UnsupportedVersionStep`, `UnsupportedKubernetesVersion`, `KubernetesVersionSkip`, `KubernetesWithTalosUpgrade`, `InstallerNotPinned` or `IntermediateConfigFailed`.
  Each is raised in `Preflight`, before anything but a dry run or an installer pull reaches the node.
- No node is in the middle of a change.
  A node is, when its phase is past `Preflight` and short of a committed state, or it has a try in flight, a boot ID or reboot count recorded, a cordon the controller set, a Talos upgrade installed, a last action other than a dry run, or an installer pull or install still running in the operation runner, entry 35.
  `Pending`, `Preflight`, `AwaitingApproval`, `Paused`, `InSync`, `Completed`, `AwaitingNode`, `Held` and `Maintenance` qualify when none of those holds.

The replacement ends the rollout without completing it: `status.rollout` is cleared, the snapshot is unpinned, a lease the set holds is released, and paused nodes go back to `Pending`.
The event and the `Ready` condition have the reason `RolloutReplaced`.
The next reconcile starts a rollout of the newer revision from the source, like any other.
`lastAppliedRevision` does not move.

Pauses that do not qualify are those the cluster or the node causes and a person has to look at: `RebootDisabled`, `ControllerNode`, `SingleControlPlane`, `EtcdQuorum`, `InstallerPullFailed`, `ConfigRejected` from a try, commit or stage, `ApprovalRecordUnavailable`, and every `Failed` node.
`RebootDisabled` is left out because a node can pause with it in `Draining`, after a drain the status does not otherwise show when an operator had cordoned the node first.

**Consequences.**
The fix for a configuration the controller refuses is a new revision, as for any other change.
A rollout with a node mid-change still finishes or is resumed before a newer revision starts, and its message names the node and why.
A paused rollout costs one fetch and one resolution of the newer revision per reconcile.
A rollout waiting in `AwaitingApproval` is not replaced; a newer revision there still waits.

## 35. Installer pulls and installs run outside the reconcile

**Context.**
Entry 23 left the installer pull and the install inside the reconcile, for up to 10 and 15 minutes.
That held the set's reconcile, and with one worker every other set's too, and the disruption lease of 15 minutes could run out under a drained node while its install ran.
Status showed nothing of the call until it returned.

**Decision.**
A runner owned by the manager runs the pull and the install, at most one per set, node and action.
Each runs under the intent `Decide` persisted for it: the issue time and attempt of `lastAction` for an install, and of `upgrade.pullIssuedAt` and `upgrade.pullAttempts` for a pull.
The reconcile persists status, hands the call to the runner and returns.
When the call returns, the runner queues a reconcile of the set, which writes the result into status before `Decide` reads it, and only against the intent the call ran for.
A result under an intent status does not show is kept, since the status may come from a cache that has not seen the intent yet, and the next call in that slot replaces it.
`Decide` gets the running calls as `InFlight`, and neither issues one again nor times it out while it is listed; the call's own timeout bounds it.
`status.nodes[].operation` shows the running call, when it started and the last progress Talos streamed: the bytes pulled, and the installer's progress lines with quoted spans removed, as entry 12 does for errors.
The runner needs leader election like the reconciler, so the manager stops it with the reconcilers, and stopping it cancels every call and waits for each to return.
On the loss of leadership the manager stops at once and the process exits, which ends the calls as well.
The old leader gives up when it cannot renew the election lease within the renew deadline, 10 seconds by default, and another replica can take that lease only once it expires, 15 seconds after the last renewal, so the old leader's calls end before the new leader starts any.
A deleted set's calls are cancelled.
The drain and the wait for a reboot stay in the reconcile: each drain step is one round of evictions, and the wait is an observation, so neither holds a reconcile.

**Consequences.**
Reconciles return within seconds during an upgrade, and the other sets on the controller go on.
A restart or a change of leader loses the running call and its result; the new controller sees an unacknowledged intent and repeats the call, which is safe for a pull and for an install into the inactive slot, entry 23.
An install runs on a node in `Upgrading`, so entry 38 holds the rollout first, and the install is repeated after the resume.
The reboot keeps the re-issue rules of entry 12 and never runs in the runner.
Pulls for several nodes now run at the same time instead of one after another.

## 36. The lease is renewed while an install runs, and an interrupted install is repeated

**Context.**
With the calls out of the reconcile, the reconcile still renews the disruption lease, but a reconcile that keeps failing, for example on an unreachable Kubernetes API, renews nothing while the install runs on a drained node.
The install timeout counted from the start of `Upgrading`, so an install that ran past the reboot timeout and was then interrupted by a restart failed the node instead of being repeated.
Talos refuses an install while another one runs, and an install from before a restart may still run on the node.

**Decision.**
Each call in the runner renews the set's disruption lease every third of the lease duration while it runs.
The heartbeat only renews a lease the set holds; it never takes one.
Renewals in one process are serialised, so a heartbeat and a reconcile do not fail each other's update.
The reboot timeout of `Upgrading` fails the node only while no attempt can be made, when the node does not answer or the retry delay has not passed; otherwise an unacknowledged install is issued again, at most three times.
An install that Talos refuses because another one is in progress waits and asks again within its own timeout, instead of spending an attempt.

**Consequences.**
No other set can take the lease while a pull or an install runs, however long it takes within the call timeouts.
A node whose install keeps being interrupted fails after three attempts, as one with transport failures does.
That Talos keeps installing after the client that started the install disconnects is not verified; if it does not, the repeated install runs from the start.

## 37. The leader hands over the node it runs on to a second replica

**Context.**
The controller never drains or reboots the node it runs on, so a rollout of the cluster it runs in used to pause at that node until an operator moved the controller.
A Talos upgrade of the management cluster reaches every node, so that pause came every time.
Leader election alone does not let a replica give the work to another one: a controller-runtime manager that loses leadership stops, and a process restarted during an outage looks the same to a successor as one that handed over cleanly.

**Decision.**
The Deployment runs two replicas, on different nodes, with a PodDisruptionBudget of `minAvailable: 1`.
Every replica, leading or not, keeps a presence Lease of its own renewed in the controller's namespace, `talos-replica-<pod>`, holding the process identity and the node it runs on.
The identity is the pod name and a random suffix generated at process start, so a restarted container has a new one.

When the rollout reaches the node the leader runs on, and every other reboot gate passes, the leader records a handover in `status.rollout.handover` and gives up leadership.
The record names the rollout digest, the node, the leader's identity, the identities of the replicas whose presence Lease was live on another node, when it was recorded, and a deadline three leader-election lease durations later.
The status is persisted before the leader cancels its manager, which releases the leader-election Lease; the process then exits and its container restarts as a standby with a new identity.
The node stays in `Preflight`: nothing has been done to it.

The replica that takes leadership finds the record before any node moves and continues only when both hold:

- its own identity is one of the successors the record names, which proves its process was already running when the record was written;
- it took leadership before the deadline.

It then records itself in `acceptedBy`, runs the node's gates again, and drains, stages and reboots the node once.
The record is cleared when that node completes.
In any other case it cannot tell a clean handover from one an outage interrupted and outlived, so it holds the rollout in `status.rollout.hold` with the reason `HandoverUnverified`, and touches no node until a resume.

The proof is the identity rather than a comparison of the successor's start time with the record's timestamp: the two times come from different nodes' clocks, and an identity that was live when the record was written cannot belong to a process started later.
Only the deadline compares two clocks, the leader's and the successor's, and its three lease durations, 45 seconds with the defaults, are far wider than the clock skew of synchronised nodes.

The node pauses with `ControllerNode` before the drain when no other replica runs on another node, and continues once one does.
The leader also waits while another `MachineConfigSet` has a node in a disruptive phase, `Draining` through `Recovering`, so its successor never inherits a disruptive step it did not see start.
It waits as well while it runs an installer pull or an install for any set, entry 35, since giving up leadership ends the process and cancels the call.
The only control plane of the cluster the controller runs on is still never rebooted: the `SingleControlPlane` and `EtcdQuorum` pauses come before the handover.

**Consequences.**
A Talos upgrade of the cluster the controller runs on needs no operator at the controller's own node, as long as two nodes can run a replica.
The pod anti-affinity is required rather than preferred, so a cluster with one schedulable node runs one replica, and the rollout pauses at that node as before.
The Deployment's rolling update replaces one replica at a time without a surge pod, since a surge pod has no node to go to.
A successor that loses the race to the leader's restarted container holds the rollout rather than continuing it; the restart backoff makes that rare.
Leader election runs with controller-runtime's default timings, now written out in the binary: a 15-second lease, a 10-second renew deadline and a 2-second retry period.

**Amendment: a restarted leader waits out its own handover.**
The consequence above, that the restart backoff makes it rare for the leader's restarted container to win the election, was wrong.
A container that exits after its first handover restarts within a second, without backoff, and the released lease goes to whichever process asks first; the successor asks only once per retry period.
In the first end-to-end run under QEMU the restarted process won, held the rollout with `HandoverUnverified`, and the successor never ran.

Before the process joins the leader election, it lists the `MachineConfigSet`s and waits while one of them has a handover that is open and was recorded by an earlier process of its own pod.
A handover is open while its digest is the rollout's, nobody has accepted it, and its deadline has not passed.
The pod is the identity up to its last underscore; pod names cannot contain one.
The wait ends early once a successor the record names holds the leader-election Lease.
After the deadline the process campaigns as before, and whichever replica wins applies the rules above unchanged: a replica the record does not name holds the rollout.
An error listing the sets or reading the Lease ends the wait, since campaigning at once is the earlier behaviour and its worst case is that hold.

The alternatives were to step down and exit again from the reconciler of a restarted process that won, or to step down without exiting.
The first sends the container through another restart and lets the leader's pod and the successor race again.
The second needs a manager that can campaign again after it released the Lease, which controller-runtime does not offer.
Waiting before the election needs no change to the rollout rules, and the restarted process compares the deadline against the clock of the node that wrote it.
The wait lasts at most three lease durations, 45 seconds, which ends before the liveness probe fails a third time; the health endpoints are not served meanwhile.

## 38. A new leader holds a rollout it finds mid-disruption

**Context.**
Status is persisted before every action, and decision 12 recovers an interrupted action from observation.
That is enough when a process crashes, but not when the management cluster's Kubernetes API is down: the controller cannot record a pause there, loses leadership after its renew deadline, and a replica that starts when the API returns finds the rollout still active and its approval still valid.
It cannot tell whether the previous leader stopped in an orderly way or was cut off in the middle of something an operator should look at.

**Decision.**
A process decides each `MachineConfigSet` as adopting until one of its decisions settles the set; the reconciler keeps that in memory only, so every new process, and so every new leader, starts adopting.
Only a leader reconciles, and a controller-runtime manager that loses leadership stops, so the first decision of a process is the first decision since it took leadership.

An adopting decision of an active rollout with a node in a disruptive phase, `Draining`, `Staging`, `Upgrading`, `Rebooting` or `Recovering`, holds the rollout in `status.rollout.hold` with the reason `TakeoverUnverified` and sends nothing, unless the process verifies one of two cases:

- the previous leader handed over to it, decision 37, and it accepted the handover in this decision;
- the node is the only control plane of a cluster the controller reaches from outside, decision 39, in `Rebooting` or `Recovering`, and it runs a new boot with the desired configuration in both slots and the desired Talos version. While it has not come back and its phase timeout has not passed, the process waits, still adopting, and sends nothing; a node back with anything else, or not back in time, holds.

A hold ends only with a resume, which also settles adopting.
A resume gives every node in progress its full phase timeout again, since the hold may have outlasted it.
A rollout without a node in a disruptive phase is settled at once: a live change in progress recovers through decision 12, since a try reverts by itself.
A rollout that is held, or waits in `DiffOnly`, is not settled by being seen, so a later decision still checks it.

**Consequences.**
Every restart of the controller during a drain or a reboot needs an operator, including a rolling update of the controller's Deployment and a node failure under the leader.
Upgrade the controller between rollouts.
A handover moves the work without a hold, because the leader waits until no other set is mid-disruption before it hands over.
The rule does not depend on the management cluster's API being down: the controller cannot observe that from a new process, so it treats every takeover mid-disruption alike.

## 39. An outage of a cluster's Kubernetes API during a rollout holds it

**Context.**
A rollout reads the target cluster's Kubernetes API for node readiness, the budget, health checks, drains and the control-plane check.
While the API is down every gate fails closed, so no new disruption starts, but a node already being drained, rebooted or verified is in the middle of something the controller can no longer see.
The design asks for the rollout to stay paused when the API returns, except for the outage it causes itself when it reboots the only control plane of a cluster.
Until now the controller never rebooted a single control plane at all, although the safety rule only forbids that for the cluster it runs in.

**Decision.**
The controller reports the target cluster's Kubernetes API as down when the client cannot be built, or when listing nodes fails without an answer or with a server error of status 500 or above.
A refusal, such as Forbidden, is an answer.

When the API is down while a node is in progress, `Applying`, `Committing`, `Draining`, `Staging`, `Upgrading`, `Rebooting`, `Recovering` or `Verifying`, the rollout records the time in `status.rollout.kubernetesAPIUnavailableSince`.
Once that is 30 seconds ago, whether the API is still down or answers again, the rollout is held in `status.rollout.hold` with the reason `KubernetesAPIOutage`, and nothing more is sent until a resume.
An outage shorter than 30 seconds is forgotten; it covers a virtual IP moving to another control plane when the one holding it reboots.

The only control plane of a cluster the controller reaches through a kubeconfig may now be rebooted, with the rollout's approval like any reboot.
Decision 11's quorum without the member does not exist with one member; the member has to be healthy, and the approval covers the outage.
While that node is `Rebooting` or `Recovering`, an outage of the cluster's API is expected and not recorded.
Those phases fail the node at their own timeouts, so the outage is bounded by them, and `Recovering` and `Verifying` only pass the node once it runs the desired configuration and its API server serves.
The only control plane of the cluster the controller runs in is never rebooted, as before.

**Consequences.**
A cluster with one control plane can take a Talos upgrade from the controller without an operator at that node.
A short blip of the API during a drain no longer needs an operator; a longer one always does, even when it ends on its own.
The grace period is a constant; a site whose API endpoint takes longer to fail over gets holds it does not need, and a configurable period is a later change.
An outage of the management cluster's own API cannot be recorded by the controller; decision 38 covers it.

## 40. Disruptive node operations start only inside the upgrade window

**Context.**
An approval says that a rollout may disrupt the cluster, not when.
Operators of a cluster that serves workloads need disruption at agreed times, and the approval may be merged hours before such a time.
tuppr has maintenance windows for its upgrades, entry 20.

**Decision.**
`spec.rollout.window` is the upgrade window, in the `MachineConfigSet` manifest, so it is read from Git and reviewed like the approval.
It holds weekly recurring windows, each a set of days, a wall-clock start as `HH:MM` and a duration, read in one IANA time zone, UTC by default; absolute ranges with a start and an end; or both.
The window is open while any entry is open, and entries that overlap or touch count as one.
There is no cron expression: a weekly table and fixed ranges cover agreed change slots and one-off changes, need no parser, and validate with schema rules alone.

The rules of the clock:

- A recurring window belongs to the day it opens, in its time zone, so one that crosses midnight is written once.
- Its duration is elapsed time, at most seven days, so a window across a clock change is as long as written and ends at a different wall-clock time.
- A start the clocks skip forward over is read with the offset before the change, so `02:30` on a day that skips from 02:00 to 03:00 starts at `03:30`. A start that occurs twice, when clocks go back, is its first occurrence. `time.Date` leaves both choices open, so the controller makes them itself.
- The controller looks 14 days ahead for recurring windows; ranges are taken as they are.
- The time zone database is embedded in the binary, so a zone name does not depend on the image.
- Loading the time zone happens in the reconciler, and `Decide` gets the compiled window; it stays pure.

The window limits the start of a node operation that disrupts the cluster:

| Operation | Needs the window open for |
| :--- | :--- |
| Drain, stage, reboot, recovery and verification | `drain.timeout` + `rebootTimeout` + three times `healthChecks.timeout` |
| Drain, Talos install, reboot and recovery | `drain.timeout` + twice `rebootTimeout` + `healthChecks.timeout` |
| One Kubernetes upgrade step on a node, entry 31 | the try timeout, which bounds the try, the verification and the commit |

These are the timeouts the controller enforces on each phase, so an operation that started inside the window either finishes inside it or fails there.
The check runs in `Preflight` after the dry run, the installer pull, the approval and the pauses that need a person, so all of those show before the window opens, and before the disruption lease is taken, so a node that waits holds nothing.
It also runs before the approval is claimed for the run, entry 32, and before the leader hands the node it runs on over, entry 37: a run is named when its first step starts, and no process gives up leadership only to wait for the window.
A node that waits stays in `Preflight` with a message that names when it can start, and is decided again at that time or within five minutes.
No window ahead long enough pauses the node with `UpgradeWindowTooShort`, and a window the controller cannot read pauses it with `InvalidUpgradeWindow`; both lift once the window is fixed.
`status.window` reports whether the window is open, when it closes, when it next opens, and why it cannot be read.

Live changes are not limited.
A try reverts on its own, drains nothing and restarts at most a service, it is health-gated like every change, and limiting it would also hold back the correction of drift.
A Kubernetes step is a live apply too, but it upgrades a component that every client of the cluster depends on, under the rollout's approval, so it is limited like a reboot.

No window means always open, as before.

**Consequences.**
With the default timeouts, a drain and reboot needs 80 minutes of window, so a node starts no later than 80 minutes before the window closes; shorter timeouts let more nodes start in one window.
A rollout across several windows keeps its snapshot and its approval, and continues where it stopped.
The window is not part of the rollout digest, so a change to it needs no new approval.

## 41. At the window's cutoff a drained node returns to service unless its next boot has changed

**Context.**
The check of entry 40 runs before the drain, but a drain can outlast its estimate while it waits for a gate, or the window can be changed while a node drains.
Once the drain is over, the next step changes what the node boots: the stage persists the new configuration, and the install writes the new Talos release to the inactive boot slot.

**Decision.**
In `Draining`, before the stage or the install, the controller checks that the window stays open for the rest of the operation: `rebootTimeout` + three times `healthChecks.timeout` for a reboot, twice `rebootTimeout` + `healthChecks.timeout` for a Talos upgrade.
When it does not, the drain stops, the node goes back to `Preflight`, and the controller uncordons it if it cordoned it, with the event `UpgradeWindowClosed`.
Nothing on the node changed, so it serves again, and it waits for the next window like any other node; its uncordon is retried while it waits, and its dry run is repeated before it drains again.

A node whose next boot has changed finishes: one whose stage landed, as the persisted configuration shows, one whose install was acknowledged, or one whose reboot was issued in this pass.
It goes on to its reboot, recovery and verification whatever the time, and is uncordoned on completion as before.
A drain repeated because the node was uncordoned after its stage is therefore not stopped.
Leaving such a node cordoned, or uncordoned with a staged configuration that the next unplanned reboot would apply, is worse than finishing late.

A node that fails, or does not come back, stays `Failed` and cordoned for an operator, whether the window is open or not.
A resume returns it to `Pending`, from where it waits for the window.

**Consequences.**
A window never closes on a node in the middle of a change it can still undo; one past the point of no return finishes outside the window.
A late finish is bounded by the timeouts, the same sum entry 40 uses.
A drain that the window stopped is repeated in full in the next window, so pods may move twice.

## 42. Metrics read the decided status, and events stay Kubernetes events

**Context.**
[plan.md][plan] Phase 7 asks for metrics and events, so a controller that runs unattended tells its operators when a rollout needs them.
Section 17 asked for rollout progress and pauses through events and the Flux notification controller.
`Decide` already raised an event for each pause, approval wait, node failure and completed rollout; a stall the reconciler finds before it calls `Decide`, such as a missing snapshot, raised none.

**Decision.**
The per-set metrics are gauges that the reconciler sets once per reconcile from the status it computed, after the decision and whichever way the reconcile ends.
They read status only: `Decide` stays pure and knows nothing of metrics, and no metric holds state the status does not.
Action counts and durations are recorded around the execution of each action, and Talos API calls through a wrapper of the Talos client.
Every label has a bounded set of values: phases come from the API's lists, a stall reason outside the documented list is reported as `Other`, and the only node label is on the disrupted-node gauge of decision 43.
The set and cluster labels are `set_namespace`, `set` and `talos_cluster`, so they do not clash with the `namespace` and `cluster` labels scrape configurations add.

A reconcile that stalls before `Decide` now raises a warning event with the stall's reason, once per stall.
A source that is not ready raises none, since it is usually transient; its condition and an alert report it.

The controller does not post its events to the Flux notification-controller.
Its `Alert` takes event sources of the Flux kinds only, and it receives events from Flux controllers over its own HTTP receiver rather than from the API server.
Posting to that receiver would need the controller to know the receiver's address and to send a Flux kind it is not.
Alerts on the metrics through Alertmanager are the supported route, and an event exporter is the route for the events themselves.

**Consequences.**
Only the leader reports per-set metrics; the alert expressions aggregate with `max by` over the replicas.
A controller restart leaves the gauges absent until the new leader's first reconcile, so the alerts with a long `for` smooth the metric with `max_over_time`.
A pause reason added later appears as `Other` until it is added to the list in `internal/controller/metrics.go` and [metrics.md][metrics]; a test checks the reasons that exist today.

## 43. Node alerts are inhibited by a metric, not silenced by the controller

**Context.**
tuppr holds Alertmanager silences while it upgrades a node, and [plan.md][plan] section 17 asked whether this controller should do the same during a disruptive rollout.
A drain, a reboot or an upgrade takes a node out of service on purpose, and node-down and unschedulable alerts for it say nothing new.
Creating silences needs the Alertmanager API: a network path from the management cluster to every Alertmanager that receives the clusters' alerts, a credential for it, and code that creates, extends and expires silences across controller restarts.

**Decision.**
The controller creates no silences.
It exports `talos_machineconfig_node_disrupted{talos_cluster, node}`, 1 while it has a node in `Draining`, `Staging`, `Upgrading`, `Rebooting` or `Recovering`, or in `Verifying` after a reboot it issued.
The shipped rules turn it into the alert `TalosMachineConfigNodeDisrupted` with `severity: none`, the source of an Alertmanager inhibit rule, and an alert expression may also exclude the nodes with `unless on (node)`.
A `Failed` or `Paused` node is not counted, even while it stays cordoned, so a node that does not come back still alerts.

**Consequences.**
No new credential, network path or write to a system outside the management cluster.
The inhibition follows the node's phase in status, so it ends when the node completes or fails, and a controller that dies mid-reboot stops inhibiting once its metrics go stale instead of leaving a silence behind.
Operators add the inhibit rule to their Alertmanager configuration, and the target alerts need the node name in a label the rule can match; [metrics.md][metrics] section 6 shows the rule.
A node the controller is not disrupting but that goes down at the same time is not inhibited.

## 45. The controller composes a cluster's patches when Git holds them instead of composed files

**Context.**
The layout held one composed, tokenized `machineconfig.yaml` per node, so a step between the renderer and the controller had to run `compose` and commit its output.
A renderer that already writes each node's patches in apply order, with a `node.yaml`, then needs a pipeline step of its own, owned by whoever runs that pipeline, before any configuration reaches a node.
Composing needs no secret, is deterministic, and uses the same `pkg/machineconfig` code the controller already imports.

**Decision.**
A cluster's directory may hold the patch layout: a `cluster.yaml` with the cluster name, endpoint, Talos version contract and Kubernetes version, and per node a `node.yaml` and its patch files.
When `cluster.yaml` is present, `LoadDir` composes each node from the placeholder bundle and tokenizes it, as `compose` does, and the controller goes on exactly as for the composed layout.
The two layouts do not mix: a node directory with both patches and `machineconfig.yaml` is refused.
`compose` and `LoadDir` share `ReadPatches` and `ComposeNode`, so the two cannot compose differently.
This replaces the rule in [plan.md][plan] section 1.1 that the controller never composes.

**Consequences.**
Git holds what was reviewed, the patches, and the controller's `DiffOnly` status shows what they change per node and path.
The composed result depends on the controller's Talos machinery library as well as on Git, so a controller release can change a node's desired configuration without a commit.
The version contract in `cluster.yaml` keeps generation defaults fixed within a Talos minor version, the snapshot pins what a rollout composed, and every resulting change goes through the classifier and its gates like any other.
A patch that does not compose or validate stalls the set with `InvalidConfiguration`, as an invalid `machineconfig.yaml` does.

## 46. A trusted roots change that keeps the certificates has no effect

**Context.**
`TrustedRootsConfig` is `Reboot`, because processes that loaded the CA bundle keep the old roots until they restart.
Renaming the documents, or splitting and merging them, changes the configuration but not the bundle: `secrets/trusted_roots.go` in Talos concatenates the certificates of every `TrustedRootsConfig` document into one file.
Such a rename then asked for a reboot of every node, although a Talos dry run in `no-reboot` mode applies it without one.

**Decision.**
When the certificates across all `TrustedRootsConfig` documents are the same on both sides, compared as a sorted list of decoded PEM blocks, every `TrustedRootsConfig` change is `Ignored`.
A certificate added, removed or replaced keeps every `TrustedRootsConfig` change at `Reboot`.
See [reboot-classification.md][reboot-classification] section 4.

**Consequences.**
A rename rolls out with the rest of the configuration on the live path, or alone, without approval.
Order and grouping of certificates are not compared: they do not change which roots a node trusts.
Content that is not PEM is compared as trimmed text, so it never makes two different sets look equal.

## 47. A service that finished counts as healthy

**Context.**
Talos health in the controller required every service to be `Running`, with a passing or no health check.
A run-once service, such as a system extension that prepares storage at boot and exits, stays in state `Finished` after a successful run.
Every node with such a service was then never healthy, so a live change could not pass verification: the try ran until its commit window closed, and the node reverted on its own and failed.

**Decision.**
A service in state `Finished` counts as healthy.
A service that is `Running` counts as healthy unless its health check reports unhealthy, as before.
Every other state, including `Failed`, `Waiting`, `Preparing` and `Skipped`, counts as unhealthy.

**Consequences.**
Nodes with run-once extension services can take live changes.
A run-once service that failed still blocks verification, because Talos reports it as `Failed`.
A long-running service that exits cleanly is not caught by this check, but Talos restarts a service whose restart policy asks for it, and that service is then not `Finished`.

## 48. A TalosCluster says explicitly that its nodes run no Kubernetes

**Context.**
Talos can run containers on nodes without the kubelet and etcd.
The controller took a missing kubeconfig to mean the cluster it runs in, and every rollout waited for a ready Node, a drain and etcd members, so it could not manage such nodes.

**Decision.**
`spec.kubernetes` on `TalosCluster` is `Enabled`, the default, or `None`.
With `None`, `Decide` skips the cordon, the drain, and the Node, API server and etcd checks, and the disruption budget counts the nodes of the set whose Talos health is not good.
The controller does not infer the mode from the node: an unreadable service list must never be taken for a node that is safe to reboot undrained.
It checks the declaration instead, and holds every new change while a node lists a kubelet or etcd service, while its services cannot be read, or while its configuration names a Kubernetes image.
The approval, the dry run, the try and commit, the window and the lease are unchanged.

**Consequences.**
The safety rule that a node is drained before a reboot holds for every node that has pods.
A reboot of a standalone node interrupts its containers.
CEL health checks read Kubernetes objects, so with `None` a set that has them never passes them.
See [standalone.md][standalone].

## 49. Container state is part of Talos health, and ContainerConfig is live

**Context.**
`ContainerConfig` was classified `Reboot` because it had not been traced.
Talos v1.14.8 and v1.15.0-rc.0 both reconcile it on a running node.
A live change is committed once the node is healthy, and Talos health did not look at containers.
Talos keeps the old container running while it pulls a changed image, so its state alone looks healthy even when the new image does not exist.

**Decision.**
`ContainerConfig` and `InlineDataVolumeConfig` are `Live`.
Talos health also requires every declared container to be healthy with its current image pulled, on every cluster.
On Talos 1.14, which has no `ContainerStatus` resource, the newest instance must be running.

**Consequences.**
A container change that does not come up is not committed, and the node reverts it.
A container that is already broken blocks other changes to its node until it is fixed, as a broken service does.
On Talos 1.14 a container that runs once and exits counts as unhealthy, because Talos 1.14 restarts it.

## 50. A pre-release suffix is part of a Talos version

**Context.**
The version of an installer image was the leading vX.Y.Z of its tag, while a node on a pre-release reports `v1.15.0-rc.0`.
An upgrade to a pre-release therefore booted the right version and was then reported as a fallback.

**Decision.**
An `-alpha.N`, `-beta.N` or `-rc.N` suffix is kept, and a pre-release orders before its release.
Any other suffix is still dropped as a site build suffix.
Kubernetes versions are read as before, without a suffix.

**Consequences.**
`machineconfig.TalosVersion` returns the suffix for a pre-release image, which other importers of the package see too.

## 51. Container state is read without its Go types

**Context.**
Talos runs containers without Kubernetes from 1.14, and officially from 1.15.
The container resources differ between the two: 1.15 adds `ContainerStatus` and changes the types of others.
The controller has to manage nodes of both, and moving its library to a release candidate for one type would tie every cluster to that release candidate.

**Decision.**
The Talos library stays on 1.14.
The container resources are listed without decoding them into Go types, and the few fields the health check needs are read from their YAML.
`ContainerStatus` is used when the node has it.
The source also builds with the library of 1.15, so moving to it is a change of `go.mod` alone.

**Consequences.**
A renamed field in a later Talos release is not caught by the compiler.
The container then reads as unhealthy, which stops a rollout rather than letting it through.

## 52. The oneshot command runs the reconciler over a state file

**Context.**
A site with standalone Talos nodes may have no Kubernetes cluster to run the controller in.
A second implementation of the rollout for such sites would drift from the first in the code that can reboot a node.

**Decision.**
`oneshot` runs `MachineConfigSetReconciler` itself, unchanged.
The reconciler reaches Kubernetes only through `client.Client`, so the command gives it one that keeps the objects in a map and writes the set, its snapshot and its lease to a local file.
A status write is still on disk before the action it announces.
Secrets are read from files into memory and are never written to the state file.
The store implements the calls the reconciler makes and refuses any other.
`apply` repeats the reconcile until every node is in sync or the rollout needs an operator, because a live change is tried, watched and committed in separate reconciles.

**Consequences.**
Every safety rule holds as in the controller, including the hold after a takeover: each run is a new process, so a run that starts while a node is going down holds the rollout until `--resume`, unless the node is the only control plane and comes back at its target.
A new client call in the reconciler has to be added to the store, and its tests fail until it is.
The command does not watch: drift is found when it runs.

[architecture]: architecture.md
[contain]: contain.md
[metrics]: metrics.md
[plan]: plan.md
[skew]: https://kubernetes.io/releases/version-skew-policy/
[reboot-classification]: reboot-classification.md
[security]: security.md
[standalone]: standalone.md
