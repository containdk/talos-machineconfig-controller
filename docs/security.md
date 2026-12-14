# Security

The controller holds `os:admin` credentials for every Talos cluster it manages, and the Talos PKI of each.
This document describes where it runs, which credentials it holds, what each is used for, and what it never exposes.

## 1. Placement

The controller can rewrite and reboot every node of every cluster it manages.
Whoever controls it, its credentials or its source controls those clusters, so the management cluster it runs on has to be guarded at least as tightly as the most privileged cluster it manages.

- It reads its desired state only through a Flux `GitRepository` on the management cluster.
- A `MachineConfigSet` may reference a source only in a namespace the controller is configured to trust.
  The Deployment sets `--allowed-source-namespaces=flux-system`.
  Any other namespace is refused.
- Every change it applies should reach `main` only through a reviewed pull request.
  The controller cannot check that, so protect the branch.

## 2. Credentials

All Secrets live in the controller's namespace, `talos-system`, beside the `TalosCluster` that references them.

| Secret | Key | Holds | Written by |
| :--- | :--- | :--- | :--- |
| `talosconfig-<cluster>` | `talosconfig` | mTLS client certificate and key for the cluster's Talos API | Whoever installs the cluster |
| `kubeconfig-<cluster>` | `kubeconfig` | Kubernetes credentials for a remote cluster. Absent for the management cluster, where the controller uses its service account. | Whoever installs the cluster |
| `talos-secrets-<cluster>` | `talos-secrets.yaml` (optional), `bootstrap-secrets.yaml` | The cluster's Talos secrets bundle and bootstrap secrets, used to resolve tokens. Without the bundle, the controller recovers it from a control plane. | Whoever holds the secrets bundle the cluster was generated from, or nobody for the bundle |

TLS verification against the Talos API is mandatory.
There is no insecure mode.
The one exception is the maintenance-mode probe, decision 30 in [decisions.md][decisions].
After an authenticated read of a node fails, it reads the node's `MachineStatus` over a connection that neither verifies the server nor presents the client certificate, as `talosctl --insecure` does.
Nothing but that read crosses the connection, and its answer can only stop the controller from acting on the node.

The cluster Secret puts a cluster's Talos PKI in a new place, beside wherever the secrets bundle was kept after installation.
Give it the same custody, rotation and audit as the cluster's other administrative secrets.
Leaving `talos-secrets.yaml` out avoids that copy: `os:admin` can read every key from a control plane's configuration anyway, and the controller then derives the bundle in memory, [contract.md][contract] section 5.
The management cluster's own Secret holds the PKI of the cluster it sits on, so anyone who can read Secrets in the controller's namespace there holds `os:admin` on that cluster.

## 3. Talos roles per operation

| Operation | Talos role |
| :--- | :--- |
| Read the active `MachineConfig` | `os:admin` |
| Read the persisted `MachineConfig`, the slot the node boots with | `os:admin` |
| Read machine status, boot ID, service health, etcd members | `os:reader` |
| Dry run, try, or apply configuration in `no-reboot` or `staged` mode | `os:admin` |
| Reboot | `os:admin` |
| Read and write the META key `0x0e`, which records approval uses, decision 32 | `os:admin` |
| Ask whether a node is in maintenance mode | None: maintenance mode allows unauthenticated reads |

Talos marks the `MachineConfig` resource type as sensitive, so reading it needs `os:admin`, as `internal/app/resources/access.go` in Talos v1.14.1 shows.
The active and the persisted configuration are two IDs of that one type, so the persisted slot needs the same role.
Drift detection reads both on every reconcile, so a separate `os:reader` credential would not remove the need for `os:admin`.
The controller connects with one `talosconfig` per cluster and holds `os:admin` for every operation.

## 4. Kubernetes permissions

On the management cluster the controller needs to:

- read its own kinds and write their status;
- read Flux `GitRepository` objects;
- read the Secrets in its own namespace;
- create, read and delete the snapshot ConfigMaps in its namespace;
- create, update, list and delete Leases in its namespace for leader election, the per-cluster disruption lease, and each replica's presence lease;
- create events;
- for the management cluster's own nodes: read and patch Nodes, list Pods and create evictions, read PersistentVolumeClaims and list VolumeAttachments;
- read tuppr's `TalosUpgrade` and `KubernetesUpgrade` objects, to hold a rollout while an upgrade runs. On a remote cluster the kubeconfig in its `TalosCluster` needs the same read access.

The ClusterRole in `config/rbac/role.yaml` is generated from the RBAC markers in the code.
Limiting Secret access to the controller's own namespace is the intent.
Whether the markers express that, or grant Secrets cluster-wide, is open until the RBAC markers are reviewed.

On a remote cluster, the kubeconfig needs to read Nodes and the objects named in CEL health checks, patch Nodes for cordon, list Pods, and create evictions.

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
- A configuration that fails validation is reported by document kind and Talos's message, with quoted text removed, and only when no part of the message matches a configuration value; otherwise by document kind alone, as decision 28 in [decisions.md][decisions] records.
- The pinned snapshot ConfigMaps hold tokenized configuration, the same content as Git, and no secret.
- The configuration digest is computed in memory and only the digest leaves the controller.
- Metrics carry set, cluster and node names, revisions, phases and reasons, never a digest or a value. The metrics endpoint is unauthenticated, so anyone who reaches it learns which nodes are being rebooted.

[contain.md][contain] describes how the Contain deployment uses the controller.

[contain]: contain.md
[decisions]: decisions.md
[contract]: contract.md
