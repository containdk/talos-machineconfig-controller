# The oneshot command

`oneshot` applies machine configuration to Talos nodes that run no Kubernetes, from local files, and exits.
It runs the same reconciler as the controller, so the dry run, the try and commit of a live change, the approval of a reboot and one node at a time are the same.
[standalone.md][standalone] describes how nodes without Kubernetes are handled.

It refuses to change a cluster that runs Kubernetes: the rollout waits, and the output names the node.

## 1. What it needs

| Flag | Content |
| :--- | :--- |
| `--cluster-name` | A name for the cluster, as a DNS label. The state file belongs to it. |
| `--config-dir` | The directory with one subdirectory per node, as [contract.md][contract] section 1 describes. A Git checkout works. |
| `--talosconfig` | A talosconfig with the `os:admin` role, and `--context` for a context other than its current one. |
| `--talos-secrets` | The secrets bundle `talosctl gen secrets` writes. |
| `--bootstrap-secrets` | Optional, for `${bootstrap-secret:...}` tokens. |
| `--state` | The file that keeps the rollout between runs. |

The talosconfig and both secrets files give full control of the nodes.
Keep them out of Git, readable by their owner only.

The revision in the output is a hash of the files, not a commit, so an edited checkout never passes for the commit it is based on.
Hidden files are left out, and a symbolic link is refused.

## 2. Plan and apply

```bash
common=(--cluster-name edge --config-dir clusters/edge/talos --talosconfig talosconfig
        --talos-secrets talos-secrets.yaml --state edge.state.json)
oneshot plan "${common[@]}"
oneshot apply "${common[@]}"
```

`plan` lists the paths that differ on each node and whether they need a reboot.
It never prints a value, changes nothing on a node and writes no state.

`apply` runs until every node has the desired configuration, or until the rollout needs an operator.
When the change needs a reboot or a Talos upgrade, `apply` stops and asks for the digest `plan` also prints:

```bash
oneshot apply "${common[@]}" --approve sha256:<digest>
```

An approval applies to one run of its rollout, as in the controller.
To run the same digest again, for example after drift, add an ID: `--approve sha256:<digest>/<id>`.

A Talos upgrade is a new installer image in the configuration, pinned by digest.

| Exit code | Meaning |
| :--- | :--- |
| 0 | Every node runs the desired configuration. For `plan`, every node was compared. |
| 1 | The run failed, timed out or the rollout is paused. The message says why. |
| 2 | Invalid flags. |
| 3 | The rollout waits for an approval. |

## 3. State and interrupted runs

The state file holds what the controller keeps in its cluster: the status, the pinned configuration of an unfinished rollout and the lease.
The pinned configuration is the tokenized one, so the file holds no resolved secret.
Two runs cannot use one state file at the same time, but nothing stops two machines with a state file each: keep one file per cluster.

A run that is interrupted continues in the next `apply`, with the configuration it started with.
A live change that was not committed is reverted by the node itself.
When a run is interrupted while a node is upgrading or rebooting, the next run may hold the rollout with `TakeoverUnverified`.
Check the node, then run `apply --resume`.

### 3.1. After a failed change

When a node does not become healthy after a live change, `apply` stops with `NodeFailed` and commits nothing.
The rollout stays pinned to the configuration that failed, as in the controller: `--resume` tries the same one again, which helps when the cause was outside it, and a corrected configuration waits.

To apply a corrected configuration instead:

1. Wait until the node has reverted the change by itself, after twice the health timeout plus the stabilization period and two minutes, 22.5 minutes with the defaults.
1. Check that the node runs its previous configuration.
1. Move the state file away, and run `plan` and `apply` with the corrected configuration.

Do this only after a failed live change.
When a node failed in an upgrade or a reboot, the state file is the record of how far it got.

### 3.2. Without a state file

Without the state file, `apply` starts from what the nodes report.
Each node also records which approval it was disrupted under, so a used approval is not used again.

[contract]: contract.md
[standalone]: standalone.md
