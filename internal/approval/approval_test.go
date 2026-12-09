package approval

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

const (
	digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	older  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func waiting() *v1alpha1.MachineConfigSet {
	return &v1alpha1.MachineConfigSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "talos-system", Name: "workload", Generation: 3},
		Spec: v1alpha1.MachineConfigSetSpec{
			ClusterRef: v1alpha1.LocalObjectReference{Name: "workload"},
			Rollout:    v1alpha1.RolloutPolicy{RebootPolicy: v1alpha1.RebootPolicyManual},
		},
		Status: v1alpha1.MachineConfigSetStatus{
			ObservedGeneration: 3,
			Conditions: []metav1.Condition{{
				Type: v1alpha1.ConditionApprovalRequired, Status: metav1.ConditionTrue, Reason: "AwaitingApproval",
				Message: "approve rollout digest " + digest + " in spec.rollout.approvedReboot.digest to reboot cp-1",
			}},
			Rollout: &v1alpha1.RolloutStatus{
				Revision: "main@sha1:abc", Digest: digest, Phase: v1alpha1.RolloutAwaitingApproval, RequiresReboot: true,
			},
			Nodes: []v1alpha1.NodeStatus{
				{
					Name: "cp-1", Role: "controlplane", Phase: v1alpha1.NodeAwaitingApproval,
					RebootPaths: []string{"machine.install.image"}, TalosVersion: "v1.13.4",
					LastAction: &v1alpha1.NodeAction{Type: string(rollout.ActionDryRun), Attempt: 1, Acknowledged: true},
					Upgrade:    &v1alpha1.UpgradeStatus{From: "v1.13.4", To: "v1.14.1", Pulled: true},
					Message:    "the Talos upgrade from v1.13.4 to v1.14.1 needs a reboot; approve rollout digest " + digest,
				},
				{
					Name: "worker-1", Role: "worker", Phase: v1alpha1.NodePending, TalosVersion: "v1.13.4",
					Upgrade: &v1alpha1.UpgradeStatus{From: "v1.13.4", To: "v1.14.1"},
				},
			},
		},
	}
}

func TestNewID(t *testing.T) {
	id := NewID(time.Date(2026, 12, 9, 15, 4, 5, 0, time.FixedZone("x", 3600)))
	assert.Equal(t, "20261209T140405Z", id)
	assert.Regexp(t, idPattern, id)
}

func TestFor(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*v1alpha1.MachineConfigSet)
		id      string
		nothing string
	}{
		{name: "awaiting approval", id: "change-1"},
		{
			name: "an older approval in spec",
			mutate: func(s *v1alpha1.MachineConfigSet) {
				s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: older, ID: "change-0"}
			},
			id: "change-1",
		},
		{
			name: "the approval in spec was used by another run",
			mutate: func(s *v1alpha1.MachineConfigSet) {
				s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest, ID: "change-0"}
				s.Status.Conditions[0].Reason = rollout.ReasonApprovalUsed
			},
			id: "change-1",
		},
		{
			name: "the ID in spec was used by another run",
			mutate: func(s *v1alpha1.MachineConfigSet) {
				s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest, ID: "change-1"}
				s.Status.Conditions[0].Reason = rollout.ReasonApprovalUsed
			},
			id:      "change-1",
			nothing: `already used the approval with ID "change-1"`,
		},
		{
			name: "the ID was claimed by this rollout",
			mutate: func(s *v1alpha1.MachineConfigSet) {
				s.Status.Rollout.Approval = &v1alpha1.ApprovalClaim{Digest: digest, ID: "change-1", Run: "42"}
			},
			id:      "change-1",
			nothing: "run 42 of rollout " + digest + ` already used the approval with ID "change-1"`,
		},
		{
			name: "already approved",
			mutate: func(s *v1alpha1.MachineConfigSet) {
				s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest}
			},
			id:      "change-1",
			nothing: "spec.rollout.approvedReboot already approves rollout",
		},
		{
			name: "already approved by annotation",
			mutate: func(s *v1alpha1.MachineConfigSet) {
				s.Annotations = map[string]string{v1alpha1.AnnotationApproveReboot: digest + "/urgent"}
			},
			id:      "change-1",
			nothing: "the talos.netic.dk/approve-reboot annotation already approves",
		},
		{
			name:    "no rollout",
			mutate:  func(s *v1alpha1.MachineConfigSet) { s.Status.Rollout = nil },
			id:      "change-1",
			nothing: "the set has no rollout",
		},
		{
			name:    "progressing",
			mutate:  func(s *v1alpha1.MachineConfigSet) { s.Status.Rollout.Phase = v1alpha1.RolloutProgressing },
			id:      "change-1",
			nothing: "is Progressing, not AwaitingApproval",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := waiting()
			if tt.mutate != nil {
				tt.mutate(set)
			}
			a, err := For(set, tt.id)
			if tt.nothing != "" {
				require.ErrorIs(t, err, ErrNothingToApprove)
				assert.Contains(t, err.Error(), tt.nothing)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, v1alpha1.RebootApproval{Digest: digest, ID: tt.id}, a)
		})
	}
}

