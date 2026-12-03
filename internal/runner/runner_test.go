package runner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
)

var testSet = types.NamespacedName{Namespace: "ns", Name: "set"}

func key(intent string) Key {
	return Key{Set: testSet, Node: "w1", Action: "Upgrade", Intent: intent}
}

// blocking returns an op that reports start, then blocks until release is
// closed or its context is done.
func blocking(started chan<- struct{}, release <-chan struct{}) Op {
	return Op{Run: func(ctx context.Context, progress func(string)) error {
		progress("installing")
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
}

func waitDone(t *testing.T, r *Runner, k Key) State {
	t.Helper()
	var st State
	require.Eventually(t, func() bool {
		var ok bool
		st, ok = r.Lookup(k.Set, k.Node, k.Action)
		return ok && st.Done
	}, 5*time.Second, time.Millisecond)
	return st
}

func TestRunReportsProgressAndResult(t *testing.T) {
	done := make(chan Key, 1)
	r := New(WithOnDone(func(k Key) { done <- k }))
	defer r.Stop()
	started, release := make(chan struct{}), make(chan struct{})

	require.NoError(t, r.Run(key("1"), blocking(started, release)))
	<-started
	st, ok := r.Lookup(testSet, "w1", "Upgrade")
	require.True(t, ok)
	assert.False(t, st.Done)
	assert.Equal(t, "installing", st.Progress)

	close(release)
	assert.Equal(t, key("1"), <-done)
	st = waitDone(t, r, key("1"))
	require.NoError(t, st.Err)

	r.Forget(key("1"))
	_, ok = r.Lookup(testSet, "w1", "Upgrade")
	assert.False(t, ok)
}

func TestRunIsIdempotentPerKeyAndExclusivePerSlot(t *testing.T) {
	r := New()
	defer r.Stop()
	var runs atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	op := blocking(started, release)
	counted := Op{Run: func(ctx context.Context, p func(string)) error { runs.Add(1); return op.Run(ctx, p) }}

	require.NoError(t, r.Run(key("1"), counted))
	<-started
	require.NoError(t, r.Run(key("1"), counted), "the same intent again is a no-op")
	require.ErrorIs(t, r.Run(key("2"), counted), ErrBusy, "another intent waits for the running one")
	close(release)
	waitDone(t, r, key("1"))
	assert.Equal(t, int32(1), runs.Load())

	require.NoError(t, r.Run(key("1"), counted), "a finished result is kept until forgotten")
	assert.Equal(t, int32(1), runs.Load())

	again := make(chan struct{})
	require.NoError(t, r.Run(key("2"), Op{Run: func(context.Context, func(string)) error { close(again); return nil }}),
		"a finished operation is replaced by a new intent")
	<-again
	waitDone(t, r, key("2"))
}

func TestHeartbeatRunsWhileTheOperationRuns(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC))
	r := New(WithClock(clk))
	defer r.Stop()
	var beats atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	op := blocking(started, release)
	op.Heartbeat = func(context.Context) { beats.Add(1) }
	op.HeartbeatEvery = 5 * time.Minute

	require.NoError(t, r.Run(key("1"), op))
	<-started
	require.Eventually(t, clk.HasWaiters, time.Second, time.Millisecond)
	for i := 1; i <= 6; i++ {
		clk.Step(5 * time.Minute)
		require.Eventually(t, func() bool { return beats.Load() == int32(i) }, time.Second, time.Millisecond,
			"beat %d after %s", i, time.Duration(i)*5*time.Minute)
	}

	close(release)
	waitDone(t, r, key("1"))
	clk.Step(time.Hour)
	time.Sleep(10 * time.Millisecond)
	assert.Equal(t, int32(6), beats.Load(), "no heartbeat after the operation returned")
}

func TestStopCancelsAndWaits(t *testing.T) {
	r := New()
	started := make(chan struct{})
	returned := make(chan error, 1)
	require.NoError(t, r.Run(key("1"), Op{Run: func(ctx context.Context, _ func(string)) error {
		close(started)
		<-ctx.Done()
		returned <- ctx.Err()
		return ctx.Err()
	}}))
	<-started

	r.Stop()
	select {
	case err := <-returned:
		assert.ErrorIs(t, err, context.Canceled)
	default:
		t.Fatal("Stop returned before the operation did")
	}
	assert.ErrorIs(t, r.Run(key("2"), Op{Run: func(context.Context, func(string)) error { return nil }}), ErrStopped)
}

func TestStartStopsWhenTheManagerStops(t *testing.T) {
	r := New()
	started := make(chan struct{})
	require.NoError(t, r.Run(key("1"), Op{Run: func(ctx context.Context, _ func(string)) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}))
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error)
	go func() { stopped <- r.Start(ctx) }()
	cancel()
	require.NoError(t, <-stopped)
	st, ok := r.Lookup(testSet, "w1", "Upgrade")
	require.True(t, ok)
	assert.True(t, st.Done)
	assert.True(t, errors.Is(st.Err, context.Canceled))
	assert.True(t, r.NeedLeaderElection())
}

func TestCancelSet(t *testing.T) {
	r := New()
	defer r.Stop()
	started := make(chan struct{})
	ctxErr := make(chan error, 1)
	require.NoError(t, r.Run(key("1"), Op{Run: func(ctx context.Context, _ func(string)) error {
		close(started)
		<-ctx.Done()
		ctxErr <- ctx.Err()
		return ctx.Err()
	}}))
	<-started
	other := Key{Set: types.NamespacedName{Namespace: "ns", Name: "other"}, Node: "w1", Action: "Upgrade", Intent: "1"}
	require.NoError(t, r.Run(other, Op{Run: func(context.Context, func(string)) error { return nil }}))

	r.CancelSet(testSet)
	assert.ErrorIs(t, <-ctxErr, context.Canceled)
	assert.Empty(t, r.List(testSet))
	assert.Len(t, r.List(other.Set), 1)
}
