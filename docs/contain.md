# The Contain deployment

[Netic][netic] develops this controller and uses it in Contain, its Kubernetes platform.
This page describes how Contain deploys it, as one example of a real installation.
Nothing in the controller depends on Contain, and the rest of the documentation describes the controller without it.

## 1. Clusters

A Contain site has one Management Cluster and up to six Hypervisor Clusters, grouped as a ZoneGroup.
All of them run Talos Linux.
The Hypervisor Clusters run tenant virtual machines with KubeVirt, and the Cluster API Talos bootstrap provider for tenant clusters.

The controller runs as one Deployment on the Management Cluster.
It manages the Management Cluster's own nodes, reached with the in-cluster client, and every Hypervisor Cluster, reached with a `kubeconfig-<cluster>` Secret.
Each cluster has one `TalosCluster` and one `MachineConfigSet` in `talos-system`.

Contain classifies the Management Cluster and the Hypervisor Clusters as Tier 0, its most privileged administrative tier.
The controller holds `os:admin` on all of them, so it is Tier 0 as well, runs only on the Management Cluster, and reads only the Git server that runs there.
Its cluster Secrets fall under the controls Contain applies to every other Tier 0 secret.

A Management Cluster may have a single control-plane node.
The controller then pauses before rebooting that node, as it does on any cluster it runs on, and an operator reboots it by hand.

On a Hypervisor Cluster a drain live-migrates the node's virtual machines, so its `MachineConfigSet` sizes `drain.timeout` for migration.

## 2. The reconciliation repository

Each site has a reconciliation repository on the Management Cluster's Git server.
It holds the site inputs, the rendered output for every cluster, and the `MachineConfigSet` manifests that Flux applies.
Flux reads only `main`.

The controller's configuration sits under `reconciliation/clusters/<cluster>/.generated/talos/<node>/`.
That directory is beside the rendered files in `.generated/files/`, outside the numbered stages that the generated Flux Kustomizations apply, so Flux ignores it.

The site already has a `GitRepository` named `rollout`, with a sparse checkout of one cluster's generated tree.
The controller cannot use it, so it has its own, `talos-machineconfig` in `flux-system`, with a sparse checkout of every cluster's `.generated/talos` directory.

A reboot approval is a commit to this repository that sets `spec.rollout.approvedReboot.digest` in the `MachineConfigSet` manifest.
It is reviewed and merged like any other change, which gives every reboot the audit trail Contain requires of a disruptive operation.
Contain's platform principles rule out autonomous remediation, which is why the controller has no automatic reboot policy.

## 3. Writing the configuration

Three tools take part.

- Conductor, Contain's rendering tool, renders each cluster type's Helm chart.
  The per-node Talos patches and `node.yaml` are chart output, written under `.generated/files/<cluster>/talos/<node>/`.
- bob, Contain's bootstrap tool, installs a site.
  It renders the reconciliation repository through Conductor, composes the configuration with the real secrets for the installation ISOs, and runs the composer from `pkg/machineconfig` with the placeholder bundle to write the Git copy.
  It also writes the `talosconfig-<cluster>` and `kubeconfig-<cluster>` Secrets on the Management Cluster.
  bob imports `pkg/machineconfig` by release tag.
- The enablement pipeline, a Tekton pipeline that runs on every branch of the reconciliation repository, runs `conductor enable` and then a composer task.
  The task runs `/compose` from the controller image for each cluster whose patches changed, and adds the result to the pipeline's generated commit.
  The `tekton/enablement` status is the merge gate into `main`.

### 3.1. Bootstrap

1. `bob build reconciliation-repo` renders the patches through Conductor.
1. `bob build cluster-config` composes with the real secrets for the ISOs, and with the placeholder bundle for the Git copy under `.generated/talos/`.
1. `bob gitops sync` pushes.

Both bob calls go through the shared package, and bob keeps no composition logic of its own.
Any step bob added outside the patches, such as its inline manifests patch, has to move into the composer or into a cluster type patch, or the next pipeline run would remove it.

### 3.2. Day 2

1. A branch changes a site input: `repository.yaml`, the topology, `bob.yaml`, the IP allocations, a `cluster.yaml`, or a distribution pin.
   The topology, `bob.yaml` and the allocations feed the template resolution of `repository.yaml`, so a change to any of them changes the rendered patches.
1. The pipeline resolves the templates, runs `conductor bootstrap` to rebuild every `cluster.yaml`, and runs `conductor enable` to render the patches.
1. The composer task writes the configurations.
1. The generated commit is pushed, the gate passes, and a human merges to `main`.
1. The controller sees the new artifact and rolls it out.

A `conductor install` on the `install` branch changes no configuration by itself.
A repeated run with unchanged inputs produces an identical tree, and the controller does nothing.

The pipeline can only run `conductor bootstrap` once the values bob injects before Conductor reads `repository.yaml`, and bob's topology resolution, are available inside it.
None of them is a secret: Talos version, Secure Boot flag, installer reference, public root certificates, registry mirrors and disks.

## 4. Upgrades

Contain upgrades Talos and Kubernetes with tuppr, [decisions.md][decisions] entry 20.
The Talos version is one input in the reconciliation repository.
Conductor writes it into the installer image of the composed configuration and into the `TalosUpgrade` alike, so the two cannot disagree.
The controller holds while tuppr upgrades a cluster, and applies the configuration composed for the new version once tuppr has taken a node there.

Contain's platform design gave version upgrades to tuppr before this controller existed.
If the controller takes over Kubernetes component upgrades, [plan.md][plan] section 17, that design changes with it.

## 5. Packaging

The controller reaches a site through a component repository that packages it for Contain's distributions, added to the Management Cluster distribution and pinned in `repository.yaml`.
That repository is internal to Netic.
It pins the controller image by version tag.

## 6. Open integration work

These questions belong to Contain's integration, not to the controller.

1. Who writes the `talos-secrets-<cluster>` Secret on the Management Cluster, and when: bob at pivot time, as it writes `talosconfig-<cluster>`, or OpenBao through External Secrets.
1. The Management Cluster's own Talos PKI exists only in the bootstrap handoff bundle today. Seeding it into the cluster it protects needs an explicit decision.
1. What `bob build reconciliation-repo` does to the `talos/` directories on a repeated build.
1. Who runs the template resolution and `conductor bootstrap` in the pipeline, section 3.2: a containerised subset of bob or a Conductor feature.
1. Whether bob's inline manifests patch becomes a cluster type patch or stays a composer step.
1. Whether the composer stays a Tekton task or becomes a Conductor engine. A task keeps Conductor free of Talos tooling.
1. bob should build its ISO configurations through compose with the placeholder bundle, tokenize and resolve, so they equal what the controller applies by construction.
1. Where the credentials of the `talos-machineconfig` `GitRepository` come from.
1. Confirm that every site's secrets bundle uses secretbox; the resolver cannot resolve one with an AES-CBC encryption secret.

[decisions]: decisions.md
[netic]: https://www.netic.dk
[plan]: plan.md
