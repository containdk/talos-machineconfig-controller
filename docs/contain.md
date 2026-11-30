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

A reboot approval is a commit too: it sets `spec.rollout.approvedReboot.digest` in the `MachineConfigSet` manifest and is reviewed like any other change.
Contain does not allow automated remediation that reboots infrastructure, which is why the controller has no automatic reboot policy.

## 3. Upgrades

Contain upgrades Talos with [tuppr][tuppr], as [decisions.md][decisions] entry 20 describes.
The Talos version is one input in Git, written into both the composed configuration and the `TalosUpgrade`, so the two cannot disagree.

[contract]: contract.md
[decisions]: decisions.md
[netic]: https://www.netic.dk
[tuppr]: https://github.com/home-operations/tuppr
