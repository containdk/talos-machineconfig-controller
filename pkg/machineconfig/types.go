// Package machineconfig is the contract between whatever writes machine
// configuration into Git and the controller that applies it. docs/contract.md
// describes it for people writing that configuration by other means.
//
// It owns the on-disk layout, the token grammar, the list of secret-bearing
// fields, tokenization and resolution, and composition from patches.
package machineconfig

import "errors"

// Layout of one cluster's directory, under the path a MachineConfigSet names:
//
//	<path>/<node>/machineconfig.yaml
//	<path>/<node>/node.yaml
//
// or the patch layout, which LoadDir composes; see ClusterFile.
const (
	// MachineConfigFile is the complete, tokenized machine configuration of a node.
	MachineConfigFile = "machineconfig.yaml"
	// NodeFile describes the node, see Node.
	NodeFile = "node.yaml"
)

// Role of a node.
type Role string

const (
	RoleControlPlane Role = "controlplane"
	RoleWorker       Role = "worker"
)

// Node is the content of node.yaml.
type Node struct {
	// Name is the node name, equal to its Kubernetes Node name.
	Name string `json:"name"`
	Role Role   `json:"role"`
	Zone string `json:"zone,omitempty"`
	// Address is where the node's Talos API (apid) answers.
	Address string `json:"address"`
}

// NodeConfig is one node directory as read from the repository.
type NodeConfig struct {
	Node Node
	// Tokenized is machineconfig.yaml as committed: no secret values, only tokens.
	Tokenized []byte
}

// Secrets are the two files the controller reads from the cluster Secret.
type Secrets struct {
	// TalosSecrets is talos-secrets.yaml, the bundle `talosctl gen secrets` writes.
	TalosSecrets []byte
	// BootstrapSecrets is bootstrap-secrets.yaml, groups of key/value pairs.
	BootstrapSecrets []byte
}

// Secret keys in the cluster Secret.
//
//nolint:gosec // G101: key names, not credentials.
const (
	SecretKeyTalosSecrets     = "talos-secrets.yaml"
	SecretKeyBootstrapSecrets = "bootstrap-secrets.yaml"
)

// ComposeOptions are the inputs to Compose. None of them is secret: the secrets
// bundle given to the pipeline is the placeholder bundle.
type ComposeOptions struct {
	ClusterName       string
	Endpoint          string // https://<vip>:6443
	Role              Role
	TalosVersion      string // contract version, such as v1.14
	KubernetesVersion string
	// SecretsBundle is a talos-secrets.yaml. Use PlaceholderSecrets for the Git copy.
	SecretsBundle []byte
	// Patches in apply order, each a YAML document set (strategic merge or v1alpha1 documents).
	Patches [][]byte
}

var (
	// ErrUnresolvedToken is returned when a token remains after resolution.
	ErrUnresolvedToken = errors.New("unresolved token in machine configuration")
	// ErrResolvedInvalid is returned when the resolved configuration fails
	// validation. The error names the document kind and, where it is safe,
	// the field and rule of each problem; it never carries a configuration
	// value, since the validator's messages can quote secrets.
	ErrResolvedInvalid = errors.New("the resolved machine configuration fails validation")
)
