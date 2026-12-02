package index

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

func TestScanObserverIncrementalProgressAndErrorRecovery(t *testing.T) {
	ctx := context.Background()
	photoDir := t.TempDir()
	dataDir := t.TempDir()

	const totalFiles = firstScanBatchSize + scanBatchSize + 5 // 85 -> batches at 16, 80, 85
	for i := 0; i < totalFiles; i++ {
		writeTestJPEG(t, filepath.Join(photoDir, fmt.Sprintf("IMG_%04d.JPG", i)))
	}

	idx, err := Open(filepath.Join(dataDir, "index.db"), "", []config.FolderConfig{
		{ID: "photos", Path: photoDir, Label: "Photos"},
	}, sidecar.NewStore())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	var (
		mu         sync.Mutex
		starts     int
		inScan     bool
		progresses []int
		finishes   []struct {
			count int
			err   error
		}
	)
	idx.SetScanObserver(ScanObserver{
		OnStart: func() {
			mu.Lock()
			starts++
			inScan = true
			mu.Unlock()
		},
		OnProgress: func(indexed int) {
			mu.Lock()
			if len(finishes) == 0 && !inScan {
				t.Errorf("OnProgress(%d) called before OnStart", indexed)
			}
			progresses = append(progresses, indexed)
			mu.Unlock()
		},
		OnFinish: func(indexed int, err error) {
			mu.Lock()
			inScan = false
			finishes = append(finishes, struct {
				count int
				err   error
			}{count: indexed, err: err})
			mu.Unlock()
		},
	})

	if err := idx.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll: %v", err)
	}

	mu.Lock()
	gotStarts := starts
	gotProgress := slices.Clone(progresses)
	gotFinishes := slices.Clone(finishes)
	progresses = nil
	mu.Unlock()

	if gotStarts != 1 {
		t.Fatalf("OnStart calls = %d, want 1", gotStarts)
	}
	wantProgress := []int{firstScanBatchSize, firstScanBatchSize + scanBatchSize, totalFiles}
	if !slices.Equal(gotProgress, wantProgress) {
		t.Fatalf("OnProgress sequence = %v, want %v", gotProgress, wantProgress)
	}
	if len(gotFinishes) != 1 || gotFinishes[0].count != totalFiles || gotFinishes[0].err != nil {
		t.Fatalf("OnFinish = %+v, want count=%d err=nil", gotFinishes, totalFiles)
	}

	// Missing folder reports scan error, then clears when folder recovers.
	missingDir := filepath.Join(t.TempDir(), "offline-share")
	if err := idx.SetFolders(ctx, []config.FolderConfig{{ID: "offline", Path: missingDir, Label: "Offline"}}); err != nil {
		t.Fatalf("SetFolders missing: %v", err)
	}
	mu.Lock()
	pruneProgress := slices.Clone(progresses)
	progresses = nil
	mu.Unlock()
	if !slices.Equal(pruneProgress, []int{0}) {
		t.Fatalf("SetFolders prune OnProgress = %v, want [0]", pruneProgress)
	}
	if err := idx.ScanAll(ctx); err == nil {
		t.Fatal("expected ScanAll to return error for missing folder")
	}

	mu.Lock()
	lastFinish := finishes[len(finishes)-1]
	mu.Unlock()
	if lastFinish.err == nil {
		t.Fatalf("OnFinish error = nil, want unavailable folder error")
	}

	if err := idx.SetFolders(ctx, []config.FolderConfig{{ID: "photos", Path: photoDir, Label: "Photos"}}); err != nil {
		t.Fatalf("SetFolders restore: %v", err)
	}
	if err := idx.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll restore: %v", err)
	}
	mu.Lock()
	recovered := finishes[len(finishes)-1]
	mu.Unlock()
	if recovered.err != nil || recovered.count != totalFiles {
		t.Fatalf("recovered OnFinish = %+v, want count=%d err=nil", recovered, totalFiles)
	}
}

