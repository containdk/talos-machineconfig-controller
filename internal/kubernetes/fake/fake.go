// Package fake is an in-memory kubernetes.Cluster and kubernetes.Factory for
// tests of the packages that drive a rollout.
package fake

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
)

// Method names for SetError and the call log.
const (
	MethodNode             = "Node"
	MethodUnavailableNodes = "UnavailableNodes"
	MethodAPIServer        = "APIServer"
	MethodCordon           = "Cordon"
	MethodUncordon         = "Uncordon"
	MethodDrainStep        = "DrainStep"
	MethodRunChecks        = "RunChecks"
)

// Call is one recorded call. Node is empty for calls without a node.
type Call struct {
	Method string
	Node   string
}

// Cluster is an in-memory kubernetes.Cluster. The zero value is not usable;
// use NewCluster.
type Cluster struct {
	mu        sync.Mutex
	nodes     map[string]kubernetes.NodeState
	apiServer map[string]kubernetes.APIServerState
	pods      map[string][]string
	blocked   map[string][]string
	migrating map[string][]string
	errs      map[string]error
	checks    func(v1alpha1.HealthCheck) kubernetes.CheckResult
	calls     []Call
}

var _ kubernetes.Cluster = (*Cluster)(nil)

// NewCluster returns an empty cluster whose checks all pass.
func NewCluster() *Cluster {
	return &Cluster{
		nodes:     map[string]kubernetes.NodeState{},
		apiServer: map[string]kubernetes.APIServerState{},
		pods:      map[string][]string{},
		blocked:   map[string][]string{},
		migrating: map[string][]string{},
		errs:      map[string]error{},
	}
}

// SetNode adds or replaces a node. Exists is always set.
func (c *Cluster) SetNode(name string, s kubernetes.NodeState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s.Exists = true
	s.Problems = slices.Clone(s.Problems)
	c.nodes[name] = s
}

// DeleteNode removes a node.
func (c *Cluster) DeleteNode(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.nodes, name)
}

// SetAPIServerReady sets whether APIServer reports the node's API server
// ready. A node it was never called for reports false.
func (c *Cluster) SetAPIServerReady(node string, ready bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.apiServer[node]
	s.Ready = ready
	c.apiServer[node] = s
}

// SetAPIServerVersion sets the version APIServer reports for the node. A node
// it was never called for reports "".
func (c *Cluster) SetAPIServerVersion(node, version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.apiServer[node]
	s.Version = version
	c.apiServer[node] = s
}

// SetPods replaces the node's queue of pods to evict. Each DrainStep removes one.
func (c *Cluster) SetPods(node string, pods ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pods[node] = clone(pods)
}

// SetBlocked sets the pods whose eviction is refused on the node. They are
// reported in BlockedBy, count in Remaining and stay until cleared with no
// arguments. While any are set, the pod queue does not advance.
func (c *Cluster) SetBlocked(node string, blockedBy ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.blocked[node] = clone(blockedBy)
}

// SetMigrating sets the pods reported as migrating on the node. They count in
// Remaining until cleared with no arguments, but do not stop the queue.
func (c *Cluster) SetMigrating(node string, pods ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.migrating[node] = clone(pods)
}

// SetError makes every later call of method fail with err, until set to nil.
func (c *Cluster) SetError(method string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		delete(c.errs, method)
		return
	}
	c.errs[method] = err
}

// SetChecks sets how RunChecks answers each check. Nil means every check passes.
func (c *Cluster) SetChecks(fn func(v1alpha1.HealthCheck) kubernetes.CheckResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks = fn
}

// SetCheckResult makes every check return passed and message.
func (c *Cluster) SetCheckResult(passed bool, message string) {
	c.SetChecks(func(h v1alpha1.HealthCheck) kubernetes.CheckResult {
		return kubernetes.CheckResult{Check: CheckName(h), Passed: passed, Message: message}
	})
}

// CheckName is the Check field the fake reports for a check.
func CheckName(h v1alpha1.HealthCheck) string {
	if h.Name != "" {
		return h.Kind + "/" + h.Name
	}
	return h.Kind
}

// Calls returns a copy of the call log.
func (c *Cluster) Calls() []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

// CallCount counts the recorded calls of method.
func (c *Cluster) CallCount(method string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, call := range c.calls {
		if call.Method == method {
			n++
		}
	}
	return n
}

// NodeState returns the node as the fake holds it, without logging a call.
func (c *Cluster) NodeState(name string) kubernetes.NodeState {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.nodes[name]
	s.Problems = slices.Clone(s.Problems)
	return s
}

// begin logs the call and returns the injected error. The caller holds mu.
func (c *Cluster) begin(method, node string) error {
	c.calls = append(c.calls, Call{Method: method, Node: node})
	return c.errs[method]
}

