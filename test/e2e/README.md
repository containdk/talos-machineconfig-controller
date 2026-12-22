# End-to-end tests

These tests run the controller against a real Talos cluster that they create and destroy.
They sit behind the `e2e` build tag, so `make test` leaves them out.

```bash
make test-e2e                                               # Docker, a few minutes
make test-e2e E2E_PROVISIONER=qemu                          # QEMU, adds the reboot scenarios, asks for sudo
make test-e2e E2E_PROVISIONER=qemu E2E_CONTROL_PLANES=3     # QEMU, three control planes, about 90 minutes
make test-e2e-standalone                                    # one QEMU VM without Kubernetes, no root, section 7
```

## 1. What a run does

1. Creates a cluster with `talosctl cluster create`: one control plane and two workers, or with `E2E_CONTROL_PLANES=3` three control planes and one worker on Kubernetes `E2E_KUBERNETES_FROM`.
   A config patch points a registry mirror at the host, over plain HTTP.
1. Starts two containers on the host: a registry for the controller image, and an nginx that serves the Flux artifacts.
   Nodes and pods reach both through the cluster network's gateway.
1. Builds the controller image from the working tree and pushes it to that registry.
   With three control planes it also builds the API block agent from `apiblock/`.
1. Adopts the cluster: reads each node's configuration, recovers the secrets bundle with `talosctl gen secrets --from-controlplane-config`, and tokenizes each configuration with `pkg/machineconfig`.
   This is what an operator does to bring an existing cluster under the controller.
1. Installs the controller from `test/e2e/deploy`, which wraps `config/default`.
   It runs on the control planes: one replica with one control plane, two with three, as shipped.
1. Publishes each revision as a tarball and writes a `GitRepository` status that points at it.
   No source-controller runs, so the test exercises the controller's side of the Flux artifact contract, not Flux itself.

## 2. Scenarios

`TestController` runs with one control plane, `TestThreeControlPlanes` with three; the other skips and says why.
Each runs its steps in order, and each step starts from the state the one before left.

### 2.1. One control plane

`TestController` runs these.

| Step | Docker | QEMU |
| :--- | :--- | :--- |
| The adopted configuration is in sync on every node, and nothing is written to Talos. | Yes | Yes |
| In `DiffOnly`, a node label change is reported as `KubeNodeConfig/labels`, class Live, and applied nowhere. | Yes | Yes |
| In `Reconcile`, the label change is tried, verified and committed on every node without a reboot. | Skipped | Yes |
| A change to `machine.env`, which needs a reboot, stops at `AwaitingApproval` with the digest in the `ApprovalRequired` condition. Nothing is written, cordoned or rebooted. | Yes | Yes |
| An approval for another digest is ignored: the rollout stays `AwaitingApproval`, and nothing is written, cordoned or rebooted. | Yes | Yes |
| Once approved, each worker is drained, staged and rebooted in turn. The first worker was cordoned by hand and runs a pod whose PodDisruptionBudget refuses eviction: the drain waits and names that pod, goes on once the budget is removed, and leaves the node cordoned. Because a cordoned node counts against the cluster disruption budget of one, the second worker waits until the first is uncordoned, then reboots and is uncordoned. The control plane pauses, because the controller runs there. | Skipped | Yes |
| With `talosUpgrade: Controller`, the set is replaced and the installer in Git moves to `E2E_UPGRADE_TO`, v1.14.7 by default, named as `<repository>:<tag>@<digest>` as a site renders it, keeping the cluster's repository and schematic. Every node pulls the installer before the approval is asked for, nothing is cordoned or rebooted before it, and once approved each worker is drained, upgraded, rebooted into the new version and given its configuration. The control plane pauses, because the controller runs there. | Skipped | Yes |

Talos in a container refuses a reboot and has no boot ID.
The controller checks the boot ID before it commits a try, so on Docker it never commits.
That is why the Docker run stops short of the live and reboot paths.

### 2.2. Three control planes

