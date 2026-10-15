package diff

import "strings"

// table maps a path prefix to its class. The longest matching prefix wins and
// any path without a match is Reboot. Keys are v1alpha1 dotted paths, or a
// document kind optionally followed by "/" and a dotted path within it.
//
// An entry is Live only when the Talos v1.14.1 source shows a controller that
// reconciles it on a running node. docs/reboot-classification.md names that
// controller for every entry. Explicit Reboot entries carve exceptions out of
// a Live prefix.
var table = map[string]Class{
	// Install settings act only on a node that is not yet installed.
	"machine.install":         Ignored,
	"UnattendedInstallConfig": Ignored,

	// v1alpha1, machine.
	"machine.certSANs":                     Live,
	"machine.controlPlane":                 Live,
	"machine.kubelet":                      Live,
	"machine.kubelet.registerWithFQDN":     Reboot,
	"machine.kubelet.skipNodeRegistration": Reboot,
	"machine.pods":                         Live,
	"machine.network":                      Live,
	"machine.time":                         Live,
	"machine.sysctls":                      Live,
	"machine.sysfs":                        Live,
	"machine.registries":                   Live,
	"machine.baseRuntimeSpecOverrides":     Live,
	"machine.udev":                         Live,
	"machine.logging":                      Live,
	"machine.seccompProfiles":              Live,
	"machine.nodeLabels":                   Live,
	"machine.nodeAnnotations":              Live,
	"machine.nodeTaints":                   Live,

	"machine.features.hostDNS":                  Live,
	"machine.features.kubePrism":                Live,
	"machine.features.kubernetesTalosAPIAccess": Live,
	"machine.features.nodeAddressSortAlgorithm": Live,
	"machine.features.stableHostname":           Live,

	// v1alpha1, cluster and root.
	"debug":                                  Live,
	"cluster.apiServer":                      Live,
	"cluster.controllerManager":              Live,
	"cluster.scheduler":                      Live,
	"cluster.discovery":                      Live,
	"cluster.allowSchedulingOnControlPlanes": Live,
	"cluster.allowSchedulingOnMasters":       Live,

	// Network documents.
	"BlackholeRouteConfig":       Live,
	"BondConfig":                 Live,
	"BridgeConfig":               Live,
	"DHCPv4Config":               Live,
	"DHCPv6Config":               Live,
	"DummyLinkConfig":            Live,
	"EthernetConfig":             Live,
	"HCloudVIPConfig":            Live,
	"HostnameConfig":             Live,
	"HTTPProbeConfig":            Live,
	"KubeSpanConfig":             Live,
	"KubeSpanEndpointsConfig":    Live,
	"Layer2VIPConfig":            Live,
	"LinkAliasConfig":            Live,
	"LinkConfig":                 Live,
	"NetworkDefaultActionConfig": Live,
	"NetworkRuleConfig":          Live,
	"ResolverConfig":             Live,
	"RoutingRuleConfig":          Live,
	"StaticHostConfig":           Live,
	"TCPProbeConfig":             Live,
	"TimeSyncConfig":             Live,
	"VLANConfig":                 Live,
	"VRFConfig":                  Live,
	"VethConfig":                 Live,
	"WireguardConfig":            Live,

	// Runtime, files and CRI documents.
	"CRIBaseRuntimeSpecConfig": Live,
	"CRICustomizationConfig":   Live,
	"EtcFileConfig":            Live,
	"EventSinkConfig":          Live,
	"ExtensionServiceConfig":   Live,
	"KmsgLogConfig":            Live,
	"OOMConfig":                Live,
	"RegistryAuthConfig":       Live,
	"RegistryMirrorConfig":     Live,
	"RegistryTLSConfig":        Live,
	"SysctlConfig":             Live,
	"SysfsConfig":              Live,
	"UdevRulesConfig":          Live,
	"WatchdogTimerConfig":      Live,

	// Cluster discovery.
	"DiscoveryServiceConfig": Live,

	// Kubernetes documents.
	"KubeAdmissionControlConfig":          Live,
	"KubeAPIServerConfig":                 Live,
	"KubeAuditPolicyConfig":               Live,
	"KubeAuthenticationConfig":            Live,
	"KubeAuthorizerConfig":                Live,
	"KubeControllerManagerConfig":         Live,
	"KubeCredentialProviderConfig":        Live,
	"KubeletConfig":                       Live,
	"KubeNodeConfig":                      Live,
	"KubeNodeConfig/registerWithFQDN":     Reboot,
	"KubeNodeConfig/skipNodeRegistration": Reboot,
	"KubePrismConfig":                     Live,
	"KubeSchedulerConfig":                 Live,
	"KubeStaticPodConfig":                 Live,
	"KubeTalosAPIAccessConfig":            Live,
}

// classify returns the class of a path within a document of the given kind.
func classify(kind, path string) Class {
	key := path
	if kind != v1alpha1Kind {
		key = kind
		if path != "" {
			key += "/" + path
		}
	}

	for key != "" {
		if c, ok := table[key]; ok {
			return c
		}

		i := strings.LastIndexAny(key, "./")
		if i < 0 {
			break
		}

		key = key[:i]
	}

	return Reboot
}

// worst returns the more disruptive of two classes.
func worst(a, b Class) Class {
	rank := map[Class]int{Ignored: 0, Live: 1, Reboot: 2}
	if rank[b] > rank[a] {
		return b
	}

	return a
}