func TestForRejectsInvalidID(t *testing.T) {
	_, err := For(waiting(), "-bad id")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNothingToApprove)
}

func TestWrite(t *testing.T) {
	a := v1alpha1.RebootApproval{Digest: digest, ID: "change-1"}
	tests := []struct {
		name string
		out  Output
		want string
	}{
		{
			name: "approval",
			out:  Output{Format: FormatApproval},
			want: "approvedReboot:\n  digest: " + digest + "\n  id: change-1\n",
		},
		{
			name: "json patch",
			out:  Output{Format: FormatJSONPatch, PatchPath: "/talos/approvedReboot"},
			want: `[{"op":"add","path":"/talos/approvedReboot","value":{"digest":"` + digest + `","id":"change-1"}}]` + "\n",
		},
		{
			name: "conductor patch",
			out:  Output{Format: FormatConductorPatch, Cluster: "a/b~c"},
			want: `[{"op":"add","path":"/clusters/a~1b~0c/spec/values/local/clusterType/talosConfig/approvedReboot","value":{"digest":"` + digest + `","id":"change-1"}}]` + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b bytes.Buffer
			require.NoError(t, Write(&b, a, tt.out))
			assert.Equal(t, tt.want, b.String())
		})
	}
}

func TestWriteRefuses(t *testing.T) {
	a := v1alpha1.RebootApproval{Digest: digest, ID: "change-1"}
	for _, o := range []Output{
		{Format: "toml"},
		{Format: FormatJSONPatch},
		{Format: FormatConductorPatch},
	} {
		assert.Error(t, Write(&bytes.Buffer{}, a, o), o.Format)
	}
}

func TestWriteSummary(t *testing.T) {
	set := waiting()
	set.Status.Rollout.KubernetesStep = v1alpha1.KubernetesStepAPIServer
	set.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: older, ID: "change-0"}
	var b bytes.Buffer
	require.NoError(t, WriteSummary(&b, set))
	out := b.String()
	for _, want := range []string{
		"MachineConfigSet: talos-system/workload",
		"Cluster:          workload",
		"Rollout digest:   " + digest,
		"Phase:            AwaitingApproval",
		"ApprovalRequired: True, AwaitingApproval: approve rollout digest " + digest,
		"In effect:        spec.rollout.approvedReboot, digest " + older + ` with ID "change-0"`,
		"Kubernetes steps: [APIServer] -> ControllerManagerScheduler -> Kubelet -> Configuration",
	} {
		assert.Contains(t, out, want)
	}
	lines := strings.Split(out, "\n")
	var cp, worker string
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "cp-1 "):
			cp = l
		case strings.HasPrefix(l, "worker-1 "):
			worker = l
		}
	}
	assert.Regexp(t, `^cp-1\s+controlplane\s+AwaitingApproval\s+v1\.13\.4 -> v1\.14\.1\s+pulled\s+passed\s+machine\.install\.image\s+the Talos upgrade`, cp)
	assert.Regexp(t, `^worker-1\s+worker\s+Pending\s+v1\.13\.4 -> v1\.14\.1\s+not pulled\s+-\s+-\s+-$`, worker)
	assert.NotContains(t, out, "observed generation")
}

func TestWriteSummaryStaleAndEmpty(t *testing.T) {
	set := waiting()
	set.Generation = 4
	set.Status.Rollout = nil
	var b bytes.Buffer
	require.NoError(t, WriteSummary(&b, set))
	assert.Contains(t, b.String(), "observed generation 3 of 4")
	assert.Contains(t, b.String(), "Rollout:          none")
}
