# Configuration contract

This page describes what the controller reads from Git and from the cluster Secret.
Anything that writes these files can drive the controller; the `compose` command in this repository is one way, not a requirement.
`pkg/machineconfig` implements the contract, and a change to the layout, the token grammar or the list of secret-bearing fields is a breaking change.

## 1. Layout

A `MachineConfigSet` names a Flux `GitRepository` and a path inside its artifact.
Under that path, each node has a directory of its own:

```text
<path>/
├── <node>/
│   ├── machineconfig.yaml
│   └── node.yaml
└── <node>/
    ├── machineconfig.yaml
    └── node.yaml
```

The set of directories is the cluster's node set.

### 1.1. The patch layout

Instead of composed files, the path may hold the patches a renderer writes, with a `cluster.yaml` beside the node directories:

```text
<path>/
├── cluster.yaml
└── <node>/
    ├── node.yaml
    ├── 000-common-machine.yaml
    └── 010-common-HostnameConfig.yaml
```

When `cluster.yaml` exists, the controller composes each node as `compose` does: Talos's base configuration for the node's role, then every `*.yaml` file other than `node.yaml` as a patch, in file name order, with the placeholder bundle, then tokenization.
A node directory that holds a `machineconfig.yaml` as well is refused.

| Field of `cluster.yaml` | Required | Meaning |
| :--- | :--- | :--- |
| `name` | yes | The cluster name. |
| `endpoint` | yes | The Kubernetes API endpoint, `https://<vip>:6443`. |
| `talosVersion` | yes | The Talos version contract the patches are written for, such as `v1.14`. |
| `kubernetesVersion` | yes | The Kubernetes version the base configuration is generated for. |

The result depends on the controller's Talos library as well as on Git; [decisions.md](decisions.md) entry 45 records what that means for a controller upgrade.
A directory that appears adds a node; until its address answers, the node is reported as `AwaitingNode` and skipped.
A directory that disappears removes the node from the set, and the controller leaves the node itself untouched.

## 2. node.yaml

| Field | Required | Meaning |
| :--- | :--- | :--- |
| `name` | yes | The node's Kubernetes Node name. |
| `role` | yes | `controlplane` or `worker`. |
| `address` | yes | Where the node's Talos API answers, as a host name or address with an optional port. Without a port, the Talos API's default, 50000, is used. |
| `zone` | no | A free-form label for the node's failure zone. |

## 3. machineconfig.yaml

The file is the node's complete machine configuration, in any layout Talos accepts: the single `v1alpha1` document, or the multi-document form Talos 1.14 generates.
It is not a patch.
After resolving its tokens, the controller loads it and validates it in strict mode for a metal installation, and a configuration that fails is reported and never applied.

## 4. Tokens

A secret-bearing field may hold a token instead of its value, so the file in Git holds no secret.

`${talos-secret:<path>}` stands for the value at `<path>` in `talos-secrets.yaml`, the bundle `talosctl gen secrets` writes, such as `${talos-secret:certs.os.key}`.
It must be the whole value of a field, and only the fields that Talos fills from the bundle may hold it.
`pkg/machineconfig/secretfields.go` lists them for both configuration layouts, including public certificates.
`Tokenize` in `pkg/machineconfig` replaces every such field of a configuration with its token.

`${bootstrap-secret:<group>.<key>}` stands for a value in `bootstrap-secrets.yaml`, such as a registry password.
It may sit anywhere inside a string, and the value is substituted as data, so YAML syntax inside a value does not change the document.

A token the controller cannot resolve is an error for that node; nothing is applied from a configuration with an unresolved token.

A configuration without tokens is accepted as it is.
Its secrets are then in Git in clear, and the repository has to be protected like any other store of cluster credentials.

## 5. The cluster Secret

A `TalosCluster` names, in `spec.secretsSecretRef`, a Secret in its own namespace with up to two keys:

| Key | Required | Content |
| :--- | :--- | :--- |
| `talos-secrets.yaml` | no | The cluster's secrets bundle, as `talosctl gen secrets` writes it. Without it, the controller reads a control plane's running configuration and derives the bundle in memory, as `talosctl gen secrets --from-controlplane-config` does; see below. |
| `bootstrap-secrets.yaml` | no | A mapping of groups to keys to string values, for `${bootstrap-secret:...}` tokens. |

The controller reads the Secret into memory only, and never writes a resolved value to a log, an event or status.

A Secret without `talos-secrets.yaml` makes the controller recover the bundle from the cluster itself.
It reads the active configuration of a control plane the set names, trying each in turn, and keeps the derived bundle in memory until the cluster's Talos credential changes.
The read needs `os:admin`, which the controller holds anyway to apply configuration, so leaving the key out adds no access and removes a stored copy of the cluster's keys.
When no control plane answers, `SourceReady` is `False` with the reason `TalosSecretsUnavailable` and nothing is applied.
The running cluster's keys then win over any in a composed configuration: changing a CA or key is a procedure of its own, not a rollout.

## 6. Producing the files

There are four ways to produce the layout.

1. **From patches.** `compose` reads one directory per node, holding `node.yaml` and Talos patch files applied in file name order, and writes the tokenized layout.
   It composes with a placeholder secrets bundle, so it needs no secret.

    ```bash
    compose --input-dir patches/<cluster> --output-dir clusters/<cluster>/talos \
            --cluster-name <cluster> --endpoint https://<vip>:6443 \
            --talos-version v1.14 --kubernetes-version 1.34.1
    ```

1. **As patches.** Write the patch layout of section 1.1 and let the controller compose it.
   The repository then shows the patches, and `DiffOnly` shows what they change on each node.
1. **From a running cluster.** Read each node's configuration with `talosctl get machineconfig v1alpha1 -o jsonpath={.spec}`, recover the bundle with `talosctl gen secrets --from-controlplane-config`, tokenize each configuration with `machineconfig.Tokenize`, and write `node.yaml` next to it.
   The end-to-end tests in `test/e2e` adopt their cluster this way.
1. **From your own tooling.** `pkg/machineconfig` exports `Compose`, `Tokenize`, `Resolve` and `LoadDir` for programs that write or check the layout.

Start a new `MachineConfigSet` in `DiffOnly` mode: it reports every difference between Git and the nodes and applies nothing until `spec.mode` is `Reconcile`.