`TestThreeControlPlanes` needs `E2E_PROVISIONER=qemu E2E_CONTROL_PLANES=3`.
The controller manages the cluster it runs in, with two replicas under required anti-affinity on two control planes.
The Talos rollout moves every node from the cluster's Talos release to `E2E_UPGRADE_TO`; the worker goes first, then the control planes by name.
Throughout it, a monitor records each node's boot IDs, the most nodes out of service at once, every handover record, and the etcd members that answer with a leader while a control plane is disrupted.

| Step | Checks |
| :--- | :--- |
| Two replicas run on different control planes. | The Deployment requires anti-affinity on the host name, both replicas are ready on two control planes, and one leads. |
| The adopted configuration is in sync. | As with one control plane. |
| A Talos upgrade waits for approval with every installer pulled. | Nothing is written, cordoned or rebooted before the approval. |
| A window that closes during a drain returns the node to service unchanged. | The worker drains against a PodDisruptionBudget. The window is then set to close in 40 seconds, too soon for the install, reboot and recovery, and to open again three minutes later. The worker goes back to `Preflight` and is uncordoned, an `UpgradeWindowClosed` event names it, its pod was never evicted, and no node is written or rebooted. Until the next window no node is cordoned or disrupted; then the worker drains again. |
| A restart during an API outage holds the rollout until resumed. | While the worker drains, the API is cut and both replicas are killed, and the API comes back. The rollout is held with `TakeoverUnverified`, and for a minute no node is written, rebooted, cordoned, uncordoned or moved. The leader is then moved to the first control plane, and the rollout is resumed. |
| The leader's control plane is upgraded after a handover. | The leader records a handover, a recorded successor accepts it, and the node is upgraded and rebooted once; etcd had three healthy members before it was disrupted. |
| An outage between handover and takeover holds the rollout until resumed. | With the election blocked, the next leader's handover stays unaccepted. The API is cut, both replicas are killed, the API comes back and the election is allowed again. The rollout is held with `HandoverUnverified`, nothing moves for a minute, and the rollout is resumed. |
| Every node runs the new Talos release, upgraded once and one at a time. | Each node booted exactly once more and runs the new release; never was more than one node out of service; each control plane started its disruption with three healthy etcd members, and at least two answered with a leader throughout. |
| A Kubernetes minor upgrade waits for approval. | With `kubernetesUpgrade: Controller`, the images of kubelet, kube-apiserver, kube-controller-manager and kube-scheduler move to `E2E_KUBERNETES_TO`, and the rollout waits for approval in the `APIServer` step with nothing written. |
| The Kubernetes upgrade keeps every component within the version skew. | Every five seconds, the test asks each API server for its version directly and checks that no kubelet, controller manager or scheduler runs a newer version than the oldest API server that answered. The steps come in order, every component ends on the new version, and no node reboots. |

The test cuts the Kubernetes API with an agent from `apiblock/`, a DaemonSet on the control planes.
While the file `apiblock` exists in the artifact directory, each agent drops TCP to port 6443 on its node except over loopback, so every client loses the API, the controller's replicas and the kubelets included, while kube-apiserver and etcd keep running.
Talos has no call that stops a static pod, and etcd has to come out of the outage as it went in.
The replicas are killed through the Talos API, which sends their container SIGTERM; the kubelet starts a new process with a new identity in the same pod.
To keep the second handover from being taken over before the outage, a ValidatingAdmissionPolicy refuses any new holder of the controller's leader-election Lease while the leader renews and releases it; without it, the successor takes over within two seconds.

## 3. Requirements

- Docker, `talosctl` and `kubectl` on the `PATH`.
- About 7 GiB of memory free for the three nodes and the helpers, or 10 GiB for the four nodes of `E2E_CONTROL_PLANES=3`.
- Internet access for the Talos, registry and nginx images, and for QEMU the Image Factory ISO.
  The nodes need it too, unless `E2E_PULL_THROUGH` is set.
