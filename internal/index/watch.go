package index

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

// Watch pacing. A rescan walks the whole library, so the pause before the
// next one scales with how long the last one took: however large the library
// and however busy the folders, scanning stays a small share of wall time.
var (
	watchDebounce    = 350 * time.Millisecond
	watchPollEvery   = 5 * time.Second
	watchMaxInterval = 2 * time.Minute
)

const watchBackoffFactor = 10

// watchByPolling selects timer-driven rescans over filesystem notifications.
// It is on wherever notification would cost one open descriptor per watched
// file: the kqueue backend must open every file in a watched directory, which
// exhausts the process descriptor limit on a large library.
var watchByPolling = notificationCostsADescriptorPerFile(runtime.GOOS)

func notificationCostsADescriptorPerFile(goos string) bool {
	switch goos {
	case "darwin", "freebsd", "openbsd", "netbsd", "dragonfly":
		return true
	default:
		return false
	}
}

type dirWatcher interface {
	Add(name string) error
	Close() error
	EventChan() <-chan fsnotify.Event
	ErrorChan() <-chan error
}

type fsnotifyDirWatcher struct {
	w *fsnotify.Watcher
}

func (f fsnotifyDirWatcher) Add(name string) error            { return f.w.Add(name) }
func (f fsnotifyDirWatcher) Close() error                     { return f.w.Close() }
func (f fsnotifyDirWatcher) EventChan() <-chan fsnotify.Event { return f.w.Events }
func (f fsnotifyDirWatcher) ErrorChan() <-chan error          { return f.w.Errors }

var newDirWatcher = func() (dirWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	return fsnotifyDirWatcher{w: w}, nil
}

// Watch keeps the index in step with the configured folders and their
// sidecar trees until ctx is cancelled, so files and edits made outside this
// process appear without a restart. It blocks; when it returns no scan is
// running any more, and the caller may close the index.
//
// Scans never overlap: one loop owns them, a change that arrives during a
// scan is remembered and served by the next one, and the first scan runs
// right after the watches are registered so nothing that changed in between
// is missed.
func (idx *Index) Watch(ctx context.Context) error {
	var (
		watcher dirWatcher
		events  <-chan fsnotify.Event
		errs    <-chan error
	)
	closeWatcher := func() {
		if watcher != nil {
			_ = watcher.Close()
			watcher = nil
		}
		events, errs = nil, nil
	}
	defer closeWatcher()

	polling := watchByPolling
	syncWatches := func() {
		if watchByPolling {
			closeWatcher()
			polling = true
			return
		}
		closeWatcher()
		w, err := newDirWatcher()
		if err != nil {
			polling = true
			return
		}
		watched := map[string]struct{}{}
		for _, fc := range idx.Folders() {
			if err := addWatchTree(w, fc.Path, watched); err != nil {
				_ = w.Close()
				polling = true
				return
			}
			if sRoot := sidecar.SidecarRoot(fc.Path, fc.ID, idx.sidecarDir); isDir(sRoot) {
				if err := addWatchTree(w, sRoot, watched); err != nil {
					_ = w.Close()
					polling = true
					return
				}
			}
		}
		watcher = w
		events, errs = w.EventChan(), w.ErrorChan()
		polling = false
	}

	// Drain any SetFolders signal produced before Watch started so the initial
	// watch registration below uses the latest configured folders once.
	select {
	case <-idx.foldersChanged:
	default:
	}
	syncWatches()

	var (
		timer        *time.Timer
		fire         <-chan time.Time
		scanDone     chan time.Duration
		dirty        = true // first scan closes the gap since the caller's last one
		foldersDirty bool
		earliest     time.Time
	)
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer, fire = nil, nil
		}
	}
	defer stopTimer()
	arm := func(delay time.Duration) {
		if scanDone != nil || timer != nil {
			return
		}
		if wait := time.Until(earliest); wait > delay {
			delay = wait
		}
		timer = time.NewTimer(delay)
		fire = timer.C
	}
	arm(0)

	for {
		select {
		case <-ctx.Done():
			if scanDone != nil {
				<-scanDone
			}
			return nil

		case <-idx.foldersChanged:
			syncWatches()
			dirty = true
			foldersDirty = true
			earliest = time.Time{}
			if scanDone == nil {
				stopTimer()
				arm(0)
			}

		case ev, ok := <-events:
			if !ok {
				closeWatcher()
				polling = true
				arm(watchPollEvery)
				continue
			}
			if isIgnoredWatchPath(ev.Name) {
				continue
			}
			if ev.Has(fsnotify.Create) && isDir(ev.Name) && watcher != nil {
				_ = addWatchTree(watcher, ev.Name, nil)
			}
			dirty = true
			arm(watchDebounce)

		case _, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			// A dropped notification (queue overflow) means unknown changes.
			dirty = true
			arm(watchDebounce)

		case <-fire:
			timer, fire = nil, nil
			if !dirty && !polling && !foldersDirty {
				continue
			}
			dirty = false
			foldersDirty = false
			done := make(chan time.Duration, 1)
			scanDone = done
			go func() {
				start := time.Now()
				_ = idx.ScanAll(ctx)
				done <- time.Since(start)
			}()

		case took := <-scanDone:
			scanDone = nil
			if foldersDirty {
				foldersDirty = false
				earliest = time.Time{}
				arm(0)
				continue
			}
			pause := min(took*watchBackoffFactor, watchMaxInterval)
			earliest = time.Now().Add(pause)
			switch {
			case polling:
				arm(max(watchPollEvery, pause))
			case dirty:
				arm(watchDebounce)
			}
		}
	}
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func shouldSkipWatchDir(base string) bool {
	if base == ".tmp" || base == ".quarantine" || strings.HasPrefix(base, "._") {
		return true
	}
	switch strings.ToLower(base) {
	case "$recycle.bin", "system volume information", "recovery", "config.msi":
		return true
	}
	return false
}

func isIgnoredWatchPath(name string) bool {
	sep := string(filepath.Separator)
	if strings.Contains(name, sep+".tmp"+sep) || strings.Contains(name, sep+".quarantine"+sep) {
		return true
	}
	return shouldSkipWatchDir(filepath.Base(name))
}

// addWatchTree registers root and every directory below it, skipping the
// sidecar store's scratch and quarantine areas. Failure on root itself is
// returned so callers can fall back to polling on unsupported shares.
func addWatchTree(watcher dirWatcher, root string, watched map[string]struct{}) error {
	var rootErr error
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				rootErr = err
				return err
			}
			return nil //nolint:nilerr // best-effort directory watcher registration
		}
		if !d.IsDir() {
			return nil
		}
		if p != root && shouldSkipWatchDir(d.Name()) {
			return filepath.SkipDir
		}
		if watched != nil {
			if _, ok := watched[p]; ok {
				return nil
			}
		}
		if addErr := watcher.Add(p); addErr != nil {
			if p == root {
				rootErr = addErr
				return addErr
			}
			return nil //nolint:nilerr // best-effort subdirectory watcher registration
		}
		if watched != nil {
			watched[p] = struct{}{}
		}
		return nil
	})
	if rootErr != nil {
		return rootErr
	}
	return walkErr
}
