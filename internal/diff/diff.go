// Package diff compares a node's desired and actual machine configuration and
// classifies each changed path as live, ignored or needing a reboot.
//
// Talos 1.14 does no classification itself: AUTO is rewritten to NO_REBOOT, and
// NO_REBOOT persists and activates any configuration. A change Talos picks up
// only at boot is silently deferred. This package is therefore the only thing
// standing between a Git change and an unannounced reboot requirement.
package diff

// Class of a changed path.
type Class string

const (
	// Live changes take effect on a running node.
	Live Class = "Live"
	// Reboot changes take effect only after a reboot. Unknown paths are Reboot.
	Reboot Class = "Reboot"
	// Ignored changes have no effect on an installed node, such as machine.install.
	// They are still applied, because tuppr reads the installer image from the node.
	Ignored Class = "Ignored"
	// Upgrade is an installer image whose tag names another Talos version.
	// Applying it changes nothing on the node; the node needs a Talos upgrade
	// to that version. It ranks above Reboot. It does not count as Reboot:
	// whether a node needs the upgrade depends on the version it runs, which
	// the comparison of two configurations cannot know.
	Upgrade Class = "Upgrade"
	// KubernetesVersion is a Kubernetes component image whose tag names
	// another version. Talos would apply it live, restarting the component
	// on the new version, so the rollout orders and approves it instead of
	// applying it as a Live change. It ranks above Live and below Reboot.
	KubernetesVersion Class = "KubernetesVersion"
)

// Change is one differing path. Path never includes a value.
type Change struct {
	// Path is a dotted path, prefixed by the document kind for non-v1alpha1
	// documents, such as "machine.network.interfaces" or "KubeletConfig/maxPods".
	Path  string
	Class Class
}

// Result of comparing two configurations.
type Result struct {
	Changes []Change
}

// InSync reports whether the configurations are equal after normalisation.
func (r Result) InSync() bool { return len(r.Changes) == 0 }

// RequiresReboot reports whether any change is classified Reboot.
func (r Result) RequiresReboot() bool {
	for _, c := range r.Changes {
		if c.Class == Reboot {
			return true
		}
	}
	return false
}

// RequiresUpgrade reports whether any change is classified Upgrade.
func (r Result) RequiresUpgrade() bool {
	for _, c := range r.Changes {
		if c.Class == Upgrade {
			return true
		}
	}
	return false
}

// RebootPaths returns the paths classified Reboot, at most limit.
func (r Result) RebootPaths(limit int) []string {
	var out []string
	for _, c := range r.Changes {
		if c.Class == Reboot && len(out) < limit {
			out = append(out, c.Path)
		}
	}
	return out
}