- For QEMU, QEMU itself and root, which its networking needs on Linux and macOS alike.
  `make test-e2e` runs only the compiled test binary under `sudo`. On Linux, KVM as well.

## 4. Settings

| Variable | Default | Does |
| :--- | :--- | :--- |
| `E2E_PROVISIONER` | `docker` | `docker` or `qemu`. |
| `E2E_CONTROL_PLANES` | `1` | `1`, or `3` with `qemu` for `TestThreeControlPlanes`. |
| `E2E_TIMEOUT` | `60m`, `150m` with three control planes | The test binary's timeout. |
| `E2E_CLUSTER_NAME` | `tmc-e2e` | Name of the cluster and prefix of the helper containers. |
| `E2E_SUBNET` | `10.66.0.0/24` | Cluster network. Its first address is the gateway the nodes use to reach the helpers. |
| `E2E_WORKDIR` | a new temporary directory | Where the talosconfig, kubeconfig, artifacts and diagnostics go. A temporary directory is removed after a passing run. |
| `E2E_KEEP` | unset | Leave the cluster and helpers running; the log prints how to remove them. |
| `E2E_NAMESERVERS` | unset | Comma-separated DNS servers for the nodes, such as `1.1.1.1,8.8.8.8`. Set it when the nodes cannot pull their installer because talosctl's DNS forwarder on the gateway does not answer, as on macOS behind a local DNS proxy. |
| `E2E_PULL_THROUGH` | unset | Pull the nodes' images through caches on the host, so the nodes need no internet access. See section 5.1. |
| `E2E_UPGRADE_TO` | `v1.14.7` | The Talos release the upgrade step moves the workers to. |
| `E2E_UPGRADE_DIGEST` | the digest the registry serves for the tag | The digest the upgrade step pins the installer to. The run looks it up anonymously with go-containerregistry; set it when the test host cannot reach the registry. |
| `E2E_KUBERNETES_FROM` | `1.36.7` | With three control planes, the Kubernetes version the cluster is created with. |
| `E2E_KUBERNETES_TO` | `1.37.3` | With three control planes, the Kubernetes version the upgrade moves to, one minor release later. Both have to be in the support matrix of the Talos release the cluster runs. |

The run never touches `~/.kube/config` or `~/.talos/config`.

## 5. When a run fails

`diagnostics/` in the work directory holds the controller log, the `MachineConfigSet`, `TalosCluster`, snapshot ConfigMaps and Leases, the `GitRepository`, events and nodes.
It holds no secret, so CI uploads it as an artifact.
The rest of the work directory holds the throwaway cluster's secrets bundle, talosconfig and kubeconfig.

A run that is interrupted, or kept with `E2E_KEEP`, leaves its cluster, VMs, helper containers and work directory behind.
A QEMU VM or network helper left running keeps the subnet's addresses, and the next cluster on that subnet then fails to bootstrap with TLS or connection errors.
`make test-e2e-clean` removes all of it, from every earlier run:

```bash
make test-e2e-clean DRY_RUN=1   # list what would be removed
make test-e2e-clean
```

It asks for sudo, because QEMU runs as root, and refuses to start while an `e2e.test` process is running.
It removes only work directories named `tmc-e2e-*` in the temporary directories; a directory given as `E2E_WORKDIR` stays.

### 5.1. Nodes without internet access

A VPN client or a change of network on the host can leave the VMs without a route to the internet while the host and its containers still have one.
The nodes then never pull their installer, never sync their clock, and never bootstrap; their console logs, `state/<cluster>/*.log` in the work directory, show DNS or pull timeouts for `factory.talos.dev` and `time.cloudflare.com`.

`E2E_PULL_THROUGH=1` removes those dependencies:

- One registry container per upstream the nodes pull from, `factory.talos.dev`, `registry.k8s.io` and `ghcr.io`, runs on the host as a pull-through cache named `<cluster>-cache-<upstream>`.
  A `RegistryMirrorConfig` document points each upstream at its cache on the gateway's address, so pulls need neither DNS nor a route out.
  Pulls by digest, as the upgrade's installer is named, go through the caches as well.
