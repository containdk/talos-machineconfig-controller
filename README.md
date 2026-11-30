# talos-machineconfig-controller

A Kubernetes controller that applies Talos Linux machine configuration from the reconciliation repository to running nodes, over the Talos API.
It runs on the Management Cluster and manages the Management Cluster's own nodes and every Hypervisor Cluster of the ZoneGroup.

The repository also holds `pkg/machineconfig`, the package that composes, tokenizes and resolves machine configuration.
bob and the composer task in the enablement pipeline import it, and the controller uses it to resolve what they wrote.

## 1. How it fits

```text
bob (bootstrap) ─┐
                 ├─ pkg/machineconfig ─> reconciliation/clusters/<cluster>/.generated/talos/<node>/
composer task ───┘                        machineconfig.yaml (secrets as tokens), node.yaml
(enablement pipeline)                                │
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

1. Conductor renders the cluster type's per-node Talos patches.
1. The composer turns them into a complete configuration per node and writes it to Git with every secret field replaced by a token.
   It needs no secret.
1. A human merges the change to `main`.
1. Flux fetches the controller's own `GitRepository`.
1. The controller resolves the tokens in memory, validates, compares with each node, and applies.
   A change that needs a reboot waits for an approval that names the rollout digest.

A new `MachineConfigSet` starts in `DiffOnly`: it reports what it would change in status and applies nothing until `spec.mode` is set to `Reconcile`.

[docs/architecture.md][architecture] describes the components and the reconcile flow.
[docs/plan.md][plan] is the agreed design.

## 2. API

Two namespaced kinds in `talos.netic.dk/v1alpha1`:

- `TalosCluster` says how to reach one Talos cluster: the `talosconfig` Secret, an optional kubeconfig Secret, the Secret that resolves tokens, and a disruption budget.
- `MachineConfigSet` points one `TalosCluster` at a path in a Flux source and sets the rollout policy.

[config/samples/][samples] holds the cna1 objects.

## 3. Development

Requirements: Go as pinned in `go.mod`, Docker for the image, and `talosctl` and `kubectl` for `make test-e2e`.
The Makefile installs controller-gen, golangci-lint and setup-envtest into `bin/tools` at pinned versions.

| Target | Does |
| :--- | :--- |
| `make generate` | Generates the DeepCopy methods for `api/v1alpha1`. |
| `make manifests` | Generates the CRDs into `config/crd/bases` and the ClusterRole into `config/rbac/role.yaml`. |
| `make fmt`, `make vet` | Runs `go fmt` and `go vet`. |
| `make lint` | Runs golangci-lint with `.golangci.yml`. |
| `make test` | Runs `go test -race ./...` with `KUBEBUILDER_ASSETS` pointing at envtest binaries for Kubernetes 1.37. |
| `make test-e2e` | Creates a Talos cluster in Docker, installs the controller and runs it through rollouts. `E2E_PROVISIONER=qemu` adds the reboot scenarios. See [test/e2e/README.md][e2e]. |
| `make build` | Builds `bin/controller` and `bin/compose`. |
| `make docker-build` | Builds the image. Set `IMG` to change the tag. |

Commit the output of `make generate manifests`.
CI fails when it differs from what the Go code generates.

Render the deployment with `kubectl kustomize config/default`.

## 4. Release

A `vX.Y.Z` tag builds `ghcr.io/containdk/talos-machineconfig-controller:vX.Y.Z` for amd64 and arm64.
The image holds `/controller`, the entrypoint, and `/compose` for the Tekton composer task, so one tag pins both sides of the contract.
The release attaches the rendered manifest.
The controller reaches a cluster through a `component-*` repository and a distribution, not through this release manifest.

## 5. Status

First draft.
The API types and the package contracts are in place.
The implementation behind them is in progress.
The end-to-end tests run it against Talos v1.14.5 clusters in Docker and QEMU: adoption, `DiffOnly` reporting, a live try and commit, the approval gate, and an approved drain and reboot of a worker.
The open questions in [docs/plan.md][plan] section 17 are still open.

[architecture]: docs/architecture.md
[plan]: docs/plan.md
[samples]: config/samples/
[e2e]: test/e2e/README.md
