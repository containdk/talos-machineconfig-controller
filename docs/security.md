# Security

The controller holds `os:admin` credentials for every Talos cluster it manages, and the Talos PKI of each.
This document describes where it runs, which credentials it holds, what each is used for, and what it never exposes.

## 1. Tier 0 placement

The Management Cluster and the Hypervisor Clusters are Tier 0.
The controller administers them, so it is Tier 0 itself and runs only on the Management Cluster.

- It reads its desired state only from the Management Cluster's Forgejo, through a Flux `GitRepository` on that cluster.
- A `MachineConfigSet` may reference a source only in a namespace the controller is configured to trust.
  The Deployment sets `--allowed-source-namespaces=flux-system`.
  Any other namespace is refused.
- Every change it applies has merged to `main` through a reviewed pull request.

## 2. Credentials

All Secrets live in the controller's namespace, `talos-system`, beside the `TalosCluster` that references them.

| Secret | Key | Holds | Written by |
| :--- | :--- | :--- | :--- |
| `talosconfig-<cluster>` | `talosconfig` | mTLS client certificate and key for the cluster's Talos API | bob |
| `kubeconfig-<cluster>` | `kubeconfig` | Kubernetes credentials for a Hypervisor Cluster. Absent for the Management Cluster, where the controller uses its service account. | bob |
| `talos-secrets-<cluster>` | `talos-secrets.yaml`, `bootstrap-secrets.yaml` | The cluster's Talos secrets bundle and bootstrap secrets, used to resolve tokens | Open, see section 6 |

TLS verification against the Talos API is mandatory.
There is no insecure mode.

The cluster Secret puts a cluster's Talos PKI in a new place, beside the handoff bundle.
Its custody, rotation and audit belong in a decision record in contain-iaas, under the same controls as other Tier 0 secrets.

## 3. Talos roles per operation

| Operation | Talos role |
| :--- | :--- |
| Read the active `MachineConfig` | `os:admin` |
| Read the persisted `MachineConfig`, the slot the node boots with | `os:admin` |
| Read machine status, boot ID, service health, etcd members | `os:reader` |
| Dry run, try, or apply configuration in `no-reboot` or `staged` mode | `os:admin` |
| Reboot | `os:admin` |

Talos marks the `MachineConfig` resource type as sensitive, so reading it needs `os:admin`, as `internal/app/resources/access.go` in Talos v1.14.1 shows.
The active and the persisted configuration are two IDs of that one type, so the persisted slot needs the same role.
Drift detection reads both on every reconcile, so a separate `os:reader` credential would not remove the need for `os:admin`.
The controller connects with one `talosconfig` per cluster and holds `os:admin` for every operation.

## 4. Kubernetes permissions

On the Management Cluster the controller needs to:

- read its own kinds and write their status;
- read Flux `GitRepository` objects;
- read the Secrets in its own namespace;
- create, read and delete the snapshot ConfigMaps in its namespace;
- create and update Leases for leader election and the per-cluster disruption lease;
- create events;
- for the Management Cluster's own nodes: read and patch Nodes, list Pods and create evictions, read PersistentVolumeClaims and list VolumeAttachments;
- read tuppr's `TalosUpgrade` and `KubernetesUpgrade` objects, to hold a rollout while an upgrade runs. On a Hypervisor Cluster the kubeconfig in its `TalosCluster` needs the same read access.

The ClusterRole in `config/rbac/role.yaml` is generated from the RBAC markers in the code.
Limiting Secret access to the controller's own namespace is the intent.
Whether the markers express that, or grant Secrets cluster-wide, is open until the RBAC markers are reviewed.

On a Hypervisor Cluster, the kubeconfig needs to read Nodes and the objects named in CEL health checks, patch Nodes for cordon, list Pods, and create evictions.

## 5. Artifact handling

The source resolver treats the artifact as untrusted input:

- it verifies the artifact digest reported by source-controller;
- it extracts only the requested path;
- it rejects path traversal, symlinks and archives over a size limit.

The resolved configuration is parsed and validated in strict mode before anything reaches a node.
A token left unresolved is an error.

## 6. What is never logged or stored

- No machine configuration, resolved or tokenized, appears in logs, status or events.
- No Secret value appears anywhere outside memory.
- Logs, status and events carry digests, node names, revisions and configuration field paths only.
- The pinned snapshot ConfigMaps hold tokenized configuration, the same content as Git, and no secret.
- The configuration digest is computed in memory and only the digest leaves the controller.

Open: who writes the `talos-secrets-<cluster>` Secret and when, bob at pivot time or OpenBao through External Secrets, and how the Management Cluster's own PKI gets into the cluster it protects.
Both are listed in [plan.md][plan] section 17.

[plan]: plan.md
