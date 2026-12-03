# End-to-end tests

These tests run the controller against a real Talos cluster that they create and destroy.
They sit behind the `e2e` build tag, so `make test` leaves them out.

```bash
make test-e2e                          # Docker, a few minutes
make test-e2e E2E_PROVISIONER=qemu     # QEMU, adds the reboot scenarios, asks for sudo
```

## 1. What a run does

1. Creates a cluster with `talosctl cluster create`: one control plane and two workers.
   A config patch points a registry mirror at the host, over plain HTTP.
1. Starts two containers on the host: a registry for the controller image, and an nginx that serves the Flux artifacts.
   Nodes and pods reach both through the cluster network's gateway.
1. Builds the controller image from the working tree and pushes it to that registry.
1. Adopts the cluster: reads each node's configuration, recovers the secrets bundle with `talosctl gen secrets --from-controlplane-config`, and tokenizes each configuration with `pkg/machineconfig`.
   This is what an operator does to bring an existing cluster under the controller.
1. Installs the controller from `test/e2e/deploy`, which wraps `config/default`.
   It runs one replica, on the control plane.
1. Publishes each revision as a tarball and writes a `GitRepository` status that points at it.
   No source-controller runs, so the test exercises the controller's side of the Flux artifact contract, not Flux itself.

## 2. Scenarios

`TestController` runs these in order, and each starts from the state the one before left.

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

## 3. Requirements

- Docker, `talosctl` and `kubectl` on the `PATH`.
- About 7 GiB of memory free for the three nodes and the helpers.
- Internet access for the Talos, registry and nginx images, and for QEMU the Image Factory ISO.
- For QEMU, QEMU itself and root, which its networking needs on Linux and macOS alike.
  `make test-e2e` runs only the compiled test binary under `sudo`. On Linux, KVM as well.

## 4. Settings

| Variable | Default | Does |
| :--- | :--- | :--- |
| `E2E_PROVISIONER` | `docker` | `docker` or `qemu`. |
| `E2E_CLUSTER_NAME` | `tmc-e2e` | Name of the cluster and prefix of the helper containers. |
| `E2E_SUBNET` | `10.66.0.0/24` | Cluster network. Its first address is the gateway the nodes use to reach the helpers. |
| `E2E_WORKDIR` | a new temporary directory | Where the talosconfig, kubeconfig, artifacts and diagnostics go. A temporary directory is removed after a passing run. |
| `E2E_KEEP` | unset | Leave the cluster and helpers running; the log prints how to remove them. |
| `E2E_NAMESERVERS` | unset | Comma-separated DNS servers for the nodes, such as `1.1.1.1,8.8.8.8`. Set it when the nodes cannot pull their installer because talosctl's DNS forwarder on the gateway does not answer, as on macOS behind a local DNS proxy. |
| `E2E_UPGRADE_TO` | `v1.14.7` | The Talos release the upgrade step moves the workers to. |
| `E2E_UPGRADE_DIGEST` | the digest the registry serves for the tag | The digest the upgrade step pins the installer to. The run looks it up anonymously with go-containerregistry; set it when the test host cannot reach the registry. |

The run never touches `~/.kube/config` or `~/.talos/config`.

## 5. When a run fails

`diagnostics/` in the work directory holds the controller log, the `MachineConfigSet`, `TalosCluster`, snapshot ConfigMaps and Leases, the `GitRepository`, events and nodes.
It holds no secret, so CI uploads it as an artifact.
The rest of the work directory holds the throwaway cluster's secrets bundle, talosconfig and kubeconfig.

## 6. CI

`.github/workflows/e2e.yaml` runs the Docker job on every pull request and push to `main` that changes Go code, the module files, the `Dockerfile`, the `Makefile`, `config/`, the test harness or the workflow.
A change to documentation alone runs neither job.
The QEMU job runs weekly, on `workflow_dispatch`, and on a pull request labelled `e2e-qemu` that changes the same paths.
