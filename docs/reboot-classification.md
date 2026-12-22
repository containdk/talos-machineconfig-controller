# Reboot classification

The controller decides for itself whether a configuration change takes effect on a running node, needs a reboot, or has no effect at all. This document records how `internal/diff` makes that decision, which Talos code justifies each entry, and how to change the table.

## 1. Why the controller classifies

Talos v1.14.1 does not report whether a change needs a reboot. In `internal/app/machined/internal/server/v1alpha1/v1alpha1_server.go`, `ApplyConfiguration` rejects `REBOOT` on an installed node, rewrites `AUTO` to `NO_REBOOT`, and in `NO_REBOOT` persists the configuration and activates it whatever it contains. A dry run returns only a text diff.

A change that Talos reads only at boot is therefore accepted and then silently waits for the next reboot. Classifying such a change as live is the failure to avoid: the node would report the new configuration while running the old one. Every path that is not in the table is classified `Reboot`.

## 2. How configurations are compared

1. Both configurations are loaded with `configloader` without validation, so that whatever the node holds can always be compared.
1. Each document is keyed by kind and, for named documents, name. The legacy root document has kind `v1alpha1`.
1. Each document is re-encoded with the Talos encoder, comments and examples disabled, and decoded into a generic tree. Formatting, key order, comments and examples disappear here.
1. Nil values, empty maps and empty lists are removed, so an omitted field and an empty one compare equal.
1. Defaults are not applied. Talos persists the document as applied and returns it unchanged, so the two sides are compared as written. A field set explicitly to its default value on one side only is reported as a change, classified like any other change to that field.
1. The trees are walked together. Maps with field-name keys are descended. Lists, scalars and maps holding free-form keys, such as `sysctls`, `extraArgs`, `nodeLabels` or registry `mirrors`, are leaves, so a changed sysctl reports `machine.sysctls` and never the sysctl name. A subtree present on one side only is walked to its leaves, so that a `Live` prefix cannot hide a `Reboot` entry beneath it.
1. A document present on one side only is reported once, as `Kind` or `Kind[name]`, with the most disruptive class among its fields and the document itself.

Paths for the `v1alpha1` document are bare, as in `machine.network.interfaces`. Other documents are prefixed with the kind, the name in brackets if the document has one, and a slash, as in `KubeletConfig/extraArgs` or `VolumeConfig[EPHEMERAL]/mount.secure`. Paths never include values. Parse errors are reported as `diff.ErrParse` without the underlying message, because YAML errors can quote the offending value.

## 3. Lookup

The table in `internal/diff/classify.go` maps a prefix to a class. The lookup key is the `v1alpha1` path, or the kind followed by `/` and the path for other documents, with the document name left out. The longest matching prefix wins, where a prefix ends at a `.` or `/`. A key with no match is `Reboot`.

## 4. Ignored entries

| Prefix | Justification |
| :--- | :--- |
| `machine.install` | Read only by the install sequence in `internal/app/machined/pkg/runtime/v1alpha1/v1alpha1_sequencer.go` and `v1alpha1_sequencer_tasks.go`, which runs on a node that is not installed, and by upgrades that pass their own image. Still applied, because tuppr reads `machine.install.image` from the node. |
| `UnattendedInstallConfig` | `internal/app/machined/pkg/controllers/runtime/unattended_install.go` returns early with the installed phase when the node is already installed. Still applied, because tuppr reads `installer.image` from this document before `machine.install.image`. |

An installer image whose tag names another Talos version than the node's active configuration, at `machine.install.image` or `UnattendedInstallConfig/installer.image`, is classified `Upgrade` instead, ranked above `Reboot`.
The comparison sees two configurations, not the node, so the controller turns `Upgrade` back into `Ignored` for a node that already runs the version the image names.
`Upgrade` does not count as a reboot in the comparison; under `talosUpgrade: Controller` the rollout plans the upgrade from the node's version, see [operations.md](operations.md) section 11.

A change to `TrustedRootsConfig` documents that leaves the set of certificates across all of them unchanged, such as a rename or a split, is `Ignored`.
`secrets/trusted_roots.go` writes one bundle from the certificates of every such document, so the bundle's content stays the same; see [decisions.md](decisions.md) entry 46.

