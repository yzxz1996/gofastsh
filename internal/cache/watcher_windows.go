//go:build windows

package cache

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/windows"
)

const (
	watchBufSize = 64 * 1024
	notifyFilter = windows.FILE_NOTIFY_CHANGE_FILE_NAME |
		windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_ATTRIBUTES |
		windows.FILE_NOTIFY_CHANGE_SIZE |
		windows.FILE_NOTIFY_CHANGE_LAST_WRITE |
		windows.FILE_NOTIFY_CHANGE_CREATION
)

type dirWatcher struct {
	dir       string
	dirHandle windows.Handle
	ioEvent   windows.Handle
	stopEvent windows.Handle
	ready     chan struct{}
	done      chan struct{}
	stopping  atomic.Bool
	dead      atomic.Bool
	closeOnce sync.Once
}

// WatchDir starts a background Win32 ReadDirectoryChangesW watcher for dir
// (recursively) using overlapped I/O and a dedicated stop event so Close()
// always terminates cleanly without hanging.
// On any file change notification or ERROR_NOTIFY_ENUM_DIR buffer overflow,
// it immediately bumps the cache epoch and invalidates entries under dir.
// If the watcher exits unexpectedly (e.g., directory deleted or handle invalidated),
// it automatically evicts itself from c.watchers, releases OS handles, and bumps
// the write barrier so callers fall back to os.Stat verification instead of stale reads.
func (c *WorkspaceCache) WatchDir(dir string) error {
	absDir, normDir := resolveCacheKey(dir)

	// Zero-syscall fast path: check under RLock BEFORE touching os.Stat.
	c.watchMu.RLock()
	if c.closed {
		c.watchMu.RUnlock()
		return errCacheClosed
	}
	if c.disableWatchers.Load() {
		c.watchMu.RUnlock()
		return nil
	}
	if _, exact := c.watchers[normDir]; exact {
		c.watchMu.RUnlock()
		return nil
	}
	for existingNorm := range c.watchers {
		if isSameOrUnderDir(normDir, existingNorm) {
			c.watchMu.RUnlock()
			return nil
		}
	}
	c.watchMu.RUnlock()

	info, err := os.Stat(absDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("watch dir %q: not a directory", absDir)
	}

	onExit := func(deadW *dirWatcher) {
		c.watchMu.Lock()
		if c.watchers[normDir] == deadW {
			delete(c.watchers, normDir)
		}
		c.watchMu.Unlock()
		c.BumpWriteBarrier(absDir)
		_ = deadW.close()
	}

	w, err := startDirWatcher(absDir, func() {
		c.BumpWriteBarrier(absDir)
	}, onExit)
	if err != nil {
		return err
	}

	c.watchMu.Lock()
	if c.closed {
		c.watchMu.Unlock()
		_ = w.close()
		return errCacheClosed
	}
	if c.disableWatchers.Load() {
		c.watchMu.Unlock()
		_ = w.close()
		return nil
	}
	if w.dead.Load() {
		c.watchMu.Unlock()
		_ = w.close()
		return fmt.Errorf("watch dir %q: watcher exited before registration", absDir)
	}
	if _, exact := c.watchers[normDir]; exact {
		c.watchMu.Unlock()
		_ = w.close()
		return nil
	}
	for existingNorm := range c.watchers {
		if isSameOrUnderDir(normDir, existingNorm) {
			c.watchMu.Unlock()
			_ = w.close()
			return nil
		}
	}
	c.watchers[normDir] = w
	c.watchMu.Unlock()

	return nil
}

func startDirWatcher(absDir string, onChange func(), onExit func(*dirWatcher)) (*dirWatcher, error) {
	pathPtr, err := windows.UTF16PtrFromString(absDir)
	if err != nil {
		return nil, err
	}

	dirHandle, err := windows.CreateFile(
		pathPtr,
		windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		return nil, fmt.Errorf("open watch dir %q: %w", absDir, err)
	}

	ioEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(dirHandle)
		return nil, fmt.Errorf("create io event: %w", err)
	}

	stopEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(ioEvent)
		_ = windows.CloseHandle(dirHandle)
		return nil, fmt.Errorf("create stop event: %w", err)
	}

	w := &dirWatcher{
		dir:       absDir,
		dirHandle: dirHandle,
		ioEvent:   ioEvent,
		stopEvent: stopEvent,
		ready:     make(chan struct{}),
		done:      make(chan struct{}),
	}

	go w.loop(onChange, onExit)
	<-w.ready
	return w, nil
}

func (w *dirWatcher) loop(onChange func(), onExit func(*dirWatcher)) {
	defer func() {
		w.dead.Store(true)
		close(w.done)
		if !w.stopping.Load() && onExit != nil {
			onExit(w)
		}
	}()

	buf := make([]byte, watchBufSize)
	ov := new(windows.Overlapped)
	waitHandles := []windows.Handle{w.stopEvent, w.ioEvent}
	armed := false
	signalReady := func() {
		if !armed {
			armed = true
			close(w.ready)
		}
	}
	defer signalReady()

	for {
		_ = windows.ResetEvent(w.ioEvent)
		*ov = windows.Overlapped{HEvent: w.ioEvent}

		err := windows.ReadDirectoryChanges(
			w.dirHandle,
			&buf[0],
			uint32(len(buf)),
			true,
			notifyFilter,
			nil,
			ov,
			0,
		)
		signalReady()
		if err != nil {
			if errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR) {
				onChange()
				continue
			}
			if errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
				return
			}
			if !errors.Is(err, windows.ERROR_IO_PENDING) {
				// Directory deleted or handle invalidated; invalidate cache conservatively and exit.
				onChange()
				return
			}
		}

		waitRes, werr := windows.WaitForMultipleObjects(waitHandles, false, windows.INFINITE)
		if werr != nil || waitRes == windows.WAIT_OBJECT_0 {
			// Stop requested (or wait failed): cancel pending overlapped I/O and wait
			// for completion before releasing buf/ov so kernel never writes freed memory.
			_ = windows.CancelIoEx(w.dirHandle, ov)
			var doneBytes uint32
			_ = windows.GetOverlappedResult(w.dirHandle, ov, &doneBytes, true)
			runtime.KeepAlive(buf)
			runtime.KeepAlive(ov)
			return
		}

		if waitRes == windows.WAIT_OBJECT_0+1 {
			var bytesReturned uint32
			gerr := windows.GetOverlappedResult(w.dirHandle, ov, &bytesReturned, false)
			runtime.KeepAlive(buf)
			runtime.KeepAlive(ov)

			if errors.Is(gerr, windows.ERROR_OPERATION_ABORTED) {
				return
			}
			if errors.Is(gerr, windows.ERROR_NOTIFY_ENUM_DIR) {
				onChange()
				continue
			}
			if gerr != nil {
				onChange()
				return
			}
			// Both normal change notifications (bytesReturned > 0) and
			// Windows silent overflow completions (bytesReturned == 0) immediately
			// bump epoch and invalidate all cached entries under this directory.
			onChange()
		}
	}
}

func (w *dirWatcher) close() error {
	var firstErr error
	w.closeOnce.Do(func() {
		w.stopping.Store(true)
		if err := windows.SetEvent(w.stopEvent); err != nil && firstErr == nil {
			firstErr = err
		}
		<-w.done
		if err := windows.CloseHandle(w.dirHandle); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := windows.CloseHandle(w.ioEvent); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := windows.CloseHandle(w.stopEvent); err != nil && firstErr == nil {
			firstErr = err
		}
	})
	return firstErr
}