func TestReadCountReadOnlyAndNonExistent(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "index.db")

	// Non-existent DB returns 0 without creating index.db.
	cnt, err := ReadCount(ctx, dbPath)
	if err != nil || cnt != 0 {
		t.Fatalf("ReadCount(missing) = (%d, %v), want (0, nil)", cnt, err)
	}
	if _, statErr := os.Stat(dbPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ReadCount created %s unexpectedly: err=%v", dbPath, statErr)
	}

	// Empty 0-byte DB file returns 0 without error.
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cnt, err = ReadCount(ctx, dbPath)
	if err != nil || cnt != 0 {
		t.Fatalf("ReadCount(empty) = (%d, %v), want (0, nil)", cnt, err)
	}
	if err := os.Remove(dbPath); err != nil {
		t.Fatal(err)
	}

	// Open real WAL index, scan 3 files, hold writeMu, and verify ReadCount does
	// not block or fail.
	photoDir := t.TempDir()
	for i := 0; i < 3; i++ {
		writeTestJPEG(t, filepath.Join(photoDir, fmt.Sprintf("P%d.JPG", i)))
	}
	idx, err := Open(dbPath, "", []config.FolderConfig{{ID: "photos", Path: photoDir}}, sidecar.NewStore())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll: %v", err)
	}

	idx.writeMu.Lock()
	done := make(chan struct{})
	var got int
	var rerr error
	go func() {
		got, rerr = ReadCount(ctx, dbPath)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		idx.writeMu.Unlock()
		t.Fatal("ReadCount blocked while writeMu was held")
	}
	idx.writeMu.Unlock()

	if rerr != nil || got != 3 {
		t.Fatalf("ReadCount(live WAL) = (%d, %v), want (3, nil)", got, rerr)
	}
}

func TestWatchLiveSetFoldersHotReload(t *testing.T) {
	for name, polling := range map[string]bool{"polling": true, "notifications": false} {
		t.Run(name, func(t *testing.T) {
			origPolling := watchByPolling
			origDebounce := watchDebounce
			origPoll := watchPollEvery
			watchByPolling = polling
			watchDebounce = 20 * time.Millisecond
			// Long poll interval proves SetFolders wakes Watch immediately rather
			// than waiting for the polling timer.
			watchPollEvery = 10 * time.Second
			t.Cleanup(func() {
				watchByPolling = origPolling
				watchDebounce = origDebounce
				watchPollEvery = origPoll
			})

			dataDir := t.TempDir()
			idx, err := Open(filepath.Join(dataDir, "index.db"), "", nil, sidecar.NewStore())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = idx.Close() })

			ctx, cancel := context.WithCancel(context.Background())
			watchDone := make(chan error, 1)
			go func() { watchDone <- idx.Watch(ctx) }()
			t.Cleanup(func() {
				cancel()
				<-watchDone
			})

			waitForCount(t, idx, 0)

			folderA := t.TempDir()
			writeTestJPEG(t, filepath.Join(folderA, "ONE.JPG"))
			writeTestJPEG(t, filepath.Join(folderA, "TWO.JPG"))
			if err := idx.SetFolders(ctx, []config.FolderConfig{{ID: "a", Path: folderA, Label: "A"}}); err != nil {
				t.Fatalf("SetFolders add: %v", err)
			}
			waitForCount(t, idx, 2)

			if !polling {
				// Confirm directory watch was registered on newly added folderA.
				writeTestJPEG(t, filepath.Join(folderA, "THREE.JPG"))
				waitForCount(t, idx, 3)
			}

			if err := idx.SetFolders(ctx, nil); err != nil {
				t.Fatalf("SetFolders remove: %v", err)
			}
			waitForCount(t, idx, 0)
		})
	}
}

type stubDirWatcher struct {
	events chan fsnotify.Event
	errs   chan error
	addFn  func(string) error
	closed atomic.Bool
}

func (s *stubDirWatcher) Add(name string) error {
	if s.addFn != nil {
		return s.addFn(name)
	}
	return nil
}

func (s *stubDirWatcher) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *stubDirWatcher) EventChan() <-chan fsnotify.Event { return s.events }
func (s *stubDirWatcher) ErrorChan() <-chan error          { return s.errs }

