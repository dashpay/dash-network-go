package managed

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/dashpay/dash-network-go/internal/node"
)

// A host answers within seconds; the bound is for one that does not answer.
const retireTimeout = 3 * time.Minute

// retire has every host an upgrade replaced something on remove the images
// that earlier upgrades left there. Nothing else removes them: a replacement
// takes an image out of service and leaves it on the disk, and a node that is
// upgraded often fills its disk with versions nothing runs.
//
// It is called once the operation is complete and journaled so, and it cannot
// change that: a host that refuses, cannot be reached or does not answer in
// time keeps its images, and the progress line says which. The host decides
// what goes (worker.py, retire): never an image a container uses, never one
// this upgrade put in service or took out of it.
//
// Only a plan made under this recipe retires. One reviewed under the preceding
// recipe (recipeAccepted) was reviewed as an operation that removes nothing.
func (r Runner) retire(ctx context.Context, p Plan) {
	if p.Operation != "upgrade" || p.Recipe != RecipeDigest() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, retireTimeout)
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
				line := "managed images " + q.Target.Name + ": "
				o, err := r.Remote.Call(ctx, q)
				switch {
				case err != nil:
					line += "left in place: " + node.SafeError(err)
				case o.Retired == nil:
					line += "left in place: the host did not say what it removed"
				default:
					line += fmt.Sprintf("%d superseded removed, %d left, %d MB freed", o.Retired.Images, o.Retired.Left, o.Retired.FreedBytes>>20)
				}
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
