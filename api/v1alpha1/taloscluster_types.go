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

// KubernetesMode says whether the nodes of a Talos cluster run Kubernetes.
// +kubebuilder:validation:Enum=Enabled;None
type KubernetesMode string

const (
	// KubernetesEnabled is a cluster whose nodes run the kubelet.
	KubernetesEnabled KubernetesMode = "Enabled"
	// KubernetesNone is a set of Talos nodes that run neither the kubelet nor etcd.
	KubernetesNone KubernetesMode = "None"
)

// TalosClusterSpec describes how to reach one Talos cluster.
// +kubebuilder:validation:XValidation:rule="!(has(self.kubernetes) && self.kubernetes == 'None' && has(self.kubeconfigSecretRef))",message="kubeconfigSecretRef cannot be set when kubernetes is None"
type TalosClusterSpec struct {
	// TalosconfigSecretRef holds the mTLS client configuration for the Talos API.
	// The key defaults to "talosconfig".
	TalosconfigSecretRef SecretKeyReference `json:"talosconfigSecretRef"`

	// Context selects a context in the talosconfig. Empty means the current context.
	// +optional
	Context string `json:"context,omitempty"`

	// Kubernetes says whether the nodes run Kubernetes. With None the controller
	// calls no Kubernetes API for the cluster, neither cordons nor drains, checks
	// no etcd member, and takes node health from the Talos API alone: the
	// services and the containers Talos runs. It holds every change while a node
	// turns out to run the kubelet or etcd.
	// +kubebuilder:default=Enabled
	// +optional
	Kubernetes KubernetesMode `json:"kubernetes,omitempty"`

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
