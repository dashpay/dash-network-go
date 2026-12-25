package managed

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/dashpay/dash-network-go/internal/node"
)

const (
	// A host gives itself a minute to remove images (worker.py, retire) and
	// answers within seconds; this bounds one that does not answer.
	retireTimeout = 2 * time.Minute
	// All hosts together: how long retiring may hold the fleet's claim after
	// the operation is complete.
	retireWindow = 10 * time.Minute
)

// retire has every host the plan pinned images for remove the images that
// earlier upgrades left there. Nothing else removes them: a replacement takes
// an image out of service and leaves it on the disk, and a node that is
// upgraded often fills its disk with versions nothing runs.
//
// It is called once the operation is complete and journaled so, and it cannot
// change that: it returns nothing, and what a host did or did not do is a
// progress line. A host that refuses has removed nothing ("left in place").
// One that could not be reached, or did not answer in time, is "not
// confirmed": closing the connection does not stop a host that had started,
// which then finishes within its own minute. The host decides what goes: never
// an image a container uses, never one this upgrade put in service or took
// out of it, never one no registry can give back.
//
// Hosts are asked up to sixteen at a time, whatever the plan's rollout
// concurrency: no service is touched. The fleet's claim is held meanwhile, so
// the next plan waits for it, for at most retireWindow.
//
// Only a plan made under this recipe retires. One made under the preceding
// recipe (recipeAccepted) is completed without it: the next upgrade removes
// what it left.
func (r Runner) retire(ctx context.Context, p Plan) {
	if p.Operation != "upgrade" || p.Recipe != RecipeDigest() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, retireWindow)
	defer cancel()
	jobs := make(chan Request, len(p.Snapshot.Fleet.Targets))
	for _, t := range p.Snapshot.Fleet.Targets {
		if len(p.Images[t.Name]) == 0 {
			continue
		}
		q := request(p.Snapshot.Fleet, t, "retire")
		q.Pins = p.Images[t.Name]
		q.Operation = p.Operation
		q.OperationID = p.ID
		jobs <- q
	}
	close(jobs)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		lines []string
	)
	for range min(stagingConcurrency, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for q := range jobs {
				line := "managed images " + q.Target.Name + ": " + r.retireHost(ctx, q)
				mu.Lock()
				lines = append(lines, line)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	// Progress stays on the calling goroutine, as for staging.
	sort.Strings(lines)
	for _, line := range lines {
		r.report(line)
	}
}

func (r Runner) retireHost(ctx context.Context, q Request) string {
	ctx, cancel := context.WithTimeout(ctx, retireTimeout)
	defer cancel()
	o, err := r.Remote.Call(ctx, q)
	var refused *workerError
	switch {
	case errors.As(err, &refused):
		return "left in place: " + node.SafeError(err)
	case err != nil:
		return "not confirmed: " + node.SafeError(err)
	case o.Retired == nil:
		return "not confirmed: the host did not say what it removed"
	}
	return fmt.Sprintf("%d removed, %d left, about %d MB freed", o.Retired.Images, o.Retired.Left, o.Retired.FreedBytes>>20)
}
