package talos

import (
	"context"
	"fmt"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
)

// ProgressFunc receives a one-line description of a streamed call's progress.
// The line never carries configuration content.
type ProgressFunc func(line string)

type progressKey struct{}

// WithProgress returns a context under which PullImage and Upgrade report the
// progress Talos streams to fn. The calls are the same without it.
func WithProgress(ctx context.Context, fn ProgressFunc) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

// ReportProgress reports line to the function WithProgress put in ctx, if any.
// Fakes of Client use it to stream progress as the real client does.
func ReportProgress(ctx context.Context, line string) { progressFrom(ctx)(line) }

func progressFrom(ctx context.Context) ProgressFunc {
	if fn, ok := ctx.Value(progressKey{}).(ProgressFunc); ok && fn != nil {
		return fn
	}
	return func(string) {}
}

// pullProgress sums the per-layer progress of an image pull. Talos streams
// one layer at a time, each with its own offset and total.
type pullProgress struct {
	layers map[string][2]int64
}

func (p *pullProgress) add(pp *machineapi.ImageServicePullProgress) string {
	if p.layers == nil {
		p.layers = map[string][2]int64{}
	}
	lp := pp.GetProgress()
	p.layers[pp.GetLayerId()] = [2]int64{lp.GetOffset(), lp.GetTotal()}
	var offset, total int64
	for _, l := range p.layers {
		offset += l[0]
		total += l[1]
	}
	const mib = 1 << 20
	return fmt.Sprintf("pulled %d of %d MiB in %d layers", offset/mib, total/mib, len(p.layers))
}
