package rollout

import (
	"fmt"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/compatibility"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/imageref"
)

// upgradeRefusal returns why the controller must not upgrade a node to the
// Talos version its configuration names, with the pause reason, or "" when
// the upgrade may go ahead. It runs before any installer is pulled.
func (d *decider) upgradeRefusal(n *v1alpha1.NodeStatus, obs Observation) (reason, msg string) {
	dn := d.desiredNode(n.Name)
	if imageref.Parse(dn.Installer).Digest == "" {
		return ReasonInstallerNotPinned, fmt.Sprintf("the installer %s names no digest; the controller upgrades Talos only to an installer pinned as <repository>:<tag>@<digest>", dn.Installer)
	}
	if msg := talosStepProblem(obs.TalosVersion, dn.TalosVersion); msg != "" {
		return ReasonUnsupportedVersionStep, msg
	}
	if msg := d.kubernetesSupport(n, obs, true); msg != "" {
		return ReasonUnsupportedKubernetes, msg
	}
	return "", ""
}

// talosStepProblem returns why Talos cannot go from have to want in one
// upgrade, or "". want is newer than have.
//
// Talos's own matrix lets an upgrade skip a minor release, such as 1.12 to
// 1.14. The controller does not: Sidero's upgrade notes and migrations are
// written per minor, and a skipped one is not tested by anyone.
func talosStepProblem(have, want string) string {
	h, okh := parseVersion(have)
	w, okw := parseVersion(want)
	if okh && okw && h[0] == w[0] && w[1] > h[1]+1 {
		skipped := make([]string, 0, w[1]-h[1]-1)
		for m := h[1] + 1; m < w[1]; m++ {
			skipped = append(skipped, fmt.Sprintf("%d.%d", h[0], m))
		}
		return fmt.Sprintf("node runs Talos %s and the configuration names %s, which skips Talos %s; upgrade through each minor release",
			have, want, strings.Join(skipped, ", "))
	}
	target, err := parseTalos(want)
	if err != nil {
		return fmt.Sprintf("Talos %s does not parse: %v", want, err)
	}
	host, err := parseTalos(have)
	if err != nil {
		return fmt.Sprintf("Talos %s does not parse: %v", have, err)
	}
	if !knownTalos(target) {
		return fmt.Sprintf("node runs Talos %s and the configuration names %s, which the Talos support matrix the controller is built with does not know; upgrade the controller first", have, want)
	}
	if err := target.UpgradeableFrom(host); err != nil {
		return fmt.Sprintf("Talos refuses the upgrade from %s to %s: %v", have, want, err)
	}
	return ""
}

// kubernetesSupport returns why a Kubernetes version the node would run is
// outside what its target Talos release supports, naming both, or "". The
// target is the version the configuration names, else the one the node runs.
// With upgrade set, the versions the node runs now count too: the node boots
// the new Talos with them before its new configuration applies.
//
// A Talos release the support matrix does not know holds nothing here. An
// upgrade to one is refused by talosStepProblem; a node that another tool
// took there is not this check's to stop.
func (d *decider) kubernetesSupport(n *v1alpha1.NodeStatus, obs Observation, upgrade bool) string {
	dn := d.desiredNode(n.Name)
	talos := dn.TalosVersion
	if talos == "" {
		talos = obs.TalosVersion
	}
	target, err := parseTalos(talos)
	if err != nil || !knownTalos(target) {
		return ""
	}
	type named struct{ what, version string }
	var versions []named
	for _, cv := range dn.Kubernetes {
		versions = append(versions, named{"the configuration names " + cv.Component, cv.Version})
	}
	if upgrade {
		versions = append(versions, named{"the kubelet runs", obs.KubeletVersion}, named{"the API server runs", obs.APIServerVersion})
	}
	var problems []string
	seen := map[string]bool{}
	for _, v := range versions {
		if v.version == "" {
			continue
		}
		k, err := compatibility.ParseKubernetesVersion(v.version)
		if err != nil {
			continue
		}
		// The components usually share one version; it is named once.
		if err := k.SupportedWith(target); err != nil && !seen[err.Error()] {
			seen[err.Error()] = true
			problems = append(problems, fmt.Sprintf("%s %s: %v", v.what, v.version, err))
		}
	}
	if len(problems) == 0 {
		return ""
	}
	return fmt.Sprintf("Kubernetes and Talos %s do not fit: %s", talos, strings.Join(problems, "; "))
}

func parseTalos(v string) (*compatibility.TalosVersion, error) {
	return compatibility.ParseTalosVersion(&machine.VersionInfo{Tag: v})
}

// knownTalos reports whether the support matrix of the Talos machinery this
// controller is built with covers v's minor release. Every known release can
// be upgraded to from itself, and an unknown one from nothing.
func knownTalos(v *compatibility.TalosVersion) bool {
	return v.UpgradeableFrom(v) == nil
}