func (c *Cluster) Node(_ context.Context, name string) (kubernetes.NodeState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(MethodNode, name); err != nil {
		return kubernetes.NodeState{}, err
	}
	s := c.nodes[name]
	s.Problems = slices.Clone(s.Problems)
	return s, nil
}

func (c *Cluster) UnavailableNodes(context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(MethodUnavailableNodes, ""); err != nil {
		return nil, err
	}
	var out []string
	for name, s := range c.nodes {
		if !s.Ready || s.Unschedulable {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (c *Cluster) APIServer(_ context.Context, name string) (kubernetes.APIServerState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(MethodAPIServer, name); err != nil {
		return kubernetes.APIServerState{}, err
	}
	return c.apiServer[name], nil
}

func (c *Cluster) Cordon(_ context.Context, name string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(MethodCordon, name); err != nil {
		return false, err
	}
	s, ok := c.nodes[name]
	if !ok {
		return false, fmt.Errorf("node %s not found", name)
	}
	was := s.Unschedulable
	s.Unschedulable = true
	c.nodes[name] = s
	return was, nil
}

func (c *Cluster) Uncordon(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(MethodUncordon, name); err != nil {
		return err
	}
	s, ok := c.nodes[name]
	if !ok {
		return fmt.Errorf("node %s not found", name)
	}
	s.Unschedulable = false
	c.nodes[name] = s
	return nil
}

func (c *Cluster) DrainStep(_ context.Context, name string) (kubernetes.DrainResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(MethodDrainStep, name); err != nil {
		return kubernetes.DrainResult{}, err
	}
	blocked := c.blocked[name]
	if len(blocked) == 0 && len(c.pods[name]) > 0 {
		c.pods[name] = c.pods[name][1:]
	}
	res := kubernetes.DrainResult{
		Remaining: len(c.pods[name]) + len(blocked) + len(c.migrating[name]),
		BlockedBy: slices.Clone(blocked),
		Migrating: slices.Clone(c.migrating[name]),
	}
	res.Done = res.Remaining == 0
	return res, nil
}

// Pods returns the node's remaining pod queue.
func (c *Cluster) Pods(node string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.pods[node])
}

func (c *Cluster) RunChecks(_ context.Context, checks []v1alpha1.HealthCheck) ([]kubernetes.CheckResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(MethodRunChecks, ""); err != nil {
		return nil, err
	}
	out := make([]kubernetes.CheckResult, 0, len(checks))
	for _, h := range checks {
		if c.checks != nil {
			out = append(out, c.checks(h))
			continue
		}
		out = append(out, kubernetes.CheckResult{Check: CheckName(h), Passed: true})
	}
	return out, nil
}

// Factory is an in-memory kubernetes.Factory. It returns the cluster
// registered for a kubeconfig, or Default when none is.
type Factory struct {
	mu       sync.Mutex
	clusters map[string]*Cluster
	err      error
	requests [][]byte

	// Default answers kubeconfigs with no registered cluster.
	Default *Cluster
}

var _ kubernetes.Factory = (*Factory)(nil)

// NewFactory returns a factory that answers every kubeconfig with def.
func NewFactory(def *Cluster) *Factory {
	return &Factory{clusters: map[string]*Cluster{}, Default: def}
}

// Set registers c for kubeconfig. A nil kubeconfig is the in-cluster config.
func (f *Factory) Set(kubeconfig []byte, c *Cluster) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clusters == nil {
		f.clusters = map[string]*Cluster{}
	}
	f.clusters[key(kubeconfig)] = c
}

// SetError makes New fail with err until set to nil.
func (f *Factory) SetError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Requests returns the kubeconfigs New was called with, nil for in-cluster.
func (f *Factory) Requests() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]byte, len(f.requests))
	for i, r := range f.requests {
		out[i] = slices.Clone(r)
	}
	return out
}

func (f *Factory) New(_ context.Context, kubeconfig []byte) (kubernetes.Cluster, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, slices.Clone(kubeconfig))
	if f.err != nil {
		return nil, f.err
	}
	if c, ok := f.clusters[key(kubeconfig)]; ok {
		return c, nil
	}
	if f.Default != nil {
		return f.Default, nil
	}
	return nil, fmt.Errorf("no fake cluster for kubeconfig %q", kubeconfig)
}

// clone returns nil for an empty slice, as the real Cluster leaves empty
// results nil.
func clone(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return slices.Clone(s)
}

// key separates nil (in-cluster) from an empty kubeconfig.
func key(kubeconfig []byte) string {
	if kubeconfig == nil {
		return "\x00in-cluster"
	}
	return "kubeconfig:" + string(kubeconfig)
}