func TestWatchPollingFallbackWhenNewWatcherOrRootWatchFails(t *testing.T) {
	t.Run("NewWatcher error falls back to polling", func(t *testing.T) {
		origPolling := watchByPolling
		origNew := newDirWatcher
		origDebounce := watchDebounce
		origPoll := watchPollEvery
		watchByPolling = false
		watchDebounce = 15 * time.Millisecond
		watchPollEvery = 40 * time.Millisecond
		newDirWatcher = func() (dirWatcher, error) {
			return nil, errors.New("watcher init failed")
		}
		t.Cleanup(func() {
			watchByPolling = origPolling
			newDirWatcher = origNew
			watchDebounce = origDebounce
			watchPollEvery = origPoll
		})

		photoDir := t.TempDir()
		writeTestJPEG(t, filepath.Join(photoDir, "A.JPG"))
		idx, err := Open(filepath.Join(t.TempDir(), "index.db"), "", []config.FolderConfig{{ID: "p", Path: photoDir}}, sidecar.NewStore())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = idx.Close() })

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- idx.Watch(ctx) }()

		waitForCount(t, idx, 1)
		writeTestJPEG(t, filepath.Join(photoDir, "B.JPG"))
		waitForCount(t, idx, 2)

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Watch returned error on fallback: %v", err)
		}
	})

	t.Run("folder root Add failure falls back to polling", func(t *testing.T) {
		origPolling := watchByPolling
		origNew := newDirWatcher
		origDebounce := watchDebounce
		origPoll := watchPollEvery
		watchByPolling = false
		watchDebounce = 15 * time.Millisecond
		watchPollEvery = 40 * time.Millisecond

		photoDir := t.TempDir()
		writeTestJPEG(t, filepath.Join(photoDir, "A.JPG"))

		var stub *stubDirWatcher
		newDirWatcher = func() (dirWatcher, error) {
			stub = &stubDirWatcher{
				events: make(chan fsnotify.Event),
				errs:   make(chan error),
				addFn: func(p string) error {
					if p == photoDir {
						return errors.New("network share ReadDirectoryChangesW unsupported")
					}
					return nil
				},
			}
			return stub, nil
		}
		t.Cleanup(func() {
			watchByPolling = origPolling
			newDirWatcher = origNew
			watchDebounce = origDebounce
			watchPollEvery = origPoll
		})

		idx, err := Open(filepath.Join(t.TempDir(), "index.db"), "", []config.FolderConfig{{ID: "smb", Path: photoDir}}, sidecar.NewStore())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = idx.Close() })

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- idx.Watch(ctx) }()

		waitForCount(t, idx, 1)
		if stub == nil || !stub.closed.Load() {
			t.Fatalf("expected failed root watcher to be closed cleanly")
		}
		writeTestJPEG(t, filepath.Join(photoDir, "B.JPG"))
		waitForCount(t, idx, 2)

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Watch returned error after root fallback: %v", err)
		}
	})
}

func TestSQLiteDSNForOS(t *testing.T) {
	roWin, err := sqliteDSNForOS("windows", `C:\Users\alice\AppData\Local\cloudedits\index.db`, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(roWin, "file:///C:/Users/alice/AppData/Local/cloudedits/index.db?") || !strings.Contains(roWin, "mode=ro") || !strings.Contains(roWin, "query_only") {
		t.Fatalf("unexpected Windows RO DSN: %q", roWin)
	}

	uncWin, err := sqliteDSNForOS("windows", `\\fileserver\share\cloudedits\index.db`, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(uncWin, "file://fileserver/share/cloudedits/index.db?") || !strings.Contains(uncWin, "mode=ro") {
		t.Fatalf("unexpected Windows UNC DSN: %q", uncWin)
	}

	rwUnix, err := sqliteDSNForOS("linux", "/var/lib/cloudedits/index.db", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rwUnix, "file:///var/lib/cloudedits/index.db?") || !strings.Contains(rwUnix, "journal_mode") || strings.Contains(rwUnix, "mode=ro") {
		t.Fatalf("unexpected Unix RW DSN: %q", rwUnix)
	}
}
