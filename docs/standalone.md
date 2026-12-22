# Talos without Kubernetes

Talos can run containers from `ContainerConfig` documents on a node that runs neither the kubelet nor etcd, from 1.14, and officially from 1.15.
This document describes how the controller handles such nodes, here called standalone nodes.

Without a cluster to run the controller in, use the [oneshot][oneshot] command, which does the same from files.

## 1. Declare it

Set `spec.kubernetes: None` on the `TalosCluster`:

```yaml
apiVersion: talos.netic.dk/v1alpha1
kind: TalosCluster
metadata:
  name: edge
  namespace: talos-system
spec:
  kubernetes: None
  talosconfigSecretRef:
    name: talosconfig-edge
  secretsSecretRef:
    name: talos-secrets-edge
```

The default is `Enabled`.
`kubeconfigSecretRef` cannot be set together with `None`.
The cluster Secret must hold `talos-secrets.yaml`: the controller recovers the bundle only from a control plane that holds the Kubernetes keys, and a standalone node has none.

`talosctl gen config <name> --with-kubernetes=false`, from talosctl 1.15, generates a configuration without Kubernetes.
Write it to Git in the composed layout, [contract.md][contract] section 1.
The `compose` command and the patch layout always generate Kubernetes documents, so they do not fit standalone nodes.

## 2. What changes

| Step | With Kubernetes | With `kubernetes: None` |
| :--- | :--- | :--- |
| Node health | Talos services and containers, the Node, and on a control plane etcd and the API server | Talos services and containers |
| Before a reboot or upgrade | Cordon and drain | Nothing to move; the node goes straight to `Staging` or `Upgrading` |
| Etcd quorum gates | Apply | Do not apply, whatever `machine.type` says |
| Disruption budget | Counts every node of the cluster that is not ready | Counts the nodes of the set whose Talos health is not good |
| CEL health checks | Run | Never pass, because they read Kubernetes objects; leave `healthChecks.checks` out |
| tuppr holds | Checked | Not checked |

Everything else is the same: the dry run, the try and commit of a live change, the approval of a reboot or a Talos upgrade, the upgrade window, and one node at a time.
A reboot or an upgrade stops the containers on the node for as long as it takes; nothing moves them elsewhere.

## 3. Guard against a wrong declaration

`None` on a real Kubernetes cluster would reboot nodes undrained.
The controller therefore holds every new change while a node of the set lists a kubelet or etcd service, while its services cannot be read, or while a configuration names a Kubernetes component image.
The node's message names the reason.

## 4. Container health

The controller reads container state on every cluster, with or without Kubernetes.
A container is healthy when all of these hold:

- its current image is pulled;
- on Talos 1.15, `ContainerStatus` reports `healthy` and the container waits for nothing;
- on Talos 1.14, which has no `ContainerStatus`, its newest instance is running.

The image is checked separately because Talos keeps the old instance running while it pulls a changed image.
A change to an image that does not exist therefore fails verification, is never committed, and the node reverts it when the try ends.
The rollout then stops with `NodeFailed` and names the container.
Like every rollout with a failed node, it is not replaced by a newer revision, [decisions.md][decisions] entry 34, and a resume tries the same configuration again.

A `healthCheck` in the `ContainerConfig` makes this check stronger, since a container without one is healthy as soon as it runs.
It needs Talos 1.15.

A container that was already unhealthy before a change keeps the change from passing, as an unhealthy service does.

## 5. Which changes are live

`ContainerConfig` and `InlineDataVolumeConfig` are applied live, see [reboot-classification.md][reboot-classification] section 6.
Changing what a container runs replaces the running container, so expect a short interruption of that container.
Volume documents such as `UserVolumeConfig` still need a reboot.

## 6. Talos 1.14 and 1.15

The controller is built with the Talos library of the release `go.mod` names, now 1.14.
It upgrades a node only to a release that library knows, so a step to 1.15 is held with "upgrade the controller first" until the library moves to 1.15.
The same source builds with either library, and it reads container state from nodes of both releases.

| | Talos 1.14 | Talos 1.15 |
| :--- | :--- | :--- |
| Container health | Its image is pulled and its newest instance runs | `ContainerStatus` as well, with the container's `healthCheck` |
| `healthCheck`, `InlineDataVolumeConfig` | Do not exist | Need a controller built with the 1.15 library |

[contract]: contract.md
[oneshot]: oneshot.md
[decisions]: decisions.md
[reboot-classification]: reboot-classification.md
