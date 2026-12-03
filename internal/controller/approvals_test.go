package controller

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

func TestApprovalRecordsRoundTrip(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	recs := []rollout.ApprovalRecord{{Digest: d, Run: "2", ID: "again"}, {Digest: d, Run: "1"}}
	enc := encodeApprovals(recs)
	assert.Equal(t, approvalHeader+"\n"+d+" 2 again\n"+d+" 1\n", string(enc))
	got, err := decodeApprovals(string(enc))
	require.NoError(t, err)
	assert.Equal(t, recs, got)

	empty, err := decodeApprovals(string(encodeApprovals(nil)))
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestApprovalRecordsRefuseForeignValues(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	for name, v := range map[string]string{
		"another tool's value": "hello",
		"empty":                "",
		"a malformed digest":   approvalHeader + "\nsha256:xyz 1\n",
		"a malformed run":      approvalHeader + "\n" + d + " soon\n",
		"a malformed ID":       approvalHeader + "\n" + d + " 1 -x\n",
		"extra fields":         approvalHeader + "\n" + d + " 1 a b\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeApprovals(v)
			assert.ErrorIs(t, err, errForeignMeta)
		})
	}
}

func TestRecordApprovalKeepsNewestRecords(t *testing.T) {
	f := newFakeTalos()
	f.nodes[workerAddr] = syncedNode("cfg", "boot")
	cl := &fakeTalosClient{f: f}
	d := "sha256:" + strings.Repeat("b", 64)
	for i := range maxApprovalRecords + 2 {
		require.NoError(t, recordApproval(t.Context(), cl, workerAddr, rollout.ApprovalRecord{Digest: d, Run: string(rune('0' + i))}))
	}
	writes := f.metaWrites
	require.NoError(t, recordApproval(t.Context(), cl, workerAddr, rollout.ApprovalRecord{Digest: d, Run: "9"}))
	assert.Equal(t, writes, f.metaWrites, "a record the node holds is not written again")

	var o rollout.Observation
	assert.Empty(t, readApprovals(t.Context(), cl, workerAddr, &o))
	require.Len(t, o.ApprovalRecords, maxApprovalRecords)
	assert.Equal(t, "9", o.ApprovalRecords[0].Run, "newest first")
	assert.Equal(t, "2", o.ApprovalRecords[maxApprovalRecords-1].Run)
}
