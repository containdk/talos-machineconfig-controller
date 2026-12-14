package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

func TestLoadCredentialsClusterSecretKeys(t *testing.T) {
	tests := []struct {
		name      string
		data      map[string][]byte
		wantErr   string
		bootstrap []byte
		noTalos   bool
	}{
		{
			name:      "both keys",
			data:      map[string][]byte{machineconfig.SecretKeyTalosSecrets: []byte("talos"), machineconfig.SecretKeyBootstrapSecrets: []byte("bootstrap")},
			bootstrap: []byte("bootstrap"),
		},
		{
			name: "no bootstrap secrets",
			data: map[string][]byte{machineconfig.SecretKeyTalosSecrets: []byte("talos")},
		},
		{
			name: "empty bootstrap secrets",
			data: map[string][]byte{machineconfig.SecretKeyTalosSecrets: []byte("talos"), machineconfig.SecretKeyBootstrapSecrets: {}},
		},
		{
			// The set reconciler recovers the bundle from a control plane.
			name:      "no talos secrets",
			data:      map[string][]byte{machineconfig.SecretKeyBootstrapSecrets: []byte("bootstrap")},
			bootstrap: []byte("bootstrap"),
			noTalos:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithObjects(
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "talosconfig"},
					Data:       map[string][]byte{"talosconfig": []byte("talosconfig")},
				},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "secrets"}, Data: tt.data},
			).Build()
			tc := &v1alpha1.TalosCluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "c1"},
				Spec: v1alpha1.TalosClusterSpec{
					TalosconfigSecretRef: v1alpha1.SecretKeyReference{Name: "talosconfig"},
					SecretsSecretRef:     v1alpha1.LocalObjectReference{Name: "secrets"},
				},
			}

			cr, err := loadCredentials(t.Context(), c, tc, true)
			if tt.wantErr != "" {
				var ce *credentialError
				require.True(t, errors.As(err, &ce), "credential error, got %v", err)
				assert.Equal(t, ce.Reason, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.noTalos {
				assert.Empty(t, cr.Secrets.TalosSecrets)
			} else {
				assert.Equal(t, string(cr.Secrets.TalosSecrets), "talos")
			}
			assert.Equal(t, string(cr.Secrets.BootstrapSecrets), string(tt.bootstrap))
		})
	}
}
