# The Contain deployment

[Netic][netic] develops this controller and uses it in Contain, its Kubernetes platform.
This page describes that deployment as one example of a real installation.
Nothing in the controller depends on Contain.

## 1. Clusters

A Contain site runs its own infrastructure on bare metal.
A management cluster runs the controller, and the controller manages that cluster's nodes and those of several hypervisor clusters, which run tenant virtual machines with KubeVirt.
All of them run Talos Linux.

On a hypervisor cluster, draining a node live-migrates its virtual machines, so each `MachineConfigSet` there sets `drain.timeout` long enough for migration.

## 2. Configuration in Git

Contain renders each site's Talos patches from its platform definitions and composes them into the layout [contract.md][contract] describes, with the `compose` command in a pipeline that runs on every branch.
A person reviews the generated change, and Flux delivers it to the controller once it is merged.

A reboot approval is a commit too, reviewed like any other change.
Contain renders the `MachineConfigSet` from the cluster's values, so the approval is the cluster value `clusterType.talosConfig.approvedReboot` in the cluster's local values, with `digest` and `id`, which the rendering writes into `spec.rollout.approvedReboot`.
`approval --format conductor-patch` prints it as the one-operation JSON Patch that `conductor patch clusters`, Contain's tool for cluster values, applies: an `add` at `/clusters/<cluster>/spec/values/local/clusterType/talosConfig/approvedReboot`.
An `add` needs its parent to exist, so the patch applies only where `clusterType.talosConfig` is already in the cluster's local values; the cluster type guarantees it, and the command does not create it.
`<cluster>` is the set's `spec.clusterRef.name` unless `--cluster` names another.
Contain does not allow automated remediation that reboots infrastructure, which is why the controller has no automatic reboot policy.

## 3. Upgrades

Contain upgrades Talos with the controller, under `spec.rollout.talosUpgrade: Controller`, as [decisions.md][decisions] entry 24 describes.
The Talos version is one input in Git, which the rendering step writes into the installer image of the composed configuration.
A new version reaches one cluster at a time: the management cluster first, then each hypervisor cluster.
Each step is a reviewed pull request, and the upgrade waits for an approval of its digest like any reboot.

Contain upgrades Kubernetes with the controller as well, under `spec.rollout.kubernetesUpgrade: Controller`, as entry 31 describes.
A new Kubernetes version follows the same path as a Talos version: one input in Git, one cluster at a time, and an approval of the rollout digest before the API servers move.

Contain runs no other upgrade tool, so it uses neither `External` policy.
Earlier, Contain upgraded Talos with [tuppr][tuppr], as entry 20 describes; Contain no longer uses tuppr.

[contract]: contract.md
[decisions]: decisions.md
[netic]: https://www.netic.dk
[tuppr]: https://github.com/home-operations/tuppr
