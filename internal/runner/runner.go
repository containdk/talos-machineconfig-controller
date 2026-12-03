// Package runner runs long Talos operations, such as an installer pull or an
// install, outside the reconcile that starts them. The reconcile records the
// operation's intent in status, starts it here, and reads its result in a
// later reconcile. The runner belongs to the elected leader: it stops every
// operation when the manager stops it, and the manager does so on the loss of
// leadership.
package runner

import (
	"context"
	"errors"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
)

// ErrBusy means an operation for the same set, node and action runs under
// another intent. Two operations of one kind never run on a node at once.
var ErrBusy = errors.New("another operation of this kind is running on the node")

// ErrStopped means the runner was stopped, as on the loss of leadership.
var ErrStopped = errors.New("operation runner stopped")

// Key identifies an operation: the set and node it acts for, the action, and
// the intent it was issued under, such as the time and attempt in status.
type Key struct {
	Set    types.NamespacedName
	Node   string
	Action string
	Intent string
}

type slot struct {
	set    types.NamespacedName
	node   string
	action string
}

func (k Key) slot() slot { return slot{k.Set, k.Node, k.Action} }

// Op is the work of one operation.
type Op struct {
	// Run does the work. It reports progress through progress and must
	// return once ctx is done.
	Run func(ctx context.Context, progress func(string)) error
	// Heartbeat, when set, runs every HeartbeatEvery while Run does, such as
	// a renewal of a lease the operation needs.
	Heartbeat      func(ctx context.Context)
	HeartbeatEvery time.Duration
}

// State is what is known of an operation.
type State struct {
	Key       Key
	StartedAt time.Time
	// Progress is the last line Run reported.
	Progress string
	// Done is set once Run returned, with its error in Err.
	Done bool
	Err  error
}

type job struct {
	state  State
	cancel context.CancelFunc
}

// Runner runs operations, at most one per set, node and action.
type Runner struct {
	clock  clock.WithTicker
	onDone func(Key)

	mu      sync.Mutex
	base    context.Context
	stop    context.CancelFunc
	stopped bool
	jobs    map[slot]*job
	wg      sync.WaitGroup
}

// Option configures a Runner.
type Option func(*Runner)

// WithClock replaces the clock the heartbeats and start times use.
func WithClock(c clock.WithTicker) Option { return func(r *Runner) { r.clock = c } }

// WithOnDone calls fn with the key of every operation that returns, such as
// to queue a reconcile of its set. fn must not block.
func WithOnDone(fn func(Key)) Option { return func(r *Runner) { r.onDone = fn } }

// New returns a runner that accepts operations at once.
func New(opts ...Option) *Runner {
	r := &Runner{clock: clock.RealClock{}, onDone: func(Key) {}, jobs: map[slot]*job{}}
	for _, o := range opts {
		o(r)
	}
	r.base, r.stop = context.WithCancel(context.Background())
	return r
}

// Start blocks until ctx is done, then stops the runner. It makes the runner
// a manager runnable, so the manager stops it with the reconcilers.
func (r *Runner) Start(ctx context.Context) error {
	<-ctx.Done()
	r.Stop()
	return nil
}

// NeedLeaderElection keeps the runner with the reconcilers that feed it.
func (r *Runner) NeedLeaderElection() bool { return true }

// Stop cancels every operation and waits until each has returned. Later
// calls to Run fail with ErrStopped.
func (r *Runner) Stop() {
	r.mu.Lock()
	r.stopped = true
	r.stop()
	r.mu.Unlock()
	r.wg.Wait()
}

// Run starts op under key, unless an operation with the same key is known,
// running or finished and not yet forgotten; it then does nothing. An
// operation of the same set, node and action under another intent fails the
// call with ErrBusy while it runs, and is replaced once it has finished.
func (r *Runner) Run(key Key, op Op) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return ErrStopped
	}
	if j, ok := r.jobs[key.slot()]; ok {
		switch {
		case j.state.Key == key:
			return nil
		case !j.state.Done:
			return ErrBusy
		}
	}
	ctx, cancel := context.WithCancel(r.base)
	j := &job{state: State{Key: key, StartedAt: r.clock.Now()}, cancel: cancel}
	r.jobs[key.slot()] = j
	r.wg.Add(1)
	go r.run(ctx, j, op)
	return nil
}

func (r *Runner) run(ctx context.Context, j *job, op Op) {
	defer r.wg.Done()
	defer j.cancel()
	beat := make(chan struct{})
	if op.Heartbeat != nil && op.HeartbeatEvery > 0 {
		t := r.clock.NewTicker(op.HeartbeatEvery)
		go func() {
			defer close(beat)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C():
					op.Heartbeat(ctx)
				}
			}
		}()
	} else {
		close(beat)
	}

	err := op.Run(ctx, func(line string) {
		r.mu.Lock()
		j.state.Progress = line
		r.mu.Unlock()
	})
	j.cancel()
	<-beat

	r.mu.Lock()
	j.state.Done, j.state.Err = true, err
	key := j.state.Key
	r.mu.Unlock()
	r.onDone(key)
}

// Lookup returns the operation of the set, node and action, if one is known.
func (r *Runner) Lookup(set types.NamespacedName, node, action string) (State, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[slot{set, node, action}]
	if !ok {
		return State{}, false
	}
	return j.state, true
}

// List returns every operation known for the set.
func (r *Runner) List(set types.NamespacedName) []State {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []State
	for s, j := range r.jobs {
		if s.set == set {
			out = append(out, j.state)
		}
	}
	return out
}

// Forget drops a finished operation once its result is recorded. A running
// one stays.
func (r *Runner) Forget(key Key) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if j, ok := r.jobs[key.slot()]; ok && j.state.Key == key && j.state.Done {
		delete(r.jobs, key.slot())
	}
}

// CancelSet cancels and drops every operation of the set, as when the set is
// deleted. It does not wait for them to return.
func (r *Runner) CancelSet(set types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for s, j := range r.jobs {
		if s.set == set {
			j.cancel()
			delete(r.jobs, s)
		}
	}
}
