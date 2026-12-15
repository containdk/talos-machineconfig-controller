package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SecretKeyReference names a key in a Secret in the referencing object's namespace.
type SecretKeyReference struct {
	// Name of the Secret.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key in the Secret. Each field that uses this type documents its default.
	// +optional
	Key string `json:"key,omitempty"`
}

// LocalObjectReference names an object in the referencing object's namespace.
type LocalObjectReference struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// DisruptionBudget limits how many nodes of a cluster may be unavailable at once,
// counting nodes that were already unavailable before a rollout started.
type DisruptionBudget struct {
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxUnavailable int32 `json:"maxUnavailable,omitempty"`
}

// TalosClusterSpec describes how to reach one Talos cluster.
type TalosClusterSpec struct {
	// TalosconfigSecretRef holds the mTLS client configuration for the Talos API.
	// The key defaults to "talosconfig".
	TalosconfigSecretRef SecretKeyReference `json:"talosconfigSecretRef"`

	// Context selects a context in the talosconfig. Empty means the current context.
	// +optional
	Context string `json:"context,omitempty"`

	// KubeconfigSecretRef holds a kubeconfig for the cluster's Kubernetes API.
	// The key defaults to "kubeconfig". Omit it for the cluster the controller runs in.
	// +optional
	KubeconfigSecretRef *SecretKeyReference `json:"kubeconfigSecretRef,omitempty"`

	// SecretsSecretRef names a Secret whose keys resolve the tokens in the machine
	// configuration: "talos-secrets.yaml" and, when the configuration uses
	// bootstrap-secret tokens, "bootstrap-secrets.yaml". Without
	// "talos-secrets.yaml" the controller recovers the bundle in memory from a
	// running control plane, with the cluster's Talos credential.
	SecretsSecretRef LocalObjectReference `json:"secretsSecretRef"`

	// DisruptionBudget limits concurrent unavailability across all rollouts targeting the cluster.
	// +optional
	DisruptionBudget DisruptionBudget `json:"disruptionBudget,omitempty"`
}

// TalosClusterStatus reports connectivity to the cluster.
type TalosClusterStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// TalosCluster is a Talos cluster whose machine configuration this controller manages.
type TalosCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TalosClusterSpec   `json:"spec,omitempty"`
	Status TalosClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TalosClusterList is a list of TalosCluster.
type TalosClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TalosCluster `json:"items"`
}