- A `TimeSyncConfig` with `enabled: false` turns off time sync; the node keeps the clock it booted with, which comes from the host.
- The `DiscoveryServiceConfig` is deleted, so the nodes do not try to reach the discovery service.

The cached images are kept in Docker volumes named `talos-machineconfig-controller-e2e-cache-<upstream>`, so a later run of the same releases pulls nothing from the internet.
`make test-e2e-clean` leaves them; remove them with `docker volume rm` when the disk space matters.

## 6. CI

`.github/workflows/e2e.yaml` runs the Docker job on every pull request and push to `main` that changes Go code, the module files, the `Dockerfile`, the `Makefile`, `config/`, the test harness or the workflow.
A change to documentation alone runs neither job.
The QEMU job runs weekly, on `workflow_dispatch`, and on a pull request labelled `e2e-qemu` that changes the same paths.
GitHub's standard Linux runner has KVM, so it runs QEMU.

The job `QEMU, three control planes` has the same triggers, but runs only when the repository variable `E2E_LARGE_RUNNER` names a runner label.
Four 2 GiB VMs do not fit in the standard runner of a private repository, so it needs a larger Linux runner with at least 4 CPUs and 16 GB of memory, which an organization administrator creates.

The job `Standalone` runs `make test-e2e-standalone` on the same triggers as the Docker job.

## 7. A standalone node

`make test-e2e-standalone` runs the `oneshot` command against one Talos node without Kubernetes, in `standalone/`.
It shares nothing with the tests above: no controller, no Docker, no `talosctl` and no `kubectl`.

It runs in two forms, and CI runs both:

| Command | Upgrade | Talos library of the build |
| :--- | :--- | :--- |
| `make test-e2e-standalone` | v1.14.7 to v1.14.8 | 1.14, from `go.mod` |
| `make test-e2e-standalone E2E_TALOS=1.15` | v1.14.7 to v1.15.0-rc.0 | v1.15.0-rc.0, from a copy of `go.mod` in `bin/e2e` |

The second needs its own build, because the controller upgrades only to a release its library knows.

The test boots one QEMU virtual machine on user networking, which needs no root, and removes it at the end.
The machine takes 2 CPUs, 2 GiB of memory and up to 8 GB of disk, and its ports are forwarded to free ports on 127.0.0.1.
It needs QEMU, KVM on Linux, and internet access for the installation media, the installers and the container image.

Each step starts from the state the one before left.
The container serves a page, which the test reads from the host after every change.

| Step | Checks |
| :--- | :--- |
| Provision | The node installs Talos v1.14.7 and runs one busybox container, with no kubelet and no etcd. |
| In sync | `plan` finds nothing to apply. |
| Live change | `apply` changes the container's arguments. The page changes, the change is persisted, and the boot ID stays. |
| Image that does not exist | `apply` fails, names the container, and persists nothing. The node reverts the change by itself. With the state file moved away, as [oneshot.md](../../docs/oneshot.md) section 3.1 describes, the corrected configuration applies without a reboot. |
| Upgrade without approval | `apply` exits with 3, and the node still runs the old version. |
| Approved upgrade | The node boots the new version, and the container serves its page again. |
| In sync, and a live change on the new version | As above. |

It does not use Docker, because Talos in a container has no boot ID and refuses a reboot, an upgrade and writes to META.
The controller needs the boot ID to commit a live change, and META to record an approval, so neither a live change nor an upgrade can finish there.

| Variable | Default | Does |
| :--- | :--- | :--- |
| `E2E_TALOS` | `1.14` | The Talos release the node is upgraded to, `1.14` or `1.15`. |
| `E2E_WORKDIR` | a temporary directory, removed after the run | Where the state, the logs and the node's secrets go. |
| `E2E_CACHE` | `bin/e2e` | Where the installation media is kept between runs. |

`console.log` in the work directory is the node's console, and `oneshot.log` the log of every `oneshot` run.
The other files hold the throwaway node's secrets.
