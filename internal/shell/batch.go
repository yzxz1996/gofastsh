package shell

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"gofastsh/internal/types"
)

const maxBatchWorkers = 16

// RunBatch executes items concurrently (up to 16 workers), preserving original
// item order in BatchResult.Results, supporting per-item Cwd and TimeoutMs,
// and returning aggregate Succeeded, Failed, and DurationMs totals.
func (e *Engine) RunBatch(ctx context.Context, items []types.BatchItem, baseOpts types.RunOptions) types.BatchResult {
	start := time.Now()
	results := make([]types.RunResult, len(items))
	if len(items) == 0 {
		return types.BatchResult{
			Results:    results,
			DurationMs: elapsedMs(start),
		}
	}

	workers := len(items)
	if workers > maxBatchWorkers {
		workers = maxBatchWorkers
	}

	jobs := make(chan int, len(items))
	for i := range items {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				item := items[idx]
				itemOpts := baseOpts
				if item.Cwd != "" {
					if !filepath.IsAbs(item.Cwd) && baseOpts.Cwd != "" {
						itemOpts.Cwd = filepath.Join(baseOpts.Cwd, item.Cwd)
					} else {
						itemOpts.Cwd = item.Cwd
					}
				}
				if item.TimeoutMs > 0 {
					itemOpts.Timeout = time.Duration(item.TimeoutMs) * time.Millisecond
				}
				results[idx] = e.Run(ctx, item.Command, itemOpts)
			}
		}()
	}
	wg.Wait()

	succeeded, failed := 0, 0
	for _, r := range results {
		if r.ExitCode == 0 {
			succeeded++
		} else {
			failed++
		}
	}

	return types.BatchResult{
		Results:    results,
		DurationMs: elapsedMs(start),
		Succeeded:  succeeded,
		Failed:     failed,
	}
}
