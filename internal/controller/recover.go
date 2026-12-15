package controller

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/types"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// ReasonTalosSecretsUnavailable is the SourceReady reason when the cluster
// Secret holds no talos-secrets.yaml and no control plane gave a
// configuration to recover it from.
const ReasonTalosSecretsUnavailable = "TalosSecretsUnavailable"

// clusterSecrets gives the secrets that resolve a set's configurations. When
// the cluster Secret holds no talos-secrets.yaml, the bundle is recovered from
// a control plane among the nodes being resolved.
type clusterSecrets struct {
	given   machineconfig.Secrets
	recover func(ctx context.Context, nodes []machineconfig.NodeConfig) ([]byte, error)
}

func (s *clusterSecrets) forNodes(ctx context.Context, nodes []machineconfig.NodeConfig) (machineconfig.Secrets, error) {
	if len(s.given.TalosSecrets) > 0 || s.recover == nil {
		return s.given, nil
	}
	b, err := s.recover(ctx, nodes)
	if err != nil {
		return machineconfig.Secrets{}, err
	}
	return machineconfig.Secrets{TalosSecrets: b, BootstrapSecrets: s.given.BootstrapSecrets}, nil
}

// clusterSecrets returns the secrets of tc for this reconcile.
func (r *MachineConfigSetReconciler) clusterSecrets(set *v1alpha1.MachineConfigSet, tc *v1alpha1.TalosCluster, creds *credentials) *clusterSecrets {
	key := types.NamespacedName{Namespace: tc.Namespace, Name: tc.Name}
	previous := map[string]string{}
	for _, n := range set.Status.Nodes {
		previous[n.Name] = n.Address
	}
	return &clusterSecrets{
		given: creds.Secrets,
		recover: func(ctx context.Context, nodes []machineconfig.NodeConfig) ([]byte, error) {
			return r.recoverSecrets(ctx, key, tc, creds, nodes, previous)
		},
	}
}

// recoverSecrets derives talos-secrets.yaml from the running configuration of
// the first control plane that answers. The bundle is kept in memory for the
// credential version and never written anywhere.
func (r *MachineConfigSetReconciler) recoverSecrets(ctx context.Context, key types.NamespacedName, tc *v1alpha1.TalosCluster, creds *credentials, nodes []machineconfig.NodeConfig, previous map[string]string) ([]byte, error) {
	if b := r.clients.bundle(key, creds.TalosVersion); b != nil {
		return b, nil
	}
	unavailable := func(msg string, cause error) error {
		return &conditionError{
			Reason:  ReasonTalosSecretsUnavailable,
			Message: fmt.Sprintf("Secret %s has no %s, and %s", tc.Spec.SecretsSecretRef.Name, machineconfig.SecretKeyTalosSecrets, msg),
			Source:  true,
			Retry:   cause,
		}
	}

	tcl, err := r.clients.talosClient(ctx, r.Talos, key, creds, tc.Spec.Context)
	if err != nil {
		return nil, unavailable(fmt.Sprintf("the Talos client failed: %v", err), err)
	}
	var tried int
	var last error
	for _, n := range nodes {
		if n.Node.Role != machineconfig.RoleControlPlane {
			continue
		}
		addrs := []string{n.Node.Address}
		if p := previous[n.Node.Name]; p != "" && p != n.Node.Address {
			addrs = append(addrs, p)
		}
		for _, addr := range addrs {
			tried++
			cfg, err := tcl.MachineConfig(ctx, addr)
			if err != nil {
				last = fmt.Errorf("%s: %w", n.Node.Name, err)
				continue
			}
			b, err := r.RecoverSecrets(cfg)
			if err != nil {
				last = fmt.Errorf("%s: %w", n.Node.Name, err)
				continue
			}
			r.clients.setBundle(key, creds.TalosVersion, b)
			return b, nil
		}
	}
	if tried == 0 {
		return nil, &conditionError{
			Reason:       ReasonTalosSecretsUnavailable,
			Message:      fmt.Sprintf("Secret %s has no %s, and the set names no control plane to recover it from", tc.Spec.SecretsSecretRef.Name, machineconfig.SecretKeyTalosSecrets),
			Source:       true,
			RequeueAfter: waitInterval,
		}
	}
	return nil, unavailable(fmt.Sprintf("no control plane gave a configuration to recover it from (last: %v)", last), last)
}
