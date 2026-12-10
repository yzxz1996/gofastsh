//go:build !windows

package cache

// WatchDir is a no-op stub on non-Windows platforms; os.Stat verification in
// ReadFile still guarantees zero stale reads.
func (c *WorkspaceCache) WatchDir(dir string) error {
	c.watchMu.RLock()
	closed := c.closed
	c.watchMu.RUnlock()
	if closed {
		return errCacheClosed
	}
	return nil
}

type dirWatcher struct{}

func (w *dirWatcher) close() error { return nil }
