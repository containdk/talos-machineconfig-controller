# talos-machineconfig-controller

A Kubernetes controller that applies Talos Linux machine configuration from Git to running nodes, over the Talos API.
It runs on one cluster, here called the management cluster, and manages that cluster's own Talos nodes and any number of other Talos clusters.
It can also upgrade Talos on those nodes.

The repository also holds `pkg/machineconfig`, the package that composes, tokenizes and resolves machine configuration, and `compose`, a command built on it.
The controller uses the package to resolve the configuration it reads.
`compose` is one optional way to write that configuration; the controller can also compose a cluster's patches itself.

[Netic][netic] develops the controller and builds its Contain platform on it.
[docs/contain.md][contain] describes that deployment.

## 1. Status

The project is alpha.
The API is `talos.netic.dk/v1alpha1`, and it may still change in breaking ways.
The first release is [v0.1.0][release]. Its image is `ghcr.io/containdk/talos-machineconfig-controller:v0.1.0`, for `linux/amd64` and `linux/arm64`.

The end-to-end tests run the controller against Talos v1.14.5 clusters in Docker and QEMU: adoption, `DiffOnly` reporting, a live try and commit, the approval gate, an approved drain and reboot of each worker, and a Talos upgrade to v1.14.7.
[docs/plan.md][plan] section 17 lists the open questions.

## 2. Compatibility

| Component | Supported |
| :--- | :--- |
| Talos Linux on managed nodes | 1.14 and later. The controller uses the Talos 1.14 API for applying, upgrading and rebooting. |
| Kubernetes on managed clusters | Any version the node's Talos release supports. The controller does not check the Talos support matrix yet. |
| Kubernetes on the management cluster | Tested with 1.37 in envtest. The controller needs Flux source-controller and its `source.toolkit.fluxcd.io/v1` `GitRepository`. |
| Architectures | `linux/amd64` and `linux/arm64`. |

## 3. How it fits

```text
per-node Talos patches ─> compose (or any tool that writes the same layout)
                                         │
                                         ▼
                    <path>/<node>/machineconfig.yaml (secrets as tokens), node.yaml
                                         │  pull request, merge to main
                                         ▼
                    Flux source-controller, GitRepository talos-machineconfig
                                         │
                                         ▼
           controller: resolve tokens from the cluster Secret, validate, compare
                                         │
                                         ▼
           Talos API (mTLS talosconfig): apply without reboot, or drain and
           reboot one node at a time after an approval committed to Git
```

1. Something renders the per-node Talos patches, such as a Helm chart or a set of files kept by hand.
1. The composer turns them into a complete configuration per node and writes it to Git with every secret field replaced by a token.
   It needs no secret.
1. A person merges the change to `main`.
1. Flux fetches the controller's own `GitRepository`.
1. The controller resolves the tokens in memory from a Secret that holds the cluster's Talos secrets bundle, validates, compares with each node, and applies.
   A change that needs a reboot or a Talos upgrade waits for an approval that names the rollout digest.

[docs/architecture.md][architecture] describes the components and the reconcile flow.
[docs/contract.md][contract] describes the layout in Git and the cluster Secret.
[docs/standalone.md][standalone] describes Talos nodes that run containers without Kubernetes.
[docs/oneshot.md][oneshot] describes the `oneshot` command, which applies configuration to such nodes without a controller.

## 4. API

Two namespaced kinds in `talos.netic.dk/v1alpha1`:

- `TalosCluster` says how to reach one Talos cluster: the `talosconfig` Secret, an optional kubeconfig Secret for a remote cluster, whether its nodes run Kubernetes at all, the Secret that resolves tokens, and a disruption budget.
- `MachineConfigSet` points one `TalosCluster` at a path in a Flux source and sets the rollout policy: `DiffOnly` or `Reconcile`, the drain, health checks, the reboot approval, and who upgrades Talos.

`spec.rollout.talosUpgrade` decides who upgrades Talos when Git names another version than a node runs.
`Controller` lets the controller upgrade the node, under the same approval and gates as a reboot.
`External`, the default, leaves the upgrade to another tool, such as [tuppr][tuppr], and holds the node until it is done.
`spec.rollout.kubernetesUpgrade` does the same for the Kubernetes components.
`Controller` upgrades them from Git one component at a time, the API servers first, after the same approval.
`External` leaves the upgrade to `talosctl upgrade-k8s` or another tool, and holds the node until it is done.

[config/samples/][samples] holds a `GitRepository` and the objects for two clusters: `management.yaml` for the cluster the controller runs on, and `workload.yaml` for a remote cluster reached through a kubeconfig Secret.

## 5. Quick start

You need a management cluster with Flux source-controller in `flux-system`, the `talosconfig` and secrets bundle of each Talos cluster to manage, and a Git repository for the configuration.

