package fleet

import (
	"context"
	"fmt"
	"time"
)

// Wait blocks until no worker of the plan's deployed units has settings from
// before the last change, reporting progress, or until limit has passed.
// Workers that are not running count too: RunPod can still start them.
func (a *Applier) Wait(ctx context.Context, p *Plan, every, limit time.Duration) error {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("gave up after %s", limit))
	defer cancel()
	for _, s := range p.Steps {
		if s.Action != Update && s.Action != Keep {
			continue
		}
		if err := a.waitFor(ctx, s, every); err != nil {
			return fmt.Errorf("%s: waiting for workers with old settings to go: %w", s.Unit, err)
		}
	}
	return nil
}

func (a *Applier) waitFor(ctx context.Context, s Step, every time.Duration) error {
	last := ""
	say := func(text string) {
		if text != last {
			a.Logf("%s: %s", s.Unit, text)
			last = text
		}
	}
	// Two clean answers in a row, in case the first came before RunPod had
	// marked the workers.
	for clean := 0; ; {
		w, err := a.Client.ListWorkers(ctx, s.EndpointID)
		if err != nil {
			clean = 0
			if ctx.Err() == nil {
				say(fmt.Sprintf("cannot list workers, trying again: %v", err))
			}
		} else {
			stale := 0
			for _, worker := range w.Workers {
				if worker.IsStale {
					stale++
				}
			}
			if stale == 0 {
				if clean++; clean == 2 {
					say("no worker has old settings")
					return nil
				}
			} else {
				clean = 0
				say(fmt.Sprintf("%d of %d workers still have old settings", stale, len(w.Workers)))
			}
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(every):
		}
	}
}