A Kubernetes component image whose tag names another version than the node's active configuration, or that one side names and the other does not, is classified `KubernetesVersion`, ranked above `Live` and below `Reboot`.
The paths are `machine.kubelet.image`, `cluster.apiServer.image`, `cluster.controllerManager.image` and `cluster.scheduler.image`, and `image` in the `KubeletConfig`, `KubeAPIServerConfig`, `KubeControllerManagerConfig` and `KubeSchedulerConfig` documents.
Talos applies such a change live: `k8s/kubelet_service.go` restarts the kubelet and `k8s/control_plane_static_pod.go` re-renders the static pods.
It is not left to the live path because the order matters: the [version skew policy](https://kubernetes.io/releases/version-skew-policy/) allows no kubelet, controller manager or scheduler newer than an API server it reaches, and a live change reaches each node on its own.
The rollout does not read the class; it plans from the versions, see [decisions.md](decisions.md) entries 22 and 31.
Every other field under those prefixes, and an image of another repository with the same version, stays `Live`: it restarts the component on the version it runs, which needs no order and no approval.

## 5. Live entries in the v1alpha1 document

Controller paths are relative to `internal/app/machined/pkg/controllers/` in the Talos v1.14.1 source unless stated otherwise.

| Prefix | Justification |
| :--- | :--- |
| `debug` | `internal/app/machined/pkg/runtime/v1alpha2/v1alpha2_controller.go` watches the machine configuration and calls `updateConsoleLoggingConfig` on each update. |
| `machine.certSANs` | `secrets/root.go` feeds the API certificate SANs; apid serves certificates through a provider that picks up new ones (`internal/app/apid/pkg/provider/provider.go`). |
| `machine.controlPlane` | `k8s/control_plane.go` derives the controller manager and scheduler configuration, rendered into static pods by `k8s/control_plane_static_pod.go`. |
| `machine.kubelet` | `k8s/kubelet_config.go` builds the kubelet configuration; `k8s/kubelet_service.go` rewrites its files and stops and starts the kubelet on every change. |
| `machine.pods` | `k8s/static_pod_config.go` turns them into static pods served to the kubelet. |
| `machine.network` | The network controllers (`network/address_config.go`, `link_config.go`, `route_config.go`, `hostname_config.go`, `resolver_config.go`, `static_host.go`, `operator_config.go`, `operator_vip_config.go` and others) and `kubespan/config.go` reconcile continuously. |
| `machine.time` | `network/timeserver_config.go` and `time/sync.go` read the configuration on every change. |
| `machine.sysctls`, `machine.sysfs` | `runtime/kernel_param_config.go` produces the parameters and `runtime/kernel_param_spec.go` writes them, resetting removed ones to their defaults. |
| `machine.registries`, `machine.baseRuntimeSpecOverrides` | `cri/registries_config.go` and `cri/runtime_spec_config.go` feed `files/cri_config.go` and `files/cri_base_runtime_spec.go`; `cri/service.go` restarts the CRI when either file changes. |
| `machine.udev` | `files/udev.go` rewrites the rules and runs `udevadm control --reload` and `udevadm trigger`. |
| `machine.logging` | `v1alpha2_controller.go` calls `updateLoggingConfig` with the destinations on each configuration update. |
| `machine.seccompProfiles` | `cri/seccomp_profile.go` writes the profiles; they are read when a pod starts. |
| `machine.nodeLabels`, `machine.nodeAnnotations`, `machine.nodeTaints` | `k8s/node_label_spec.go`, `node_annotation_spec.go` and `node_taint_spec.go`, applied to the Node object by `k8s/node_apply.go`. |
| `machine.features.hostDNS` | `network/hostdns_config.go`. |
| `machine.features.kubePrism` | `k8s/kubeprism_config.go`, with the kubelet kubeconfig in `secrets/kubelet.go`. |
| `machine.features.kubernetesTalosAPIAccess` | `kubeaccess/config.go`. |
| `machine.features.nodeAddressSortAlgorithm` | `network/node_address_sort_algorithm.go`. |
| `machine.features.stableHostname` | Mapped to the automatic hostname mode in machinery `config/types/v1alpha1/v1alpha1_network_bridge.go` and applied by `network/hostname_config.go`. |
| `cluster.apiServer`, `cluster.controllerManager`, `cluster.scheduler` | `k8s/control_plane.go` and `k8s/control_plane_static_pod.go` re-render the static pods; API server certificate SANs are reissued by `secrets/root.go`. |
| `cluster.discovery` | `cluster/config.go`. |
| `cluster.allowSchedulingOnControlPlanes`, `cluster.allowSchedulingOnMasters` | Become the control-plane taint in machinery `v1alpha1_k8s_bridge.go`, applied by `k8s/node_taint_spec.go`. |

Exceptions under a live prefix, classified `Reboot`:

| Prefix | Reason |
| :--- | :--- |
| `machine.kubelet.registerWithFQDN` | Changes the node name (`k8s/nodename.go`), so the kubelet registers a different Node. |
| `machine.kubelet.skipNodeRegistration` | Not traced to a safe runtime path. |

## 6. Live entries for other documents

| Kind | Justification |
| :--- | :--- |
| `BlackholeRouteConfig`, `BondConfig`, `BridgeConfig`, `DHCPv4Config`, `DHCPv6Config`, `DummyLinkConfig`, `EthernetConfig`, `HCloudVIPConfig`, `HostnameConfig`, `HTTPProbeConfig`, `Layer2VIPConfig`, `LinkAliasConfig`, `LinkConfig`, `NetworkDefaultActionConfig`, `NetworkRuleConfig`, `ResolverConfig`, `RoutingRuleConfig`, `StaticHostConfig`, `TCPProbeConfig`, `TimeSyncConfig`, `VLANConfig`, `VRFConfig`, `VethConfig`, `WireguardConfig` | The `network/*_config.go` controllers, `network/nftables_chain_config.go` for the rules, `network/probe_config.go` for probes, and `time/sync.go` for time sync. |
| `KubeSpanConfig`, `KubeSpanEndpointsConfig` | `kubespan/config.go`. |
| `SysctlConfig`, `SysfsConfig` | `runtime/kernel_param_config.go`, which merges these with the `v1alpha1` fields. |
| `KmsgLogConfig` | `runtime/kmsg_log_config.go`; `runtime/kmsg_log.go` redelivers to the new destinations. |
| `EventSinkConfig` | `runtime/events_sink_config.go`. |
| `WatchdogTimerConfig` | `runtime/watchdog_timer_config.go` and `runtime/watchdog_timer.go`, which close and reopen the device. |
| `ExtensionServiceConfig` | `runtime/extension_service_config.go`; `runtime/extension_service.go` restarts the service when its configuration changes. |
| `UdevRulesConfig` | `files/udev.go`, as for `machine.udev`. |
| `OOMConfig` | `runtime/oom.go` reads the trigger on each change. |
| `EtcFileConfig` | `files/etc_file_config.go` renders into `/etc` through `files/etcfile.go`. |
| `RegistryMirrorConfig`, `RegistryAuthConfig`, `RegistryTLSConfig`, `CRICustomizationConfig`, `CRIBaseRuntimeSpecConfig` | As for `machine.registries`: `cri/service.go` restarts the CRI when its configuration changes. |
| `ContainerConfig` | `containers/config.go` turns each document into a `ContainerSpec` on every configuration change; `containers/instance.go` replaces the instance when what it runs changes, and `containers/runtime.go` stops and starts it. Checked in Talos v1.14.8 and v1.15.0-rc.0. |
| `InlineDataVolumeConfig` | `files/inline_data_volume.go` renders the files again on every configuration change. New in Talos 1.15, checked in v1.15.0-rc.0. |
| `DiscoveryServiceConfig` | `cluster/config.go`. |
| `KubeletConfig`, `KubeCredentialProviderConfig` | `k8s/kubelet_config.go` and the kubelet restart in `k8s/kubelet_service.go`. |
| `KubeAPIServerConfig`, `KubeControllerManagerConfig`, `KubeSchedulerConfig`, `KubeAdmissionControlConfig`, `KubeAuditPolicyConfig`, `KubeAuthenticationConfig`, `KubeAuthorizerConfig` | `k8s/control_plane.go` and the static pods in `k8s/control_plane_static_pod.go`. |
| `KubeStaticPodConfig` | `k8s/static_pod_config.go`. |
| `KubeTalosAPIAccessConfig` | `kubeaccess/config.go`. |
| `KubePrismConfig` | `k8s/kubeprism_config.go` and `secrets/kubelet.go`. |
| `KubeNodeConfig` | Labels, annotations and taints through `k8s/node_*_spec.go`, the node IP through `k8s/nodeip_config.go`. `KubeNodeConfig/registerWithFQDN` and `KubeNodeConfig/skipNodeRegistration` are `Reboot`, as in section 5. |

## 7. Reboot by design and uncertain entries

These are `Reboot` because the source shows they are read at boot or not reconciled at all. A reboot does not always deliver them either; see the notes.

- `cluster.etcd`: the etcd service reads its spec once when it starts (`internal/app/machined/pkg/system/services/etcd.go`), and nothing restarts it on a change.
- `machine.files`: written by a boot task in `v1alpha1_sequencer_tasks.go`. The Talos integration test `TestApplyDryRun` uses it as its example of a change that needs a reboot.
- `machine.type`: `TestApplyNoReboot` shows Talos rejects a type change without a reboot.
- `machine.kernel`, `KernelModuleConfig`: `runtime/kernel_module_spec.go` loads modules but never unloads them, so removal and parameter changes wait for a boot.
- `machine.disks`, `machine.systemDiskEncryption`, `VolumeConfig`, `UserVolumeConfig`, `RawVolumeConfig`, `SwapVolumeConfig`, `ExistingVolumeConfig`, `ExternalVolumeConfig`, `LVMVolumeGroupConfig`, `LVMLogicalVolumeConfig`, `RAIDArrayConfig`, `ZswapConfig`: the block controllers provision new volumes at runtime, but do not reformat, resize or re-encrypt existing ones.
- `cluster.proxy`, `cluster.coreDNS`, `cluster.network.cni`, `cluster.extraManifests`, `cluster.inlineManifests`, `cluster.externalCloudProvider`, and the `KubeProxyConfig`, `KubeCoreDNSConfig`, `KubeFlannelCNIConfig`, `KubeInlineManifestConfig` and `KubeExternalManifestConfig` documents: `k8s/manifest_apply.go` only creates objects that do not exist yet. A change to an existing object is applied neither live nor by a reboot; it needs `talosctl upgrade-k8s` or a component. `Reboot` stops the controller from reporting it as done; a fourth class would describe it better.
- `cluster.network`, `cluster.controlPlane`, `cluster.clusterName`, `KubeNetworkConfig`, `KubeClusterConfig`: consumed by many controllers at once, and a change reshapes the cluster rather than the node.
- `machine.ca`, `machine.acceptedCAs`, `machine.token`, `cluster.ca`, `cluster.acceptedCAs`, `cluster.aggregatorCA`, `cluster.serviceAccount`, `cluster.secret`, `cluster.id`, `cluster.token`, the encryption secrets, `KubeAPIServerCAConfig`, `KubeAggregatorCAConfig`, `KubeServiceAccountConfig`, `KubeEtcdEncryptionConfig`, `DiscoveryIdentityConfig`: the secrets controllers regenerate from them, but a CA or key rotation needs a planned procedure, not a live apply.

Uncertain: plausibly reconciled at runtime, but not traced far enough to classify `Live`.

- `machine.env`, `EnvironmentConfig`: `runtime/environment.go` updates a resource, but services read the environment when they start.
- `TrustedRootsConfig`: `secrets/trusted_roots.go` rewrites the bundle, but processes that loaded it earlier keep the old roots. A change that keeps the same certificates is `Ignored`, section 4.
- `machine.features.rbac`, `machine.features.apidCheckExtKeyUsage`, `machine.features.diskQuotaSupport`, `machine.features.imageCache`, `ImageCacheConfig`.
- `BGPInstanceConfig` (`network/bgp_instance_config.go`), `SideroLinkConfig` (`siderolink/config.go`), `PCIDriverRebindConfig` (`hardware/pci_driver_rebind_config.go`), `SecurityProfileConfig`, `ImageVerificationConfig`, `FilesystemScrubConfig`, `FilesystemTrimConfig`.
- `machine.kubelet.skipNodeRegistration`, `KubeNodeConfig/skipNodeRegistration`.
- `persist`.
- `cluster.adminKubeconfig`: read only when an admin kubeconfig is generated, so it is probably `Ignored`.

## 8. Extending the table

1. Find the controller that reads the field in the Talos source for the target version, under `internal/app/machined/pkg/controllers/`. Follow its output resource to the code that acts on it: a file written and re-read, a service restarted, a kernel or netlink call. A controller that only updates a resource that a service reads at start does not make the field `Live`.
1. Add the prefix to `table` in `internal/diff/classify.go`, as a `v1alpha1` path or as `Kind` or `Kind/path`. Use the longest prefix that is true; add a `Reboot` entry beneath a `Live` prefix for any exception.
1. Add a row to section 5 or 6 with the file path, or move an entry out of section 7.
1. Add a case to `TestClassify` in `internal/diff/compare_test.go`.
1. A Talos release that moves a Kubernetes component image to another path needs the path in `kubernetesImages` in `internal/diff/classify.go`, in `pkg/machineconfig/version.go`, and in `internal/kubeupgrade`.
1. On a Talos upgrade, look for new document kinds in `pkg/machinery/config/types` and new fields in the `v1alpha1` types. They are `Reboot` until reviewed, which is safe but may ask for reboots that are not needed.