1. Install the controller from a release manifest.
   It creates the namespace `talos-system`, the CRDs, RBAC and the Deployment.

   ```shell
   kubectl apply -f https://github.com/containdk/talos-machineconfig-controller/releases/download/<version>/talos-machineconfig-controller.yaml
   ```

   Until a release exists, build the image with `make docker-build IMG=<registry>/<image>:<tag>`, push it, and render the manifest with `kubectl kustomize config/default`, replacing the image.

1. Write each node's configuration into Git in the layout [docs/contract.md][contract] describes.
   Section 6 there shows three ways: `compose` from patches, adoption of a running cluster, or your own tooling.

1. Create the Secrets for each cluster in `talos-system`:

   ```shell
   kubectl -n talos-system create secret generic talosconfig-management \
     --from-file=talosconfig=./talosconfig
   kubectl -n talos-system create secret generic talos-secrets-management \
     --from-file=talos-secrets.yaml=./secrets.yaml
   ```

   A remote cluster also needs a Secret with its kubeconfig under the key `kubeconfig`.
   The `talos-secrets.yaml` key may be left out: the controller then recovers the bundle from a control plane, [docs/contract.md][contract] section 5.

1. Copy [config/samples/][samples], set the Git URL and paths, and apply the `GitRepository`, `TalosCluster` and `MachineConfigSet`.

1. Read what the controller would change.
   A new set starts in `DiffOnly` and applies nothing.

   ```shell
   kubectl -n talos-system get mcs -o wide
   kubectl -n talos-system get mcs management -o jsonpath='{.status.nodes[*].changes}'
   ```

1. When the reported changes are the expected ones, set `spec.mode: Reconcile` in Git.

[docs/operations.md][operations] covers approvals, pauses, resumes, recovery and events.
[docs/metrics.md][metrics] lists the metrics and the example alerts.
[docs/security.md][security] covers the credentials the controller holds.

## 6. Development

Requirements: Go as pinned in `go.mod`, Docker for the image, and `talosctl` and `kubectl` for `make test-e2e`.
The Makefile installs controller-gen, golangci-lint and setup-envtest into `bin/tools` at pinned versions.

| Target | Does |
| :--- | :--- |
| `make generate` | Generates the DeepCopy methods for `api/v1alpha1`. |
| `make manifests` | Generates the CRDs into `config/crd/bases` and the ClusterRole into `config/rbac/role.yaml`. |
| `make fmt`, `make vet` | Runs `go fmt` and `go vet`. |
| `make lint` | Runs golangci-lint with `.golangci.yml`. |
| `make test` | Runs `go test -race ./...` with `KUBEBUILDER_ASSETS` pointing at envtest binaries for Kubernetes 1.37. |
| `make test-e2e` | Creates a Talos cluster in Docker, installs the controller and runs it through rollouts. `E2E_PROVISIONER=qemu` adds the reboot and upgrade scenarios. See [test/e2e/README.md][e2e]. |
| `make build` | Builds `bin/controller` and `bin/compose`. |
| `make docker-build` | Builds the image. Set `IMG` to change the tag. |

Commit the output of `make generate manifests`.
CI fails when it differs from what the Go code generates.

[CONTRIBUTING.md][contributing] holds the rules for contributions, and [SECURITY.md][security-policy] says how to report a vulnerability.

## 7. Release

A `vX.Y.Z` tag builds `ghcr.io/containdk/talos-machineconfig-controller:vX.Y.Z` for amd64 and arm64.
The image holds `/controller`, the entrypoint, and `/compose`, so one tag pins both sides of the contract.
The release attaches the rendered manifest, `talos-machineconfig-controller.yaml`.

The image carries an SBOM, and both the image and the manifest carry signed build provenance.
Verify them with the GitHub CLI:

```shell
gh attestation verify oci://ghcr.io/containdk/talos-machineconfig-controller:<version> --owner containdk
gh attestation verify talos-machineconfig-controller.yaml --owner containdk
```

## 8. Licence

Apache License 2.0, see [LICENSE][licence].

[architecture]: docs/architecture.md
[contain]: docs/contain.md
[contract]: docs/contract.md
[contributing]: CONTRIBUTING.md
[e2e]: test/e2e/README.md
[licence]: LICENSE
[netic]: https://www.netic.dk
[metrics]: docs/metrics.md
[operations]: docs/operations.md
[plan]: docs/plan.md
[release]: https://github.com/containdk/talos-machineconfig-controller/releases/tag/v0.1.0
[samples]: config/samples/
[security]: docs/security.md
[security-policy]: SECURITY.md
[oneshot]: docs/oneshot.md
[standalone]: docs/standalone.md
[tuppr]: https://github.com/home-operations/tuppr
